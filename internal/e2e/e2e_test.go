// Package e2e runs the whole server in-process against the device
// simulator, with scripted LLM/ASR/TTS providers and the real energy VAD.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"little-wisdom-server/internal/app"
	"little-wisdom-server/internal/config"
	"little-wisdom-server/internal/devsim"
	"little-wisdom-server/internal/provider"
	_ "little-wisdom-server/internal/provider/vad/energy"
)

// ---------------------------------------------------------------- fakes

type fakeASR struct{ text string }

func (f *fakeASR) SampleRate() int { return 16000 }
func (f *fakeASR) NewStream(ctx context.Context, _ provider.ASROptions) (provider.ASRStream, error) {
	return &fakeStream{text: f.text}, nil
}

type fakeStream struct {
	mu   sync.Mutex
	n    int
	text string
}

func (s *fakeStream) Write(p []int16) error { s.mu.Lock(); s.n += len(p); s.mu.Unlock(); return nil }
func (s *fakeStream) Finish(context.Context) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.n < 16000*3/10 {
		return "", nil
	}
	return s.text, nil
}
func (s *fakeStream) Close() error { return nil }

// fakeLLM replies from a script and records requests.
type fakeLLM struct {
	mu    sync.Mutex
	reqs  []provider.ChatRequest
	reply func(req provider.ChatRequest) ([]string, []provider.ToolCall)
	delay time.Duration // between text chunks
}

func (f *fakeLLM) Stream(ctx context.Context, req provider.ChatRequest) (<-chan provider.ChatEvent, error) {
	f.mu.Lock()
	f.reqs = append(f.reqs, req)
	f.mu.Unlock()
	chunks, calls := f.reply(req)
	ch := make(chan provider.ChatEvent)
	go func() {
		defer close(ch)
		for _, c := range chunks {
			select {
			case ch <- provider.ChatEvent{Text: c}:
			case <-ctx.Done():
				ch <- provider.ChatEvent{Err: ctx.Err()}
				return
			}
			if f.delay > 0 {
				time.Sleep(f.delay)
			}
		}
		ch <- provider.ChatEvent{Done: true, ToolCalls: calls}
	}()
	return ch, nil
}

func (f *fakeLLM) requests() []provider.ChatRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]provider.ChatRequest(nil), f.reqs...)
}

// fakeTTS returns 40 ms of tone per character at 22050 Hz, which also
// exercises resampling to the 24 kHz downlink.
type fakeTTS struct{}

func (fakeTTS) Synthesize(ctx context.Context, text string, _ provider.TTSOptions) (provider.Audio, error) {
	const rate = 22050
	n := min(len(text)*rate*40/1000, rate*3)
	return provider.Audio{PCM: tone(n, rate, 330, 6000), SampleRate: rate}, nil
}

func tone(n, rate int, hz, amp float64) []int16 {
	out := make([]int16, n)
	for i := range out {
		out[i] = int16(amp * math.Sin(2*math.Pi*hz*float64(i)/float64(rate)))
	}
	return out
}

// ---------------------------------------------------------------- harness

type harness struct {
	t      *testing.T
	app    *app.App
	srv    *httptest.Server
	admin  *httptest.Server
	llm    *fakeLLM
	otaURL string
}

const testMAC = "aa:bb:cc:00:11:22"

