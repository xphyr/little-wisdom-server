package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

// Transport carries JSON-RPC messages to and from an MCP server.
type Transport interface {
	// Send delivers one encoded JSON-RPC message.
	Send(ctx context.Context, msg []byte) error
	// Recv returns the channel of incoming encoded messages. It is closed
	// when the transport stops (peer exited, Close was called).
	Recv() <-chan []byte
	// Close stops the transport and releases its resources.
	Close() error
}

// ErrClosed is returned for calls on a client whose transport has stopped.
var ErrClosed = errors.New("mcp: connection closed")

// DefaultCallTimeout applies to calls whose context has no deadline.
const DefaultCallTimeout = 30 * time.Second

// InitializeResult is the result of the initialize request.
type InitializeResult struct {
	ProtocolVersion string          `json:"protocolVersion"`
	Capabilities    json.RawMessage `json:"capabilities,omitempty"`
	ServerInfo      ClientInfo      `json:"serverInfo"`
	Instructions    string          `json:"instructions,omitempty"`
}

// Client is a JSON-RPC 2.0 MCP client over a Transport. It is safe for
// concurrent use.
type Client struct {
	t      Transport
	logger *slog.Logger

	nextID  atomic.Int64
	mu      sync.Mutex
	pending map[int64]chan *Message

	done      chan struct{}
	closeOnce sync.Once
}

// NewClient starts a client reading from t. The client owns t and closes it
// on Close.
func NewClient(t Transport, logger *slog.Logger) *Client {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	c := &Client{
		t:       t,
		logger:  logger,
		pending: map[int64]chan *Message{},
		done:    make(chan struct{}),
	}
	go c.readLoop()
	return c
}

// Done is closed when the transport stops.
func (c *Client) Done() <-chan struct{} { return c.done }

// Close stops the client and its transport.
func (c *Client) Close() error {
	err := c.t.Close()
	c.closeOnce.Do(func() { close(c.done) })
	return err
}

func (c *Client) readLoop() {
	defer func() {
		if r := recover(); r != nil {
			c.logger.Error("mcp client read loop panic", "panic", r)
		}
		c.closeOnce.Do(func() { close(c.done) })
	}()
	for raw := range c.t.Recv() {
		c.handle(raw)
	}
}

func (c *Client) handle(raw []byte) {
	var m Message
	if err := json.Unmarshal(raw, &m); err != nil {
		c.logger.Debug("mcp: ignoring malformed message", "err", err)
		return
	}
	switch {
	case m.IsResponse():
		id, ok := parseID(m.ID)
		if !ok {
			c.logger.Debug("mcp: response with unknown id")
			return
		}
		c.mu.Lock()
		ch := c.pending[id]
		delete(c.pending, id)
		c.mu.Unlock()
		if ch != nil {
			ch <- &m // buffered; never blocks
		}
	case m.IsRequest():
		reply := Message{JSONRPC: "2.0", ID: m.ID}
		if m.Method == "ping" {
			reply.Result = json.RawMessage(`{}`)
		} else {
			reply.Error = &RPCError{Code: CodeMethodNotFound, Message: "method not found: " + m.Method}
		}
		b, err := json.Marshal(reply)
		if err != nil {
			return
		}
		// Reply asynchronously: some transports deliver responses to Send
		// through Recv, so sending from the read loop could deadlock.
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			if err := c.t.Send(ctx, b); err != nil {
				c.logger.Debug("mcp: reply to server request failed", "method", m.Method, "err", err)
			}
		}()
	default:
		// Notifications (and anything else) are ignored.
	}
}

func parseID(raw json.RawMessage) (int64, bool) {
	var n int64
	if err := json.Unmarshal(raw, &n); err == nil {
		return n, true
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if n, err := strconv.ParseInt(s, 10, 64); err == nil {
			return n, true
		}
	}
	return 0, false
}

// Call sends a request and decodes the result into result (if non-nil).
// If ctx has no deadline, DefaultCallTimeout applies.
func (c *Client) Call(ctx context.Context, method string, params, result any) error {
	select {
	case <-c.done:
		return ErrClosed
	default:
	}
	if _, ok := ctx.Deadline(); !ok {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, DefaultCallTimeout)
		defer cancel()
	}
	id := c.nextID.Add(1)
	msg := Message{JSONRPC: "2.0", ID: json.RawMessage(strconv.FormatInt(id, 10)), Method: method}
	if params != nil {
		p, err := json.Marshal(params)
		if err != nil {
			return fmt.Errorf("mcp: encode params: %w", err)
		}
		msg.Params = p
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	ch := make(chan *Message, 1)
	c.mu.Lock()
	c.pending[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pending, id)
		c.mu.Unlock()
	}()

	if err := c.t.Send(ctx, b); err != nil {
		return fmt.Errorf("mcp: %s: %w", method, err)
	}
	select {
	case resp := <-ch:
		if resp.Error != nil {
			return resp.Error
		}
		if result != nil {
			if len(resp.Result) == 0 || string(resp.Result) == "null" {
				return fmt.Errorf("mcp: %s: empty result", method)
			}
			if err := json.Unmarshal(resp.Result, result); err != nil {
				return fmt.Errorf("mcp: %s: decode result: %w", method, err)
			}
		}
		return nil
	case <-ctx.Done():
		return fmt.Errorf("mcp: %s: %w", method, ctx.Err())
	case <-c.done:
		return ErrClosed
	}
}

// Notify sends a notification (no reply expected).
func (c *Client) Notify(ctx context.Context, method string, params any) error {
	msg := Message{JSONRPC: "2.0", Method: method}
	if params != nil {
		p, err := json.Marshal(params)
		if err != nil {
			return err
		}
		msg.Params = p
	}
	b, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	return c.t.Send(ctx, b)
}

// Initialize performs the MCP handshake: initialize, then the
// notifications/initialized notification.
func (c *Client) Initialize(ctx context.Context, info ClientInfo) (*InitializeResult, error) {
	params := map[string]any{
		"protocolVersion": ProtocolVersion,
		"capabilities":    map[string]any{},
		"clientInfo":      info,
	}
	var res InitializeResult
	if err := c.Call(ctx, "initialize", params, &res); err != nil {
		return nil, err
	}
	if err := c.Notify(ctx, "notifications/initialized", nil); err != nil {
		return nil, fmt.Errorf("mcp: notifications/initialized: %w", err)
	}
	return &res, nil
}

// ListTools fetches all pages of tools/list, up to MaxPages pages and
// MaxTools tools.
func (c *Client) ListTools(ctx context.Context) ([]Tool, error) {
	var all []Tool
	cursor := ""
	seen := map[string]bool{}
	for page := 0; page < MaxPages; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		var res ListToolsResult
		if err := c.Call(ctx, "tools/list", params, &res); err != nil {
			return nil, err
		}
		for _, t := range res.Tools {
			if len(all) >= MaxTools {
				return all, nil
			}
			if t.Name == "" {
				continue
			}
			all = append(all, t)
		}
		if res.NextCursor == "" || seen[res.NextCursor] {
			break
		}
		seen[res.NextCursor] = true
		cursor = res.NextCursor
	}
	return all, nil
}

// CallTool invokes a tool. A tool-level failure is reported through the
// result's IsError field, not as an error.
func (c *Client) CallTool(ctx context.Context, name string, args json.RawMessage) (*CallToolResult, error) {
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`{}`)
	}
	params := struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}{name, args}
	var res CallToolResult
	if err := c.Call(ctx, "tools/call", params, &res); err != nil {
		return nil, err
	}
	return &res, nil
}
