// Package devsim simulates a Xiaozhi-protocol device (such as Coglet) for
// tests and manual checks: OTA check-in, activation polling, the WebSocket
// handshake, device-side MCP tools, Opus uplink at real-time pace, and
// recording of everything the server sends.
package devsim

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"little-wisdom-server/internal/audio/opus"
)

// Tool is a device-side MCP tool.
type Tool struct {
	Name        string
	Description string
	Schema      json.RawMessage
	Handler     func(args json.RawMessage) (string, error)
}

// Device is a simulated device identity.
type Device struct {
	OTAURL   string
	MAC      string
	ClientID string
	Board    string
	Version  string
	Tools    []Tool
	HTTP     *http.Client
}

func (d *Device) client() *http.Client {
	if d.HTTP != nil {
		return d.HTTP
	}
	return &http.Client{Timeout: 15 * time.Second}
}

// OTAResponse is the parsed check-in response.
type OTAResponse struct {
	WebSocket *struct {
		URL     string `json:"url"`
		Token   string `json:"token"`
		Version int    `json:"version"`
	} `json:"websocket"`
	ServerTime *struct {
		Timestamp      int64 `json:"timestamp"`
		TimezoneOffset int   `json:"timezone_offset"`
	} `json:"server_time"`
	Firmware *struct {
		Version string `json:"version"`
		URL     string `json:"url"`
	} `json:"firmware"`
	Activation *struct {
		Code      string `json:"code"`
		Message   string `json:"message"`
		Challenge string `json:"challenge"`
	} `json:"activation"`
	MQTT json.RawMessage `json:"mqtt"`
}

func (d *Device) headers(req *http.Request) {
	req.Header.Set("Device-Id", d.MAC)
	req.Header.Set("Client-Id", d.ClientID)
	req.Header.Set("User-Agent", d.Board+"/"+d.Version)
	req.Header.Set("Accept-Language", "en-US")
	req.Header.Set("Activation-Version", "1")
	req.Header.Set("Content-Type", "application/json")
}

// CheckIn performs the OTA request the firmware makes at boot.
func (d *Device) CheckIn(ctx context.Context) (*OTAResponse, error) {
	body, _ := json.Marshal(map[string]any{
		"version": 2, "language": "en-US", "mac_address": d.MAC, "uuid": d.ClientID,
		"chip_model_name": "esp32s3",
		"application":     map[string]any{"name": "xiaozhi", "version": d.Version},
		"board":           map[string]any{"type": d.Board, "name": d.Board},
		"protocol":        map[string]any{"features": map[string]bool{"mcp": true}},
	})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.OTAURL, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	d.headers(req)
	resp, err := d.client().Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OTA: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var out OTAResponse
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, fmt.Errorf("OTA: %w", err)
	}
	return &out, nil
}

// PollActivation makes one activation poll and returns the HTTP status
// (202 = still waiting, 200 = activated).
func (d *Device) PollActivation(ctx context.Context) (int, error) {
	u := d.OTAURL
	if strings.HasSuffix(u, "/") {
		u += "activate"
	} else {
		u += "/activate"
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u, strings.NewReader("{}"))
	if err != nil {
		return 0, err
	}
	d.headers(req)
	resp, err := d.client().Do(req)
	if err != nil {
		return 0, err
	}
	resp.Body.Close()
	return resp.StatusCode, nil
}

// Event is something received from the server.
type Event struct {
	At    time.Time
	Type  string // JSON "type", or "audio"
	JSON  map[string]any
	Audio []byte
}

// Str returns a string field of a JSON event.
func (e Event) Str(k string) string {
	s, _ := e.JSON[k].(string)
	return s
}

// ToolCall records a tools/call the server made.
type ToolCall struct {
	Name string
	Args json.RawMessage
}

// Conn is an open session.
type Conn struct {
	dev       *Device
	ws        *websocket.Conn
	SessionID string
	// DownRate is the server's announced downlink sample rate.
	DownRate int

	mu      sync.Mutex
	events  []Event
	calls   []ToolCall
	changed chan struct{}
	err     error
	cancel  context.CancelFunc
	wmu     sync.Mutex
}

// ConnectOptions tunes Connect.
type ConnectOptions struct {
	ProtocolVersion int
	ExtraHeaders    http.Header
	NoHello         bool
}