func newHarness(t *testing.T, llm *fakeLLM, mutate func(*config.Config)) *harness {
	t.Helper()
	cfg := config.Defaults()
	cfg.DataDir = t.TempDir()
	cfg.Devices.Allow = []string{testMAC}
	cfg.Session.HistoryTurns = 4
	if mutate != nil {
		mutate(cfg)
	}
	vad, err := provider.NewVAD(cfg.VAD, provider.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	if llm == nil {
		llm = &fakeLLM{reply: func(provider.ChatRequest) ([]string, []provider.ToolCall) {
			return []string{"😊 Hello there. ", "Nice to meet you!"}, nil
		}}
	}
	prov := &app.Providers{ASR: &fakeASR{text: "please set the volume to fifty"}, LLM: llm, TTS: fakeTTS{}, VAD: vad}

	ts := httptest.NewUnstartedServer(nil)
	cfg.Server.PublicURL = "http://" + ts.Listener.Addr().String()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if os.Getenv("E2E_LOG") != "" {
		log = slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	a, err := app.New(cfg, prov, log, "test")
	if err != nil {
		t.Fatal(err)
	}
	ts.Config.Handler = a.Device
	ts.Start()
	adm := httptest.NewServer(a.Admin)
	h := &harness{t: t, app: a, srv: ts, admin: adm, llm: llm, otaURL: ts.URL + cfg.Server.OTAPath}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		a.Shutdown(ctx)
		ts.Close()
		adm.Close()
	})
	return h
}

func (h *harness) device(mac string) *devsim.Device {
	return &devsim.Device{
		OTAURL: h.otaURL, MAC: mac, ClientID: "6f1b8a4e-2c7d-4b5e-9a10-3c2d1e0f9a8b",
		Board: "cognog-v3", Version: "2.0.0",
		Tools: []devsim.Tool{{
			Name:        "self.audio_speaker.set_volume",
			Description: "Set the volume of the audio speaker.",
			Schema:      json.RawMessage(`{"type":"object","properties":{"volume":{"type":"integer","minimum":0,"maximum":100}},"required":["volume"]}`),
			Handler:     func(json.RawMessage) (string, error) { return "true", nil },
		}},
	}
}

func (h *harness) connect(ctx context.Context, d *devsim.Device) *devsim.Conn {
	h.t.Helper()
	res, err := d.CheckIn(ctx)
	if err != nil {
		h.t.Fatal(err)
	}
	if res.WebSocket == nil || res.WebSocket.Token == "" {
		h.t.Fatalf("no websocket token in OTA response")
	}
	c, err := d.Connect(ctx, res.WebSocket.URL, res.WebSocket.Token, devsim.ConnectOptions{})
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(c.Close)
	// Wait until the server has listed the device's tools.
	if _, err := c.WaitFor(ctx, func(e devsim.Event) bool {
		p, _ := e.JSON["payload"].(map[string]any)
		return e.Type == "mcp" && p["method"] == "tools/list"
	}); err != nil {
		h.t.Fatal(err)
	}
	time.Sleep(50 * time.Millisecond)
	return c
}

// speech is 1.2 s of syllable-like sound (a tone whose loudness rises and
// falls at 4 Hz) followed by silence long enough for the VAD to end it.
func speech() []int16 {
	n := 16000 * 12 / 10
	out := make([]int16, n, n+16000*12/10)
	for i := range out {
		env := 0.5 + 0.5*math.Sin(2*math.Pi*4*float64(i)/16000)
		out[i] = int16(12000 * env * env * math.Sin(2*math.Pi*220*float64(i)/16000))
	}
	return append(out, make([]int16, 16000*12/10)...)
}

func isTTS(state string) func(devsim.Event) bool {
	return func(e devsim.Event) bool { return e.Type == "tts" && e.Str("state") == state }
}

func ctxT(t *testing.T, d time.Duration) context.Context {
	ctx, cancel := context.WithTimeout(context.Background(), d)
	t.Cleanup(cancel)
	return ctx
}

// ---------------------------------------------------------------- tests

