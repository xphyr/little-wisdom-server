package deepgram

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"little-wisdom-server/internal/provider"
)

// fakeDeepgram emits an interim result and a final result after it has
// received some audio, a speech_final result after more audio, and a closing
// final result once it sees CloseStream.
func fakeDeepgram(t *testing.T) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Token key" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		q := r.URL.Query()
		if r.URL.Path != "/v1/listen" || q.Get("encoding") != "linear16" || q.Get("sample_rate") != "16000" ||
			q.Get("model") != "nova-3" || q.Get("language") != "en-GB" || q.Get("endpointing") != "300" {
			t.Errorf("bad request %s", r.URL)
		}
		c, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer c.CloseNow()
		ctx := r.Context()
		audioBytes := 0
		for {
			typ, data, err := c.Read(ctx)
			if err != nil {
				return
			}
			if typ == websocket.MessageBinary {
				before := audioBytes
				audioBytes += len(data)
				if before < 640 && audioBytes >= 640 {
					_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"Results","is_final":false,"channel":{"alternatives":[{"transcript":"hel"}]}}`))
					_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"Results","is_final":true,"channel":{"alternatives":[{"transcript":"hello"}]}}`))
				}
				if before < 1280 && audioBytes >= 1280 {
					_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"Results","is_final":true,"speech_final":true,"channel":{"alternatives":[{"transcript":"there"}]}}`))
				}
				continue
			}
			switch {
			case strings.Contains(string(data), "Finalize"):
				_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"Results","is_final":true,"channel":{"alternatives":[{"transcript":"friend"}]}}`))
			case strings.Contains(string(data), "CloseStream"):
				_ = c.Write(ctx, websocket.MessageText, []byte(`{"type":"Metadata"}`))
				_ = c.Close(websocket.StatusNormalClosure, "")
				return
			}
		}
	}))
}

func newASR(t *testing.T, srv *httptest.Server) *ASR {
	a, err := New(Options{
		APIKey:        "key",
		BaseURL:       "ws" + strings.TrimPrefix(srv.URL, "http"),
		EndpointingMS: 300,
	}, provider.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestStreamEndpointAndFinish(t *testing.T) {
	srv := fakeDeepgram(t)
	defer srv.Close()
	a := newASR(t, srv)
	ctx := context.Background()
	s, err := a.NewStream(ctx, provider.ASROptions{Language: "en-GB"})
	if err != nil {
		t.Fatal(err)
	}
	ep := s.(provider.ASREndpointer).Endpoint()
	for range 4 {
		if err := s.Write(make([]int16, 160)); err != nil { // 320 bytes each
			t.Fatal(err)
		}
	}
	select {
	case <-ep:
	case <-time.After(3 * time.Second):
		t.Fatal("endpoint not signalled")
	}
	text, err := s.Finish(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if text != "hello there friend" {
		t.Fatalf("text = %q", text)
	}
	if err := s.Write(make([]int16, 10)); err == nil {
		t.Fatal("write after finish should fail")
	}
	_ = s.Close()
}

func TestCloseWithoutFinish(t *testing.T) {
	srv := fakeDeepgram(t)
	defer srv.Close()
	a := newASR(t, srv)
	s, err := a.NewStream(context.Background(), provider.ASROptions{Language: "en-GB"})
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Write(make([]int16, 160))
	done := make(chan struct{})
	go func() { _ = s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Close hung")
	}
}

func TestBadKey(t *testing.T) {
	srv := fakeDeepgram(t)
	defer srv.Close()
	a, _ := New(Options{APIKey: "wrong-secret", BaseURL: "ws" + strings.TrimPrefix(srv.URL, "http")}, provider.Deps{})
	_, err := a.NewStream(context.Background(), provider.ASROptions{})
	if err == nil || strings.Contains(err.Error(), "wrong-secret") {
		t.Fatalf("err = %v", err)
	}
}

func TestRequiresKey(t *testing.T) {
	if _, err := New(Options{}, provider.Deps{}); err == nil {
		t.Fatal("expected error")
	}
}
