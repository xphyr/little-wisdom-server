package mcp

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// httpFake is a Streamable HTTP MCP server. tools/list replies over SSE;
// everything else as JSON.
type httpFake struct {
	mu       sync.Mutex
	deleted  bool
	sawAuth  bool
	sessions map[string]bool
	expire   bool // reply 404 to the next session request
}

func (h *httpFake) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if r.Header.Get("Authorization") == "Bearer secret" {
		h.sawAuth = true
	}
	sid := r.Header.Get("Mcp-Session-Id")
	if r.Method == http.MethodDelete {
		h.deleted = sid == "sess-1"
		w.WriteHeader(http.StatusOK)
		return
	}
	if !strings.Contains(r.Header.Get("Accept"), "text/event-stream") {
		http.Error(w, "bad accept", http.StatusNotAcceptable)
		return
	}
	var m Message
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if m.Method != "initialize" {
		if sid != "sess-1" {
			http.Error(w, "missing session", http.StatusBadRequest)
			return
		}
		if h.expire {
			http.Error(w, "gone", http.StatusNotFound)
			return
		}
	}
	reply := func(res any) {
		b, _ := json.Marshal(Message{JSONRPC: "2.0", ID: m.ID, Result: mustJSON(res)})
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
	}
	switch m.Method {
	case "initialize":
		w.Header().Set("Mcp-Session-Id", "sess-1")
		reply(map[string]any{"protocolVersion": ProtocolVersion, "serverInfo": map[string]string{"name": "httpfake", "version": "1"}})
	case "notifications/initialized":
		w.WriteHeader(http.StatusAccepted)
	case "tools/list":
		w.Header().Set("Content-Type", "text/event-stream")
		// A notification first, then the response split across two data lines.
		fmt.Fprint(w, ": comment\n\nevent: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/progress\"}\n\n")
		b, _ := json.Marshal(Message{JSONRPC: "2.0", ID: m.ID, Result: mustJSON(ListToolsResult{Tools: []Tool{{Name: "a"}, {Name: "b"}}})})
		s := string(b)
		fmt.Fprintf(w, "id: 1\ndata: %s\ndata: %s\n\n", s[:10], s[10:])
	case "tools/call":
		reply(CallToolResult{Content: []Content{{Type: "text", Text: "ok"}}})
	default:
		w.WriteHeader(http.StatusAccepted)
	}
}

func TestHTTPTransport(t *testing.T) {
	fake := &httpFake{}
	srv := httptest.NewServer(fake)
	defer srv.Close()

	tr := NewHTTPTransport(HTTPConfig{URL: srv.URL, Headers: map[string]string{"Authorization": "Bearer secret"}})
	c := NewClient(tr, nil)
	ctx := ctxT(t)
	if _, err := c.Initialize(ctx, ClientInfo{Name: "t", Version: "0"}); err != nil {
		t.Fatal(err)
	}
	if tr.SessionID() != "sess-1" {
		t.Fatalf("session id %q", tr.SessionID())
	}
	list, err := c.ListTools(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Name != "a" {
		t.Fatalf("tools %+v", list)
	}
	r, err := c.CallTool(ctx, "a", nil)
	if err != nil || r.Text() != "ok" {
		t.Fatalf("call: %v %+v", err, r)
	}
	c.Close()
	fake.mu.Lock()
	defer fake.mu.Unlock()
	if !fake.sawAuth {
		t.Fatal("static header not sent")
	}
	if !fake.deleted {
		t.Fatal("session not deleted on close")
	}
}

func TestHTTPTransportSessionExpiry(t *testing.T) {
	fake := &httpFake{}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	c := NewClient(NewHTTPTransport(HTTPConfig{URL: srv.URL}), nil)
	defer c.Close()
	ctx := ctxT(t)
	if _, err := c.Initialize(ctx, ClientInfo{}); err != nil {
		t.Fatal(err)
	}
	fake.mu.Lock()
	fake.expire = true
	fake.mu.Unlock()
	if _, err := c.CallTool(ctx, "a", nil); err == nil {
		t.Fatal("expected error")
	}
	<-c.Done() // transport closes itself so the manager reconnects
}

func TestHTTPTransportErrorsAndLimits(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/500":
			http.Error(w, "kaput\nsecret-free", http.StatusInternalServerError)
		case "/big":
			w.Header().Set("Content-Type", "application/json")
			io.CopyN(w, zeroReader{}, MaxHTTPResponse+10)
		case "/type":
			w.Header().Set("Content-Type", "text/html")
			w.Write([]byte("<html>"))
		}
	}))
	defer srv.Close()
	for _, p := range []string{"/500", "/big", "/type"} {
		tr := NewHTTPTransport(HTTPConfig{URL: srv.URL + p})
		if err := tr.Send(ctxT(t), []byte(`{"jsonrpc":"2.0","id":1,"method":"x"}`)); err == nil {
			t.Errorf("%s: expected error", p)
		}
		tr.Close()
	}
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	for i := range p {
		p[i] = ' '
	}
	return len(p), nil
}

func TestReadSSE(t *testing.T) {
	in := "data: one\r\n\r\nevent: ping\ndata: skipped\n\ndata: a\ndata: b\n\n:c\ndata: last"
	var got []string
	if err := readSSE(strings.NewReader(in), func(d []byte) bool { got = append(got, string(d)); return true }); err != nil {
		t.Fatal(err)
	}
	want := []string{"one", "a\nb", "last"}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got %q want %q", got, want)
	}
}