func TestActivationFlow(t *testing.T) {
	h := newHarness(t, nil, nil)
	ctx := ctxT(t, 10*time.Second)
	d := h.device("02:00:00:00:00:99") // not on the allow list

	res, err := d.CheckIn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if res.WebSocket != nil {
		t.Fatal("unapproved device must not get a websocket token")
	}
	if res.Activation == nil || len(res.Activation.Code) != 6 || res.Activation.Challenge == "" {
		t.Fatalf("expected activation code and challenge, got %+v", res.Activation)
	}
	if res.MQTT != nil {
		t.Fatal("mqtt section must not be sent")
	}
	if st, _ := d.PollActivation(ctx); st != http.StatusAccepted {
		t.Fatalf("poll before approval: %d", st)
	}

	// Admin API needs the token.
	resp, _ := http.Post(h.admin.URL+"/api/activate", "application/json", strings.NewReader(`{"code":"`+res.Activation.Code+`"}`))
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("admin without token: %d", resp.StatusCode)
	}
	resp.Body.Close()
	tok, err := os.ReadFile(filepath.Join(h.app.Config.DataDir, "admin.token"))
	if err != nil {
		t.Fatal(err)
	}
	req, _ := http.NewRequest(http.MethodPost, h.admin.URL+"/api/activate", strings.NewReader(`{"code":"`+res.Activation.Code+`"}`))
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(string(tok)))
	resp, err = http.DefaultClient.Do(req)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("approve: %v %v", err, resp.Status)
	}
	resp.Body.Close()

	if st, _ := d.PollActivation(ctx); st != http.StatusOK {
		t.Fatalf("poll after approval: %d", st)
	}
	res, err = d.CheckIn(ctx)
	if err != nil || res.WebSocket == nil || res.WebSocket.Token == "" || res.Activation != nil {
		t.Fatalf("approved check-in: %+v %v", res, err)
	}
	if !strings.HasPrefix(res.WebSocket.URL, "ws://") {
		t.Fatalf("websocket url %q", res.WebSocket.URL)
	}

	// Same MAC, different install: must not get the token, and must not
	// knock the original device off.
	spoof := h.device("02:00:00:00:00:99")
	spoof.ClientID = "11111111-2222-4333-8444-555555555555"
	sres, err := spoof.CheckIn(ctx)
	if err != nil || sres.WebSocket != nil || sres.Activation == nil {
		t.Fatalf("spoofed install got %+v %v", sres, err)
	}
	if res2, _ := d.CheckIn(ctx); res2.WebSocket == nil || res2.WebSocket.Token != res.WebSocket.Token {
		t.Fatal("original device lost its token")
	}
}

func TestAuthRejections(t *testing.T) {
	h := newHarness(t, nil, nil)
	ctx := ctxT(t, 10*time.Second)
	d := h.device(testMAC)
	res, err := d.CheckIn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	url, token := res.WebSocket.URL, res.WebSocket.Token

	cases := map[string]func() error{
		"no token":    func() error { _, err := d.Connect(ctx, url, "", devsim.ConnectOptions{}); return err },
		"wrong token": func() error { _, err := d.Connect(ctx, url, token+"x", devsim.ConnectOptions{}); return err },
		"other client id": func() error {
			d2 := h.device(testMAC)
			d2.ClientID = "11111111-2222-4333-8444-555555555555"
			_, err := d2.Connect(ctx, url, token, devsim.ConnectOptions{})
			return err
		},
		"browser origin": func() error {
			_, err := d.Connect(ctx, url, token, devsim.ConnectOptions{ExtraHeaders: http.Header{"Origin": {"https://evil.example"}}})
			return err
		},
		"bad protocol version": func() error {
			_, err := d.Connect(ctx, url, token, devsim.ConnectOptions{ProtocolVersion: 9})
			return err
		},
	}
	for name, fn := range cases {
		if err := fn(); err == nil {
			t.Errorf("%s: connection was accepted", name)
		}
	}
	// And the right credentials work.
	c, err := d.Connect(ctx, url, token, devsim.ConnectOptions{})
	if err != nil {
		t.Fatal(err)
	}
	c.Close()
}

