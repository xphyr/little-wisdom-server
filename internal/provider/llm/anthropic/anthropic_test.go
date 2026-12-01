package anthropic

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

func newClient(t *testing.T, url, extra string) *Client {
	t.Helper()
	var cfg provider.Config
	if err := json.Unmarshal([]byte(`{"type":"anthropic","api_key":"sk-ant-secret","base_url":"`+url+`"`+extra+`}`), &cfg); err != nil {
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
	var sb strings.Builder
	var last provider.ChatEvent
	to := time.After(5 * time.Second)
	for {
		select {
		case ev, ok := <-ch:
			if !ok {
				return sb.String(), last
			}
			sb.WriteString(ev.Text)
			last = ev
		case <-to:
			t.Fatal("timeout")
		}
	}
}

type sseEv struct{ name, data string }

func server(t *testing.T, check func(h http.Header, body map[string]any), evs ...sseEv) *httptest.Server {
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			t.Errorf("path %s", r.URL.Path)
		}
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		if err := json.Unmarshal(b, &body); err != nil {
			t.Errorf("body: %v", err)
		}
		if check != nil {
			check(r.Header, body)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range evs {
			io.WriteString(w, "event: "+e.name+"\ndata: "+e.data+"\n\n")
		}
	}))
}

var textStream = []sseEv{
	{"message_start", `{"type":"message_start","message":{"id":"msg_1","role":"assistant","content":[]}}`},
	{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`},
	{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"sig"}}`},
	{"content_block_stop", `{"type":"content_block_stop","index":0}`},
	{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`},
	{"ping", `{"type":"ping"}`},
	{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hello"}}`},
	{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":" world."}}`},
	{"content_block_stop", `{"type":"content_block_stop","index":1}`},
	{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"end_turn"}}`},
	{"message_stop", `{"type":"message_stop"}`},
}

func TestStreamText(t *testing.T) {
	srv := server(t, func(h http.Header, body map[string]any) {
		if h.Get("x-api-key") != "sk-ant-secret" || h.Get("anthropic-version") != apiVersion || h.Get("anthropic-beta") != fallbackBeta {
			t.Errorf("headers %v", h)
		}
		if body["system"] != "be brief" || body["model"] != defaultModel || body["stream"] != true {
			t.Errorf("body %v", body)
		}
		if body["fallbacks"] != "default" || body["output_config"].(map[string]any)["effort"] != "low" {
			t.Errorf("body %v", body)
		}
		if _, ok := body["temperature"]; ok {
			t.Error("temperature should be omitted by default")
		}
		msgs := body["messages"].([]any)
		if len(msgs) != 1 || msgs[0].(map[string]any)["role"] != "user" {
			t.Errorf("messages %v", msgs)
		}
	}, textStream...)
	defer srv.Close()
	ch, err := newClient(t, srv.URL, "").Stream(context.Background(), provider.ChatRequest{
		Messages: []provider.Message{{Role: "system", Content: "be brief"}, {Role: "user", Content: "hi"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	text, last := collect(t, ch)
	if text != "Hello world." || !last.Done || last.Err != nil {
		t.Fatalf("text=%q last=%+v", text, last)
	}
}

func TestToolCallsAndReplay(t *testing.T) {
	srv := server(t, nil,
		sseEv{"message_start", `{"type":"message_start","message":{}}`},
		sseEv{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`},
		sseEv{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"hmm"}}`},
		sseEv{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"SIG"}}`},
		sseEv{"content_block_stop", `{"type":"content_block_stop","index":0}`},
		sseEv{"content_block_start", `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`},
		sseEv{"content_block_delta", `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"One sec."}}`},
		sseEv{"content_block_stop", `{"type":"content_block_stop","index":1}`},
		sseEv{"content_block_start", `{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"tu_1","name":"set_volume","input":{}}}`},
		sseEv{"content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"volume\""}}`},
		sseEv{"content_block_delta", `{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":": 40}"}}`},
		sseEv{"content_block_stop", `{"type":"content_block_stop","index":2}`},
		sseEv{"content_block_start", `{"type":"content_block_start","index":3,"content_block":{"type":"tool_use","id":"tu_2","name":"blink","input":{}}}`},
		sseEv{"content_block_stop", `{"type":"content_block_stop","index":3}`},
		sseEv{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"tool_use"}}`},
		sseEv{"message_stop", `{"type":"message_stop"}`},
	)
	defer srv.Close()
	c := newClient(t, srv.URL, `,"effort":"none","fallbacks":"none","temperature":0.5`)
	tools := []provider.ToolDef{{Name: "set_volume", Description: "vol", Parameters: json.RawMessage(`{"type":"object","properties":{"volume":{"type":"integer"}}}`)}}
	ch, err := c.Stream(context.Background(), provider.ChatRequest{
		Messages: []provider.Message{{Role: "user", Content: "louder"}},
		Tools:    tools,
	})
	if err != nil {
		t.Fatal(err)
	}
	text, last := collect(t, ch)
	if text != "One sec." || !last.Done || len(last.ToolCalls) != 2 {
		t.Fatalf("text=%q last=%+v", text, last)
	}
	if tc := last.ToolCalls[0]; tc.ID != "tu_1" || tc.Name != "set_volume" || string(tc.Arguments) != `{"volume": 40}` {
		t.Errorf("tc0 %+v", tc)
	}
	if tc := last.ToolCalls[1]; string(tc.Arguments) != `{}` {
		t.Errorf("tc1 %+v", tc)
	}

	// Second round: check the conversion, including thinking replay and
	// merged tool results.
	sys, wire := c.convert([]provider.Message{
		{Role: "system", Content: "S"},
		{Role: "user", Content: "louder"},
		{Role: "assistant", Content: "One sec.", ToolCalls: last.ToolCalls},
		{Role: "tool", ToolCallID: "tu_1", Content: "true"},
		{Role: "tool", ToolCallID: "tu_2", Content: "no eyes", IsError: true},
	})
	if sys != "S" || len(wire) != 3 {
		t.Fatalf("sys=%q wire=%d", sys, len(wire))
	}
	asst, _ := json.Marshal(wire[1])
	want := `{"role":"assistant","content":[{"signature":"SIG","thinking":"hmm","type":"thinking"},{"text":"One sec.","type":"text"},{"id":"tu_1","input":{"volume":40},"name":"set_volume","type":"tool_use"},{"id":"tu_2","input":{},"name":"blink","type":"tool_use"}]}`
	if string(asst) != want {
		t.Errorf("assistant:\n got %s\nwant %s", asst, want)
	}
	user, _ := json.Marshal(wire[2])
	wantU := `{"role":"user","content":[{"content":"true","tool_use_id":"tu_1","type":"tool_result"},{"content":"no eyes","is_error":true,"tool_use_id":"tu_2","type":"tool_result"}]}`
	if string(user) != wantU {
		t.Errorf("user:\n got %s\nwant %s", user, wantU)
	}
	b := c.body(sys, wire, tools, 0, nil, true)
	if _, ok := b["output_config"]; ok {
		t.Error("effort none should omit output_config")
	}
	if _, ok := b["fallbacks"]; ok {
		t.Error("fallbacks none should omit fallbacks")
	}
	if b["temperature"] != 0.5 {
		t.Error("temperature missing")
	}
}

func TestStreamError(t *testing.T) {
	srv := server(t, nil,
		sseEv{"message_start", `{"type":"message_start","message":{}}`},
		sseEv{"content_block_start", `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`},
		sseEv{"content_block_delta", `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hi"}}`},
		sseEv{"error", `{"type":"error","error":{"type":"overloaded_error","message":"Overloaded"}}`},
	)
	defer srv.Close()
	ch, err := newClient(t, srv.URL, "").Stream(context.Background(), provider.ChatRequest{Messages: []provider.Message{{Role: "user", Content: "x"}}})
	if err != nil {
		t.Fatal(err)
	}
	_, last := collect(t, ch)
	if last.Err == nil || !strings.Contains(last.Err.Error(), "Overloaded") {
		t.Fatalf("last %+v", last)
	}
}