// Connect opens the WebSocket like the firmware: headers, hello, then wait
// up to 10 s for the server hello.
func (d *Device) Connect(ctx context.Context, url, token string, opts ConnectOptions) (*Conn, error) {
	if opts.ProtocolVersion == 0 {
		opts.ProtocolVersion = 1
	}
	h := http.Header{}
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	h.Set("Protocol-Version", strconv.Itoa(opts.ProtocolVersion))
	h.Set("Device-Id", d.MAC)
	h.Set("Client-Id", d.ClientID)
	for k, v := range opts.ExtraHeaders {
		h[k] = v
	}
	ws, resp, err := websocket.Dial(ctx, url, &websocket.DialOptions{HTTPHeader: h})
	if err != nil {
		if resp != nil {
			return nil, fmt.Errorf("dial: HTTP %d: %w", resp.StatusCode, err)
		}
		return nil, err
	}
	ws.SetReadLimit(1 << 20)
	rctx, cancel := context.WithCancel(context.Background())
	c := &Conn{dev: d, ws: ws, changed: make(chan struct{}), cancel: cancel}
	go c.reader(rctx)
	if opts.NoHello {
		return c, nil
	}
	hello := `{"type":"hello","version":1,"features":{"mcp":true},"transport":"websocket","audio_params":{"format":"opus","sample_rate":16000,"channels":1,"frame_duration":60}}`
	if err := c.sendText(ctx, hello); err != nil {
		c.Close()
		return nil, err
	}
	hctx, hcancel := context.WithTimeout(ctx, 10*time.Second)
	defer hcancel()
	ev, err := c.WaitFor(hctx, func(e Event) bool { return e.Type == "hello" })
	if err != nil {
		c.Close()
		return nil, fmt.Errorf("no server hello: %w", err)
	}
	if ev.Str("transport") != "websocket" {
		c.Close()
		return nil, errors.New("server hello has wrong transport")
	}
	c.mu.Lock()
	c.SessionID = ev.Str("session_id")
	c.mu.Unlock()
	c.DownRate = 24000
	if ap, ok := ev.JSON["audio_params"].(map[string]any); ok {
		if r, ok := ap["sample_rate"].(float64); ok {
			c.DownRate = int(r)
		}
	}
	return c, nil
}

func (c *Conn) record(e Event) {
	c.mu.Lock()
	c.events = append(c.events, e)
	close(c.changed)
	c.changed = make(chan struct{})
	c.mu.Unlock()
}

func (c *Conn) reader(ctx context.Context) {
	for {
		typ, data, err := c.ws.Read(ctx)
		if err != nil {
			c.mu.Lock()
			c.err = err
			close(c.changed)
			c.changed = make(chan struct{})
			c.mu.Unlock()
			return
		}
		now := time.Now()
		if typ == websocket.MessageBinary {
			c.record(Event{At: now, Type: "audio", Audio: data})
			continue
		}
		var m map[string]any
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		e := Event{At: now, JSON: m}
		e.Type, _ = m["type"].(string)
		if e.Type == "mcp" {
			if p, ok := m["payload"].(map[string]any); ok {
				go c.handleMCP(p)
			}
		}
		c.record(e)
	}
}

func (c *Conn) handleMCP(p map[string]any) {
	method, _ := p["method"].(string)
	id, hasID := p["id"]
	if method == "" || !hasID {
		return // notification or response
	}
	params, _ := p["params"].(map[string]any)
	var result any
	var rpcErr string
	switch method {
	case "initialize":
		result = map[string]any{"protocolVersion": "2024-11-05", "capabilities": map[string]any{"tools": map[string]any{}},
			"serverInfo": map[string]any{"name": c.dev.Board, "version": c.dev.Version}}
	case "tools/list":
		var list []map[string]any
		for _, t := range c.dev.Tools {
			schema := t.Schema
			if schema == nil {
				schema = json.RawMessage(`{"type":"object","properties":{}}`)
			}
			list = append(list, map[string]any{"name": t.Name, "description": t.Description, "inputSchema": schema})
		}
		result = map[string]any{"tools": list}
	case "tools/call":
		name, _ := params["name"].(string)
		args, _ := json.Marshal(params["arguments"])
		c.mu.Lock()
		c.calls = append(c.calls, ToolCall{Name: name, Args: args})
		c.mu.Unlock()
		rpcErr = "Unknown tool: " + name
		for _, t := range c.dev.Tools {
			if t.Name == name {
				rpcErr = ""
				out, err := t.Handler(args)
				if err != nil {
					rpcErr = err.Error()
				} else {
					result = map[string]any{"content": []map[string]any{{"type": "text", "text": out}}, "isError": false}
				}
			}
		}
	default:
		rpcErr = "Method not implemented: " + method
	}
	resp := map[string]any{"jsonrpc": "2.0", "id": id}
	if rpcErr != "" {
		resp["error"] = map[string]any{"message": rpcErr} // the firmware sends no code
	} else {
		resp["result"] = result
	}
	c.mu.Lock()
	sid := c.SessionID
	c.mu.Unlock()
	msg, _ := json.Marshal(map[string]any{"session_id": sid, "type": "mcp", "payload": resp})
	_ = c.sendText(context.Background(), string(msg))
}