func TestConversationWithDeviceTool(t *testing.T) {
	llm := &fakeLLM{reply: func(req provider.ChatRequest) ([]string, []provider.ToolCall) {
		last := req.Messages[len(req.Messages)-1]
		if last.Role == provider.RoleTool {
			return []string{"😊 Done! ", "The volume is now fifty. ", "Anything else?"}, nil
		}
		for _, tdef := range req.Tools {
			if tdef.Name == "self_audio_speaker_set_volume" {
				return []string{"Okay."}, []provider.ToolCall{{ID: "c1", Name: tdef.Name, Arguments: json.RawMessage(`{"volume":50}`)}}
			}
		}
		return []string{"I can't find the volume control."}, nil
	}}
	h := newHarness(t, llm, nil)
	ctx := ctxT(t, 30*time.Second)
	c := h.connect(ctx, h.device(testMAC))

	if err := c.Listen(ctx, "start", "auto", ""); err != nil {
		t.Fatal(err)
	}
	if err := c.SendPCM(ctx, speech(), true); err != nil {
		t.Fatal(err)
	}
	stop, err := c.WaitFor(ctx, isTTS("stop"))
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(300 * time.Millisecond) // catch any stray messages after stop

	ev := c.Events()
	var order []string
	var audio []devsim.Event
	stops := 0
	for _, e := range ev {
		switch e.Type {
		case "stt":
			order = append(order, "stt:"+e.Str("text"))
		case "tts":
			order = append(order, "tts:"+e.Str("state"))
			if e.Str("state") == "stop" {
				stops++
			}
			if e.Str("session_id") != c.SessionID {
				t.Errorf("tts message without session id")
			}
		case "llm":
			order = append(order, "llm:"+e.Str("emotion"))
		case "audio":
			audio = append(audio, e)
			if e.At.After(stop.At) {
				t.Errorf("audio frame after tts stop")
			}
		}
	}
	if stops != 1 {
		t.Errorf("tts stop sent %d times, want 1: %v", stops, order)
	}
	want := []string{"stt:please set the volume to fifty", "tts:start", "llm:thinking"}
	if len(order) < 3 || strings.Join(order[:3], ",") != strings.Join(want, ",") {
		t.Errorf("message order = %v", order)
	}
	joined := strings.Join(order, ",")
	for _, w := range []string{"llm:happy", "tts:sentence_start", "tts:sentence_end"} {
		if !strings.Contains(joined, w) {
			t.Errorf("missing %s in %v", w, order)
		}
	}
	calls := c.ToolCalls()
	if len(calls) != 1 || calls[0].Name != "self.audio_speaker.set_volume" || string(calls[0].Args) != `{"volume":50}` {
		t.Errorf("device tool calls = %+v", calls)
	}

	// Audio must decode and be paced roughly in real time.
	pcm, err := c.DecodeAudio(audio)
	if err != nil {
		t.Fatalf("decode reply: %v", err)
	}
	if len(audio) < 10 || len(pcm) != len(audio)*1440 {
		t.Fatalf("got %d frames / %d samples", len(audio), len(pcm))
	}
	span := audio[len(audio)-1].At.Sub(audio[0].At)
	minSpan := time.Duration(len(audio)-1-3) * 60 * time.Millisecond * 8 / 10
	if span < minSpan {
		t.Errorf("audio was not paced: %d frames in %v (want >= %v)", len(audio), span, minSpan)
	}
	if gap := stop.At.Sub(audio[len(audio)-1].At); gap < 100*time.Millisecond {
		t.Errorf("tts stop sent %v after the last frame; the device would still be playing", gap)
	}

	// The tool round must carry the tool result back to the model.
	reqs := llm.requests()
	if len(reqs) != 2 {
		t.Fatalf("LLM called %d times", len(reqs))
	}
	last := reqs[1].Messages[len(reqs[1].Messages)-1]
	if last.Role != provider.RoleTool || last.ToolCallID != "c1" || last.Content != "true" {
		t.Errorf("tool result message = %+v", last)
	}
}

