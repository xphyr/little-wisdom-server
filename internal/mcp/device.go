package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"little-wisdom-server/internal/tools"
)

// DeviceClient is the MCP client for the tools a device exposes over its
// WebSocket session. Responses are delivered by the session's reader via
// Handle, which never blocks, so a tool response is processed even while an
// LLM turn is running.
type DeviceClient struct {
	// send writes one MCP payload to the device (wrapped by the session in
	// {"type":"mcp","payload":...}). It must be safe for concurrent use.
	send func(payload []byte) error

	nextID  atomic.Int64 // unique per connection across all methods
	mu      sync.Mutex
	pending map[int64]chan *Message
	tools   []Tool
	ready   chan struct{} // closed when tools/list finished (or failed)
	closed  bool
}

// NewDeviceClient returns a client that writes through send.
func NewDeviceClient(send func(payload []byte) error) *DeviceClient {
	return &DeviceClient{send: send, pending: map[int64]chan *Message{}, ready: make(chan struct{})}
}

// VisionConfig is advertised to camera devices in initialize.
type VisionConfig struct {
	URL   string `json:"url"`
	Token string `json:"token,omitempty"`
}

// Start runs initialize, notifications/initialized and tools/list. It
// returns when the tool list is known or ctx ends; Ready is closed either
// way.
func (c *DeviceClient) Start(ctx context.Context, info ClientInfo, vision *VisionConfig) error {
	defer close(c.ready)
	caps := map[string]any{}
	if vision != nil {
		caps["vision"] = vision
	}
	params := map[string]any{"protocolVersion": ProtocolVersion, "capabilities": caps, "clientInfo": info}
	ictx, cancel := context.WithTimeout(ctx, 10*time.Second)
	_, err := c.call(ictx, "initialize", params)
	cancel()
	if err != nil {
		return fmt.Errorf("initialize: %w", err)
	}
	if err := c.notify("notifications/initialized"); err != nil {
		return err
	}
	var all []Tool
	cursor := ""
	for page := 0; page < MaxPages; page++ {
		p := map[string]any{}
		if cursor != "" {
			p["cursor"] = cursor
		}
		lctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		raw, err := c.call(lctx, "tools/list", p)
		cancel()
		if err != nil {
			return fmt.Errorf("tools/list: %w", err)
		}
		var res ListToolsResult
		if err := json.Unmarshal(raw, &res); err != nil {
			return fmt.Errorf("tools/list: %w", err)
		}
		for _, t := range res.Tools {
			if len(all) >= MaxTools {
				break
			}
			if t.Name == "" || len(t.Name) > 128 {
				continue
			}
			all = append(all, t)
		}
		if res.NextCursor == "" || res.NextCursor == cursor || len(all) >= MaxTools {
			break
		}
		cursor = res.NextCursor
	}
	c.mu.Lock()
	c.tools = all
	c.mu.Unlock()
	return nil
}

// Ready is closed once Start has finished.
func (c *DeviceClient) Ready() <-chan struct{} { return c.ready }

// Tools returns the device's tools wrapped for the model. Each call goes
// through CallTool with timeout.
func (c *DeviceClient) Tools(timeout time.Duration) []tools.Tool {
	c.mu.Lock()
	list := append([]Tool(nil), c.tools...)
	c.mu.Unlock()
	out := make([]tools.Tool, 0, len(list))
	for _, t := range list {
		name := t.Name
		out = append(out, tools.Tool{
			Name:        name,
			Description: t.Description,
			Schema:      NormalizeSchema(t.InputSchema),
			Source:      "device",
			Call: func(ctx context.Context, args json.RawMessage) (string, error) {
				ctx, cancel := context.WithTimeout(ctx, timeout)
				defer cancel()
				res, err := c.CallTool(ctx, name, args)
				if err != nil {
					return "", err
				}
				if res.IsError {
					return "", errors.New(res.Text())
				}
				return res.Text(), nil
			},
		})
	}
	return out
}

// CallTool invokes a device tool.
func (c *DeviceClient) CallTool(ctx context.Context, name string, args json.RawMessage) (*CallToolResult, error) {
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`{}`)
	}
	raw, err := c.call(ctx, "tools/call", map[string]any{"name": name, "arguments": args})
	if err != nil {
		return nil, err
	}
	var res CallToolResult
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("tools/call: bad result: %w", err)
	}
	return &res, nil
}

func (c *DeviceClient) call(ctx context.Context, method string, params any) (json.RawMessage, error) {
	id := c.nextID.Add(1)
	p, err := json.Marshal(params)
	if err != nil {
		return nil, err
	}
	msg, err := json.Marshal(Message{JSONRPC: "2.0", ID: json.RawMessage(strconv.FormatInt(id, 10)), Method: method, Params: p})
	if err != nil {
		return nil, err
	}
	ch := make(chan *Message, 1)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, errors.New("session closed")
	}
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()
	if err := c.send(msg); err != nil {
		return nil, err
	}
	select {
	case resp, ok := <-ch:
		if !ok {
			return nil, errors.New("session closed")
		}
		if resp.Error != nil {
			return nil, resp.Error
		}
		return resp.Result, nil
	case <-ctx.Done():
		return nil, fmt.Errorf("%s: %w", method, ctx.Err())
	}
}

func (c *DeviceClient) notify(method string) error {
	msg, err := json.Marshal(Message{JSONRPC: "2.0", Method: method})
	if err != nil {
		return err
	}
	return c.send(msg)
}

// Handle processes one MCP payload received from the device. It never
// blocks. Requests from the device get a method-not-found error.
func (c *DeviceClient) Handle(payload []byte) {
	var m Message
	if err := json.Unmarshal(payload, &m); err != nil || m.JSONRPC != "2.0" {
		return
	}
	switch {
	case m.IsResponse():
		id, err := strconv.ParseInt(string(m.ID), 10, 64)
		if err != nil {
			return
		}
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id) // late or duplicate responses are dropped
		c.mu.Unlock()
		if ch != nil {
			ch <- &m // buffered, never blocks
		}
	case m.IsRequest():
		reply, _ := json.Marshal(Message{JSONRPC: "2.0", ID: m.ID, Error: &RPCError{Code: CodeMethodNotFound, Message: "method not found"}})
		_ = c.send(reply)
	}
}

// Close fails all pending calls.
func (c *DeviceClient) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return
	}
	c.closed = true
	for id, ch := range c.pending {
		close(ch)
		delete(c.pending, id)
	}
}