func TestTruncatedStream(t *testing.T) {
	srv := server(t, nil, textStream[:5]...)
	defer srv.Close()
	ch, _ := newClient(t, srv.URL, "").Stream(context.Background(), provider.ChatRequest{Messages: []provider.Message{{Role: "user", Content: "x"}}})
	if _, last := collect(t, ch); last.Err == nil {
		t.Fatalf("want error for stream without message_stop, got %+v", last)
	}
}

func TestRefusal(t *testing.T) {
	srv := server(t, nil,
		sseEv{"message_start", `{"type":"message_start","message":{}}`},
		sseEv{"message_delta", `{"type":"message_delta","delta":{"stop_reason":"refusal"}}`},
		sseEv{"message_stop", `{"type":"message_stop"}`},
	)
	defer srv.Close()
	ch, _ := newClient(t, srv.URL, "").Stream(context.Background(), provider.ChatRequest{Messages: []provider.Message{{Role: "user", Content: "x"}}})
	if _, last := collect(t, ch); last.Err == nil {
		t.Fatalf("want refusal error, got %+v", last)
	}
}

func TestHTTP401(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"invalid x-api-key"}}`)
	}))
	defer srv.Close()
	_, err := newClient(t, srv.URL, "").Stream(context.Background(), provider.ChatRequest{Messages: []provider.Message{{Role: "user", Content: "x"}}})
	if err == nil || !strings.Contains(err.Error(), "401") || strings.Contains(err.Error(), "sk-ant-secret") {
		t.Fatalf("err %v", err)
	}
}

func TestDescribe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		s := string(b)
		if !strings.Contains(s, `"media_type":"image/png"`) || !strings.Contains(s, `"data":"AQID"`) || strings.Contains(s, `"stream"`) {
			t.Errorf("body %s", s)
		}
		io.WriteString(w, `{"content":[{"type":"thinking","thinking":""},{"type":"text","text":"A red mug."}],"stop_reason":"end_turn"}`)
	}))
	defer srv.Close()
	got, err := newClient(t, srv.URL, "").Describe(context.Background(), "what?", []byte{1, 2, 3}, "image/png")
	if err != nil || got != "A red mug." {
		t.Fatalf("got %q err %v", got, err)
	}
}

func TestConfigValidation(t *testing.T) {
	for _, raw := range []string{
		`{"type":"anthropic"}`,
		`{"type":"anthropic","api_key":"k","effort":"turbo"}`,
		`{"type":"anthropic","api_key":"k","nope":true}`,
	} {
		var cfg provider.Config
		_ = json.Unmarshal([]byte(raw), &cfg)
		if _, err := New(cfg, provider.Deps{}); err == nil {
			t.Errorf("expected error for %s", raw)
		}
	}
}