func TestAbortStopsPlayback(t *testing.T) {
	llm := &fakeLLM{reply: func(provider.ChatRequest) ([]string, []provider.ToolCall) {
		var s []string
		for range 12 {
			s = append(s, "This is a long sentence that keeps going for a while. ")
		}
		return s, nil
	}}
	h := newHarness(t, llm, nil)
	ctx := ctxT(t, 30*time.Second)
	c := h.connect(ctx, h.device(testMAC))
	_ = c.Listen(ctx, "start", "auto", "")
	_ = c.SendPCM(ctx, speech(), true)

	if _, err := c.WaitFor(ctx, func(e devsim.Event) bool { return e.Type == "audio" }); err != nil {
		t.Fatal(err)
	}
	abortAt := time.Now()
	if err := c.Abort(ctx); err != nil {
		t.Fatal(err)
	}
	stop, err := c.WaitFor(ctx, isTTS("stop"))
	if err != nil {
		t.Fatal(err)
	}
	if d := stop.At.Sub(abortAt); d > 500*time.Millisecond {
		t.Errorf("tts stop took %v after abort", d)
	}
	time.Sleep(400 * time.Millisecond)
	stops := 0
	for _, e := range c.Events() {
		if e.Type == "audio" && e.At.After(stop.At.Add(50*time.Millisecond)) {
			t.Errorf("audio after abort")
			break
		}
		if e.Type == "tts" && e.Str("state") == "stop" {
			stops++
		}
	}
	if stops != 1 {
		t.Errorf("%d tts stops", stops)
	}
}

func TestDeviceCueStartsTurn(t *testing.T) {
	h := newHarness(t, nil, nil)
	ctx := ctxT(t, 20*time.Second)
	c := h.connect(ctx, h.device(testMAC))
	_ = c.Listen(ctx, "detect", "", "（有提醒到点了）")
	_ = c.Listen(ctx, "start", "auto", "")
	if _, err := c.WaitFor(ctx, isTTS("stop")); err != nil {
		t.Fatal(err)
	}
	reqs := h.llm.requests()
	if len(reqs) == 0 {
		t.Fatal("LLM not called for cue")
	}
	last := reqs[0].Messages[len(reqs[0].Messages)-1].Content
	if !strings.Contains(last, "reminder") || !strings.Contains(last, "Automatic event") {
		t.Errorf("cue prompt = %q", last)
	}
	for _, e := range c.Events() {
		if e.Type == "stt" {
			t.Error("cue must not be echoed as user speech")
		}
	}
}

func TestWakeWordDoesNotCallLLM(t *testing.T) {
	h := newHarness(t, nil, nil)
	ctx := ctxT(t, 10*time.Second)
	c := h.connect(ctx, h.device(testMAC))
	_ = c.Listen(ctx, "detect", "", "hello coglet")
	_ = c.Listen(ctx, "start", "auto", "")
	time.Sleep(500 * time.Millisecond)
	if n := len(h.llm.requests()); n != 0 {
		t.Errorf("wake word triggered %d LLM calls", n)
	}
}

func TestMalformedInputSurvives(t *testing.T) {
	h := newHarness(t, nil, nil)
	ctx := ctxT(t, 20*time.Second)
	c := h.connect(ctx, h.device(testMAC))
	for _, m := range []string{
		`not json`, `{}`, `{"type":5}`, `{"type":"listen"}`, `{"type":"listen","state":7}`,
		`{"type":"mcp","payload":"x"}`, `{"type":"mcp","payload":{"jsonrpc":"2.0","id":99,"result":{}}}`,
		`{"type":"abort"}`, `{"type":"iot","descriptors":[1,2]}`, `{"type":"whatever"}`, `[1,2,3]`,
	} {
		if err := c.SendRaw(ctx, m); err != nil {
			t.Fatal(err)
		}
	}
	_ = c.SendBinary(ctx, []byte{0xff, 0x00, 0x13})
	// Still alive: a normal turn works.
	_ = c.Listen(ctx, "start", "auto", "")
	_ = c.SendPCM(ctx, speech(), true)
	if _, err := c.WaitFor(ctx, isTTS("stop")); err != nil {
		t.Fatalf("session did not survive malformed input: %v", err)
	}
	// A device-initiated JSON-RPC request gets an error response.
	_ = c.SendRaw(ctx, `{"type":"mcp","payload":{"jsonrpc":"2.0","id":7,"method":"sampling/createMessage"}}`)
	if _, err := c.WaitFor(ctx, func(e devsim.Event) bool {
		p, _ := e.JSON["payload"].(map[string]any)
		return e.Type == "mcp" && p["id"] == float64(7) && p["error"] != nil
	}); err != nil {
		t.Errorf("no error reply to device request: %v", err)
	}
	// An oversized frame closes the connection.
	_ = c.SendRaw(ctx, `{"type":"x","pad":"`+strings.Repeat("a", 70<<10)+`"}`)
	deadline := time.Now().Add(3 * time.Second)
	for c.Closed() == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if c.Closed() == nil {
		t.Error("oversized frame did not close the connection")
	}
}

