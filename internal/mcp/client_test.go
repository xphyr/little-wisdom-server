package mcp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
	"testing"
	"time"
)

// fakeEnvVar makes the test binary act as a stdio MCP server (see TestMain).
const fakeEnvVar = "MCP_FAKE_SERVER"

func TestMain(m *testing.M) {
	if os.Getenv(fakeEnvVar) == "1" {
		n, _ := strconv.Atoi(os.Getenv("FAKE_TOOLS"))
		f := &fakeServer{numTools: n, pageSize: 3, exit: func() { os.Exit(3) }}
		f.serve(os.Stdin, os.Stdout)
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// fakeServer is a minimal MCP server speaking newline-delimited JSON. Tools:
// "echo" (returns its arguments), "fail" (isError), "env" (returns the
// value of the env var named by arguments.name), "ping_me" (sends the
// client a ping first), "ask" (sends an unsupported request first), "exit"
// (calls exit), plus numTools generated "t<N>" tools.
type fakeServer struct {
	numTools int
	pageSize int
	exit     func()

	mu          sync.Mutex
	initialized bool
	lastReply   *Message // client's reply to our server-initiated request
}

func (f *fakeServer) tools() []Tool {
	list := []Tool{
		{Name: "echo", Description: "echo", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "fail", Description: "fail"},
		{Name: "env", Description: "env"},
		{Name: "ping_me"},
		{Name: "ask"},
		{Name: "exit"},
	}
	for i := range f.numTools {
		list = append(list, Tool{Name: fmt.Sprintf("t%d", i)})
	}
	return list
}

func (f *fakeServer) serve(r io.Reader, w io.Writer) {
	var wmu sync.Mutex
	write := func(m Message) {
		m.JSONRPC = "2.0"
		b, _ := json.Marshal(m)
		wmu.Lock()
		w.Write(append(b, '\n'))
		wmu.Unlock()
	}
	// held is a tools/call waiting for the client's reply to our request.
	var held *Message
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var m Message
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		if m.IsResponse() {
			f.mu.Lock()
			f.lastReply = &m
			f.mu.Unlock()
			if held != nil {
				res, _ := json.Marshal(m)
				write(Message{ID: held.ID, Result: mustJSON(CallToolResult{Content: []Content{{Type: "text", Text: string(res)}}})})
				held = nil
			}
			continue
		}
		switch m.Method {
		case "initialize":
			write(Message{ID: m.ID, Result: json.RawMessage(`{"protocolVersion":"2024-11-05","capabilities":{"tools":{}},"serverInfo":{"name":"fake","version":"1"}}`)})
		case "notifications/initialized":
			f.mu.Lock()
			f.initialized = true
			f.mu.Unlock()
		case "tools/list":
			var p struct{ Cursor string }
			json.Unmarshal(m.Params, &p)
			all := f.tools()
			start := 0
			if p.Cursor != "" {
				start, _ = strconv.Atoi(p.Cursor)
			}
			end := min(start+f.pageSize, len(all))
			res := ListToolsResult{Tools: all[start:end]}
			if end < len(all) {
				res.NextCursor = strconv.Itoa(end)
			}
			write(Message{ID: m.ID, Result: mustJSON(res)})
		case "tools/call":
			var p struct {
				Name      string
				Arguments json.RawMessage
			}
			json.Unmarshal(m.Params, &p)
			text := func(s string, isErr bool) {
				write(Message{ID: m.ID, Result: mustJSON(CallToolResult{Content: []Content{{Type: "text", Text: s}}, IsError: isErr})})
			}
			switch p.Name {
			case "echo":
				text(string(p.Arguments), false)
			case "fail":
				text("boom", true)
			case "env":
				var a struct{ Name string }
				json.Unmarshal(p.Arguments, &a)
				text(os.Getenv(a.Name), false)
			case "ping_me":
				held = &m
				write(Message{ID: json.RawMessage(`"srv-1"`), Method: "ping"})
			case "ask":
				held = &m
				write(Message{ID: json.RawMessage(`"srv-2"`), Method: "sampling/createMessage", Params: json.RawMessage(`{}`)})
			case "exit":
				f.exit()
			default:
				write(Message{ID: m.ID, Error: &RPCError{Code: CodeInvalidParams, Message: "unknown tool"}})
			}
		default:
			if m.IsRequest() {
				write(Message{ID: m.ID, Error: &RPCError{Code: CodeMethodNotFound, Message: "nope"}})
			}
		}
	}
}

func mustJSON(v any) json.RawMessage {
	b, err := json.Marshal(v)
	if err != nil {
		panic(err)
	}
	return b
}

// pipeClient connects a Client to an in-process fakeServer.
func pipeClient(t *testing.T, f *fakeServer) *Client {
	t.Helper()
	cr, sw := io.Pipe() // server -> client
	sr, cw := io.Pipe() // client -> server
	go func() {
		f.serve(sr, sw)
		sw.Close()
	}()
	tr := newStreamTransport(cr, cw, nil, nil)
	c := NewClient(tr, nil)
	t.Cleanup(func() { c.Close() })
	return c
}

func ctxT(t *testing.T) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	t.Cleanup(cancel)
	return ctx
}