func (c *Conn) sendText(ctx context.Context, s string) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.ws.Write(ctx, websocket.MessageText, []byte(s))
}

// SendJSON sends a message.
func (c *Conn) SendJSON(ctx context.Context, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.sendText(ctx, string(b))
}

// SendRaw sends a text frame verbatim (for malformed-input tests).
func (c *Conn) SendRaw(ctx context.Context, s string) error { return c.sendText(ctx, s) }

// Listen sends a listen message.
func (c *Conn) Listen(ctx context.Context, state, mode, text string) error {
	m := map[string]any{"session_id": c.SessionID, "type": "listen", "state": state}
	if mode != "" {
		m["mode"] = mode
	}
	if text != "" {
		m["text"] = text
	}
	return c.SendJSON(ctx, m)
}

// Abort interrupts the server's reply.
func (c *Conn) Abort(ctx context.Context) error {
	return c.SendJSON(ctx, map[string]any{"session_id": c.SessionID, "type": "abort", "reason": "wake_word_detected"})
}

// SendPCM encodes 16 kHz mono PCM to 60 ms Opus frames and sends them.
// With realtime set, frames are paced at 60 ms like a real device.
func (c *Conn) SendPCM(ctx context.Context, pcm []int16, realtime bool) error {
	enc, err := opus.NewEncoder(16000, 60, 24000)
	if err != nil {
		return err
	}
	frames, err := enc.EncodeAll(pcm)
	if err != nil {
		return err
	}
	start := time.Now()
	for i, f := range frames {
		if realtime {
			if d := time.Until(start.Add(time.Duration(i) * 60 * time.Millisecond)); d > 0 {
				select {
				case <-time.After(d):
				case <-ctx.Done():
					return ctx.Err()
				}
			}
		}
		c.wmu.Lock()
		err := c.ws.Write(ctx, websocket.MessageBinary, f)
		c.wmu.Unlock()
		if err != nil {
			return err
		}
	}
	return nil
}

// SendBinary sends a raw binary frame.
func (c *Conn) SendBinary(ctx context.Context, b []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	return c.ws.Write(ctx, websocket.MessageBinary, b)
}

// WaitFor blocks until an event matching pred has been received (including
// ones already received) and returns the first match.
func (c *Conn) WaitFor(ctx context.Context, pred func(Event) bool) (Event, error) {
	seen := 0
	for {
		c.mu.Lock()
		for ; seen < len(c.events); seen++ {
			if pred(c.events[seen]) {
				e := c.events[seen]
				c.mu.Unlock()
				return e, nil
			}
		}
		ch, err := c.changed, c.err
		c.mu.Unlock()
		if err != nil {
			return Event{}, fmt.Errorf("connection closed: %w", err)
		}
		select {
		case <-ch:
		case <-ctx.Done():
			return Event{}, ctx.Err()
		}
	}
}

// Closed returns the read error once the server has closed the connection.
func (c *Conn) Closed() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.err
}

// Events returns everything received so far.
func (c *Conn) Events() []Event {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Event(nil), c.events...)
}

// ToolCalls returns the device tool calls the server made.
func (c *Conn) ToolCalls() []ToolCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]ToolCall(nil), c.calls...)
}

// DecodeAudio decodes the given audio events to PCM at the downlink rate.
func (c *Conn) DecodeAudio(events []Event) ([]int16, error) {
	dec, err := opus.NewDecoder(c.DownRate, 1)
	if err != nil {
		return nil, err
	}
	var out []int16
	for _, e := range events {
		if e.Type != "audio" {
			continue
		}
		p, err := dec.Decode(e.Audio)
		if err != nil {
			return out, err
		}
		out = append(out, p...)
	}
	return out, nil
}

// Close closes the connection.
func (c *Conn) Close() {
	c.cancel()
	_ = c.ws.Close(websocket.StatusNormalClosure, "")
}