func TestDuplicateHelloCloses(t *testing.T) {
	h := newHarness(t, nil, nil)
	ctx := ctxT(t, 10*time.Second)
	c := h.connect(ctx, h.device(testMAC))
	_ = c.SendRaw(ctx, `{"type":"hello","transport":"websocket"}`)
	deadline := time.Now().Add(3 * time.Second)
	for c.Closed() == nil && time.Now().Before(deadline) {
		time.Sleep(20 * time.Millisecond)
	}
	if c.Closed() == nil {
		t.Error("second hello did not close the connection")
	}
}

func TestIdleSessionCloses(t *testing.T) {
	h := newHarness(t, nil, func(c *config.Config) { c.Session.IdleTimeout.Duration = time.Second })
	ctx := ctxT(t, 10*time.Second)
	c := h.connect(ctx, h.device(testMAC))
	_ = c.Listen(ctx, "start", "auto", "")
	_ = c.SendPCM(ctx, make([]int16, 16000/2), true) // silence
	deadline := time.Now().Add(4 * time.Second)
	for c.Closed() == nil && time.Now().Before(deadline) {
		time.Sleep(50 * time.Millisecond)
	}
	if c.Closed() == nil {
		t.Error("idle session was not closed")
	}
}

func TestNoHelloTimesOut(t *testing.T) {
	h := newHarness(t, nil, func(c *config.Config) { c.Session.HelloTimeout.Duration = 300 * time.Millisecond })
	ctx := ctxT(t, 10*time.Second)
	d := h.device(testMAC)
	res, _ := d.CheckIn(ctx)
	c, err := d.Connect(ctx, res.WebSocket.URL, res.WebSocket.Token, devsim.ConnectOptions{NoHello: true})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	time.Sleep(time.Second)
	if c.Closed() == nil {
		t.Error("connection without hello was not closed")
	}
}

func TestOTAValidation(t *testing.T) {
	h := newHarness(t, nil, nil)
	post := func(hdr map[string]string, body string) int {
		req, _ := http.NewRequest(http.MethodPost, h.otaURL, bytes.NewReader([]byte(body)))
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	ok := map[string]string{"Device-Id": "AA-BB-CC-00-11-22", "Client-Id": "6f1b8a4e-2c7d-4b5e-9a10-3c2d1e0f9a8b"}
	if s := post(ok, `{}`); s != 200 {
		t.Errorf("normalised MAC rejected: %d", s)
	}
	if s := post(map[string]string{"Client-Id": ok["Client-Id"]}, `{}`); s != 400 {
		t.Errorf("missing Device-Id: %d", s)
	}
	if s := post(map[string]string{"Device-Id": "../../etc/passwd", "Client-Id": ok["Client-Id"]}, `{}`); s != 400 {
		t.Errorf("bad Device-Id: %d", s)
	}
	if s := post(ok, `[1,2]`); s != 400 {
		t.Errorf("non-object body: %d", s)
	}
	if s := post(ok, `{"uuid":"11111111-2222-4333-8444-555555555555"}`); s != 400 {
		t.Errorf("uuid mismatch: %d", s)
	}
}