func TestClientInitializeAndCall(t *testing.T) {
	f := &fakeServer{pageSize: 100, exit: func() {}}
	c := pipeClient(t, f)
	ctx := ctxT(t)

	res, err := c.Initialize(ctx, ClientInfo{Name: "test", Version: "0"})
	if err != nil {
		t.Fatal(err)
	}
	if res.ServerInfo.Name != "fake" || res.ProtocolVersion != ProtocolVersion {
		t.Fatalf("unexpected init result %+v", res)
	}
	// The notification is async from the server's view; wait for it.
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		ok := f.initialized
		f.mu.Unlock()
		if ok {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("server never received notifications/initialized")
		}
		time.Sleep(5 * time.Millisecond)
	}

	r, err := c.CallTool(ctx, "echo", json.RawMessage(`{"a":1}`))
	if err != nil || r.Text() != `{"a":1}` || r.IsError {
		t.Fatalf("echo: %v %+v", err, r)
	}
	r, err = c.CallTool(ctx, "echo", nil)
	if err != nil || r.Text() != `{}` {
		t.Fatalf("echo nil args: %v %+v", err, r)
	}
	r, err = c.CallTool(ctx, "fail", nil)
	if err != nil || !r.IsError || r.Text() != "boom" {
		t.Fatalf("fail: %v %+v", err, r)
	}
	_, err = c.CallTool(ctx, "missing", nil)
	var rpcErr *RPCError
	if !errors.As(err, &rpcErr) || rpcErr.Code != CodeInvalidParams {
		t.Fatalf("missing tool: want RPC error, got %v", err)
	}
}

func TestClientConcurrentCalls(t *testing.T) {
	c := pipeClient(t, &fakeServer{pageSize: 100})
	ctx := ctxT(t)
	var wg sync.WaitGroup
	for i := range 20 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			arg := fmt.Sprintf(`{"i":%d}`, i)
			r, err := c.CallTool(ctx, "echo", json.RawMessage(arg))
			if err != nil || r.Text() != arg {
				t.Errorf("call %d: %v %v", i, err, r)
			}
		}()
	}
	wg.Wait()
}

func TestClientAnswersServerRequests(t *testing.T) {
	f := &fakeServer{pageSize: 100}
	c := pipeClient(t, f)
	ctx := ctxT(t)

	r, err := c.CallTool(ctx, "ping_me", nil)
	if err != nil {
		t.Fatal(err)
	}
	var reply Message
	if err := json.Unmarshal([]byte(r.Text()), &reply); err != nil {
		t.Fatal(err)
	}
	if string(reply.ID) != `"srv-1"` || reply.Error != nil || string(reply.Result) != `{}` {
		t.Fatalf("bad ping reply %s", r.Text())
	}

	r, err = c.CallTool(ctx, "ask", nil)
	if err != nil {
		t.Fatal(err)
	}
	reply = Message{}
	json.Unmarshal([]byte(r.Text()), &reply)
	if reply.Error == nil || reply.Error.Code != CodeMethodNotFound {
		t.Fatalf("want -32601 reply, got %s", r.Text())
	}
}

func TestListToolsPagination(t *testing.T) {
	c := pipeClient(t, &fakeServer{numTools: 4, pageSize: 3})
	list, err := c.ListTools(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 10 { // 6 fixed + 4 generated, over 4 pages
		t.Fatalf("got %d tools, want 10", len(list))
	}
}

func TestListToolsCaps(t *testing.T) {
	// Many tools in big pages: capped at MaxTools.
	c := pipeClient(t, &fakeServer{numTools: 500, pageSize: 100})
	list, err := c.ListTools(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != MaxTools {
		t.Fatalf("got %d tools, want cap %d", len(list), MaxTools)
	}
	// Tiny pages: capped at MaxPages pages.
	c = pipeClient(t, &fakeServer{numTools: 500, pageSize: 1})
	list, err = c.ListTools(ctxT(t))
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != MaxPages {
		t.Fatalf("got %d tools, want %d (one per page)", len(list), MaxPages)
	}
}

func TestClientCallTimeoutAndClose(t *testing.T) {
	// A server that never answers.
	cr, _ := io.Pipe()
	_, cw := io.Pipe()
	c := NewClient(newStreamTransport(cr, nopWriteCloser{cw}, nil, nil), nil)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	go func() { // drain writes
		buf := make([]byte, 1024)
		for {
			if _, err := cr.Read(buf); err != nil {
				return
			}
		}
	}()
	if _, err := c.CallTool(ctx, "x", nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want deadline exceeded, got %v", err)
	}
	c.Close()
	select {
	case <-c.Done():
	case <-time.After(time.Second):
		t.Fatal("Done not closed")
	}
	if _, err := c.CallTool(context.Background(), "x", nil); !errors.Is(err, ErrClosed) {
		t.Fatalf("want ErrClosed, got %v", err)
	}
}

type nopWriteCloser struct{ w *io.PipeWriter }

func (n nopWriteCloser) Write(p []byte) (int, error) {
	go n.w.Write(p) // nobody reads; don't block the caller
	return len(p), nil
}
func (n nopWriteCloser) Close() error { return nil }
