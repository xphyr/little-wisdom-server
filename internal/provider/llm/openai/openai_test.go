package openai

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"little-wisdom-server/internal/provider"
)

func newClient(t *testing.T, srvURL string, extra string) *Client {
	t.Helper()
	raw := `{"type":"openai","base_url":"` + srvURL + `","api_key":"sk-secret","model":"m"` + extra + `}`
	var cfg provider.Config
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil {
		t.Fatal(err)
	}
	c, err := New(cfg, provider.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func collect(t *testing.T, ch <-chan provider.ChatEvent) (string, provider.ChatEvent) {
	t.Helper()
	var text strings.Builder
	var last provider.ChatEvent
	timeout := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return text.String(), last
			}
			text.WriteString(ev.Text)
			last = ev
		case <-timeout:
			t.Fatal("timeout")
		}
	}
}

func sseServer(t *testing.T, check func(body map[string]any), lines ...string) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/chat/completions" {
			t.Errorf("path %s", r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer sk-secret" {
			t.Errorf("auth header %q", got)
		}
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(b, &body); err != nil {
			t.Errorf("bad body: %v", err)
		}
		if check != nil {
			check(body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, l := range lines {
			io.WriteString(w, "data: "+l+"\n\n")
		}
	}))
}

func TestStreamText(t *testing.T) {
	srv := sseServer(t, func(body map[string]any) {
		if body["stream"] != true || body["model"] != "m" {
			t.Errorf("body %v", body)
		}
		if body["max_completion_tokens"] != float64(50) {
			t.Errorf("max tokens param: %v", body)
		}
		if _, ok := body["tools"]; ok {
			t.Error("tools should be omitted")
		}
	},
		`{"choices":[{"delta":{"role":"assistant","content":""}}]}`,
		`{"choices":[{"delta":{"content":"Hello"}}]}`,
		`{"choices":[{"delta":{"content":" there."}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		`[DONE]`)
	defer srv.Close()
	c := newClient(t, srv.URL, `,"max_tokens_param":"max_completion_tokens"`)
	ch, err := c.Stream(context.Background(), provider.ChatRequest{
		Messages:  []provider.Message{{Role: "system", Content: "be brief"}, {Role: "user", Content: "hi"}},
		MaxTokens: 50,
	})
	if err != nil {
		t.Fatal(err)
	}
	text, last := collect(t, ch)
	if text != "Hello there." || !last.Done || last.Err != nil || len(last.ToolCalls) != 0 {
		t.Fatalf("text=%q last=%+v", text, last)
	}
}

func TestStreamToolCalls(t *testing.T) {
	srv := sseServer(t, func(body map[string]any) {
		msgs := body["messages"].([]any)
		if len(msgs) != 4 {
			t.Fatalf("messages: %v", msgs)
		}
		asst := msgs[2].(map[string]any)
		tcs := asst["tool_calls"].([]any)
		fn := tcs[0].(map[string]any)["function"].(map[string]any)
		if fn["name"] != "get_time" || fn["arguments"] != "{}" {
			t.Errorf("assistant tool call: %v", asst)
		}
		if _, has := asst["content"]; has && asst["content"] != nil {
			t.Errorf("assistant content should be null: %v", asst["content"])
		}
		tool := msgs[3].(map[string]any)
		if tool["role"] != "tool" || tool["tool_call_id"] != "c1" || tool["content"] != "Error: boom" {
			t.Errorf("tool msg: %v", tool)
		}
		tools := body["tools"].([]any)
		if tools[0].(map[string]any)["type"] != "function" {
			t.Errorf("tools: %v", tools)
		}
	},
		`{"choices":[{"delta":{"content":"Let me check."}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_a","type":"function","function":{"name":"set_volume","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{\"vol"}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"call_b","type":"function","function":{"name":"blink","arguments":""}}]}}]}`,
		`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"ume\":50}"}}]}}]}`,
		`{"choices":[{"delta":{},"finish_reason":"tool_calls"}]}`,
		`[DONE]`)
	defer srv.Close()
	c := newClient(t, srv.URL, "")
	ch, err := c.Stream(context.Background(), provider.ChatRequest{
		Messages: []provider.Message{
			{Role: "system", Content: "s"},
			{Role: "user", Content: "u"},
			{Role: "assistant", ToolCalls: []provider.ToolCall{{ID: "c1", Name: "get_time"}}},
			{Role: "tool", ToolCallID: "c1", Content: "boom", IsError: true},
		},
		Tools: []provider.ToolDef{{Name: "set_volume", Description: "d", Parameters: json.RawMessage(`{"type":"object"}`)}},
	})
	if err != nil {
		t.Fatal(err)
	}
	text, last := collect(t, ch)
	if text != "Let me check." || !last.Done {
		t.Fatalf("text=%q last=%+v", text, last)
	}
	if len(last.ToolCalls) != 2 {
		t.Fatalf("calls: %+v", last.ToolCalls)
	}
	if c0 := last.ToolCalls[0]; c0.ID != "call_a" || c0.Name != "set_volume" || string(c0.Arguments) != `{"volume":50}` {
		t.Errorf("call 0: %+v", c0)
	}
	if c1 := last.ToolCalls[1]; c1.Name != "blink" || string(c1.Arguments) != "{}" {
		t.Errorf("call 1: %+v", c1)
	}
}

func TestStreamMidError(t *testing.T) {
	srv := sseServer(t, nil,
		`{"choices":[{"delta":{"content":"Hi"}}]}`,
		`{"error":{"message":"overloaded","type":"server_error"}}`)
	defer srv.Close()
	ch, err := newClient(t, srv.URL, "").Stream(context.Background(), provider.ChatRequest{Messages: []provider.Message{{Role: "user", Content: "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	_, last := collect(t, ch)
	if last.Err == nil || !strings.Contains(last.Err.Error(), "overloaded") || last.Done {
		t.Fatalf("last=%+v", last)
	}
}

func TestHTTP401NoKeyLeak(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		io.WriteString(w, `{"error":{"message":"Incorrect API key"}}`)
	}))
	defer srv.Close()
	_, err := newClient(t, srv.URL, "").Stream(context.Background(), provider.ChatRequest{Messages: []provider.Message{{Role: "user", Content: "x"}}})
	if err == nil || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err=%v", err)
	}
	if strings.Contains(err.Error(), "sk-secret") {
		t.Fatal("api key leaked into error")
	}
}

func TestCancel(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"a\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-release:
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()
	defer close(release)
	ctx, cancel := context.WithCancel(context.Background())
	ch, err := newClient(t, srv.URL, "").Stream(ctx, provider.ChatRequest{Messages: []provider.Message{{Role: "user", Content: "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	if ev := <-ch; ev.Text != "a" {
		t.Fatalf("first=%+v", ev)
	}
	cancel()
	_, last := collect(t, ch)
	if last.Err == nil {
		t.Fatalf("expected error after cancel, got %+v", last)
	}
}

func TestDescribe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(b), `"url":"data:image/jpeg;base64,AQID"`) || strings.Contains(string(b), `"stream"`) {
			t.Errorf("body: %s", b)
		}
		io.WriteString(w, `{"choices":[{"message":{"content":" A mug. "}}]}`)
	}))
	defer srv.Close()
	got, err := newClient(t, srv.URL, "").Describe(context.Background(), "what?", []byte{1, 2, 3}, "image/jpeg")
	if err != nil || got != "A mug." {
		t.Fatalf("got %q err %v", got, err)
	}
}

func TestConfigValidation(t *testing.T) {
	for _, raw := range []string{
		`{"type":"openai"}`,
		`{"type":"openai","model":"m","bogus":1}`,
		`{"type":"openai","model":"m","max_tokens_param":"x"}`,
	} {
		var cfg provider.Config
		_ = json.Unmarshal([]byte(raw), &cfg)
		if _, err := New(cfg, provider.Deps{}); err == nil {
			t.Errorf("expected error for %s", raw)
		}
	}
}
