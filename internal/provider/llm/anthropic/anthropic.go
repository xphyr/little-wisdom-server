// Package anthropic is an LLM provider for Anthropic's Claude models via the
// native Messages API (streaming, with tool use), using only net/http.
//
// Configuration (type "anthropic"):
//
//	{
//	  "type": "anthropic",
//	  "api_key": "${ANTHROPIC_API_KEY}",     // required
//	  "model": "claude-opus-5-5",            // default claude-opus-5-5
//	  "base_url": "https://api.anthropic.com",
//	  "max_tokens": 2048,                    // default 2048 (includes thinking)
//	  "effort": "low",                       // low|medium|high|xhigh|max; "none" omits it. Default low.
//	  "fallbacks": "default",                // server-side refusal fallback; "none" disables
//	  "temperature": 0.7,                    // optional; rejected by current models, leave unset
//	  "timeout_seconds": 60                  // whole-request timeout, default 60
//	}
//
// Current Claude models always think before answering; "effort" trades that
// depth against latency, and "low" suits a voice assistant. Thinking blocks
// that precede a tool call are kept in memory and replayed with the tool
// results, as the API requires.
//
// The provider also implements provider.VisionModel.
package anthropic

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"little-wisdom-server/internal/provider"
	"little-wisdom-server/internal/provider/sse"
)

func init() {
	provider.RegisterLLM("anthropic", func(cfg provider.Config, deps provider.Deps) (provider.LLM, error) {
		return New(cfg, deps)
	})
}

const (
	apiVersion    = "2023-06-01"
	fallbackBeta  = "server-side-fallback-2026-07-01"
	defaultModel  = "claude-opus-5-5"
	defaultMax    = 2048
	thinkCacheCap = 256
)

// Options are the configuration fields.
type Options struct {
	BaseURL        string   `json:"base_url"`
	APIKey         string   `json:"api_key"`
	Model          string   `json:"model"`
	MaxTokens      int      `json:"max_tokens"`
	Effort         string   `json:"effort"`
	Fallbacks      string   `json:"fallbacks"`
	Temperature    *float64 `json:"temperature"`
	TimeoutSeconds int      `json:"timeout_seconds"`
}

// Client implements provider.LLM and provider.VisionModel.
type Client struct {
	opts    Options
	http    *http.Client
	log     *slog.Logger
	timeout time.Duration

	mu         sync.Mutex
	thinking   map[string][]json.RawMessage // first tool_use id -> thinking blocks
	thinkOrder []string
}

// New builds a client from configuration.
func New(cfg provider.Config, deps provider.Deps) (*Client, error) {
	var o Options
	if err := cfg.Decode(&o); err != nil {
		return nil, fmt.Errorf("anthropic llm: %w", err)
	}
	if o.APIKey == "" {
		return nil, errors.New("anthropic llm: api_key is required")
	}
	if o.BaseURL == "" {
		o.BaseURL = "https://api.anthropic.com"
	}
	if o.Model == "" {
		o.Model = defaultModel
	}
	if o.MaxTokens <= 0 {
		o.MaxTokens = defaultMax
	}
	switch o.Effort {
	case "":
		o.Effort = "low"
	case "none", "low", "medium", "high", "xhigh", "max":
	default:
		return nil, fmt.Errorf("anthropic llm: effort must be one of none, low, medium, high, xhigh, max")
	}
	switch o.Fallbacks {
	case "":
		o.Fallbacks = "default"
	case "default", "none":
	default:
		return nil, fmt.Errorf("anthropic llm: fallbacks must be default or none")
	}
	if o.TimeoutSeconds <= 0 {
		o.TimeoutSeconds = 60
	}
	hc := deps.HTTPClient
	if hc == nil {
		hc = provider.DefaultHTTPClient()
	}
	lg := deps.Logger
	if lg == nil {
		lg = slog.Default()
	}
	return &Client{
		opts: o, http: hc, log: lg,
		timeout:  time.Duration(o.TimeoutSeconds) * time.Second,
		thinking: map[string][]json.RawMessage{},
	}, nil
}

// ---- request building

type wireMessage struct {
	Role    string            `json:"role"`
	Content []json.RawMessage `json:"content"`
}

type wireTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"input_schema"`
}

func block(v any) json.RawMessage {
	b, _ := json.Marshal(v)
	return b
}

func textBlock(s string) json.RawMessage {
	return block(map[string]any{"type": "text", "text": s})
}

// convert maps provider messages to the Messages API shape: system text is
// lifted out, tool results become tool_result blocks in a user message, and
// consecutive messages with the same role are merged.
func (c *Client) convert(msgs []provider.Message) (string, []wireMessage) {
	var system []string
	var out []wireMessage
	add := func(role string, blocks ...json.RawMessage) {
		if len(blocks) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1].Role == role {
			out[n-1].Content = append(out[n-1].Content, blocks...)
			return
		}
		out = append(out, wireMessage{Role: role, Content: blocks})
	}
	for _, m := range msgs {
		switch m.Role {
		case provider.RoleSystem:
			if s := strings.TrimSpace(m.Content); s != "" {
				system = append(system, s)
			}
		case provider.RoleUser:
			if m.Content != "" {
				add("user", textBlock(m.Content))
			}
		case provider.RoleAssistant:
			var blocks []json.RawMessage
			if len(m.ToolCalls) > 0 {
				blocks = append(blocks, c.lookupThinking(m.ToolCalls[0].ID)...)
			}
			if strings.TrimSpace(m.Content) != "" {
				blocks = append(blocks, textBlock(m.Content))
			}
			for _, tc := range m.ToolCalls {
				input := tc.Arguments
				if len(bytes.TrimSpace(input)) == 0 || !json.Valid(input) {
					input = json.RawMessage(`{}`)
				}
				blocks = append(blocks, block(map[string]any{
					"type": "tool_use", "id": tc.ID, "name": tc.Name, "input": input,
				}))
			}
			add("assistant", blocks...)
		case provider.RoleTool:
			res := map[string]any{
				"type":        "tool_result",
				"tool_use_id": m.ToolCallID,
				"content":     m.Content,
			}
			if m.IsError {
				res["is_error"] = true
			}
			add("user", block(res))
		}
	}
	return strings.Join(system, "\n\n"), out
}

func toWireTools(defs []provider.ToolDef) []wireTool {
	out := make([]wireTool, 0, len(defs))
	for _, d := range defs {
		schema := d.Parameters
		if len(schema) == 0 {
			schema = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, wireTool{Name: d.Name, Description: d.Description, InputSchema: schema})
	}
	return out
}

func (c *Client) body(system string, msgs []wireMessage, tools []provider.ToolDef, maxTokens int, temp *float64, stream bool) map[string]any {
	if maxTokens <= 0 {
		maxTokens = c.opts.MaxTokens
	}
	b := map[string]any{
		"model":      c.opts.Model,
		"max_tokens": maxTokens,
		"messages":   msgs,
	}
	if system != "" {
		b["system"] = system
	}
	if stream {
		b["stream"] = true
	}
	if len(tools) > 0 {
		b["tools"] = toWireTools(tools)
	}
	if c.opts.Effort != "none" {
		b["output_config"] = map[string]any{"effort": c.opts.Effort}
	}
	if c.opts.Fallbacks == "default" {
		b["fallbacks"] = "default"
	}
	if temp == nil {
		temp = c.opts.Temperature
	}
	if temp != nil {
		b["temperature"] = *temp
	}
	return b
}

func (c *Client) post(ctx context.Context, body any, stream bool) (*http.Response, error) {
	buf, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, provider.JoinURL(c.opts.BaseURL, "v1/messages"), bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-api-key", c.opts.APIKey)
	req.Header.Set("anthropic-version", apiVersion)
	if c.opts.Fallbacks == "default" {
		req.Header.Set("anthropic-beta", fallbackBeta)
	}
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("anthropic llm: %w", err)
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, fmt.Errorf("anthropic llm: %w", provider.HTTPError(resp))
	}
	return resp, nil
}

// ---- thinking-block cache

func (c *Client) storeThinking(toolUseID string, blocks []json.RawMessage) {
	if toolUseID == "" || len(blocks) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, ok := c.thinking[toolUseID]; !ok {
		c.thinkOrder = append(c.thinkOrder, toolUseID)
	}
	c.thinking[toolUseID] = blocks
	for len(c.thinkOrder) > thinkCacheCap {
		delete(c.thinking, c.thinkOrder[0])
		c.thinkOrder = c.thinkOrder[1:]
	}
}

func (c *Client) lookupThinking(toolUseID string) []json.RawMessage {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.thinking[toolUseID]
}

// ---- streaming

type streamEvent struct {
	Type         string          `json:"type"`
	Index        int             `json:"index"`
	ContentBlock json.RawMessage `json:"content_block"`
	Delta        struct {
		Type        string `json:"type"`
		Text        string `json:"text"`
		PartialJSON string `json:"partial_json"`
		Thinking    string `json:"thinking"`
		Signature   string `json:"signature"`
		StopReason  string `json:"stop_reason"`
	} `json:"delta"`
	Error *struct {
		Type    string `json:"type"`
		Message string `json:"message"`
	} `json:"error"`
}

type blockState struct {
	kind      string // text, tool_use, thinking, redacted_thinking, other
	id, name  string
	input     strings.Builder
	thinking  strings.Builder
	signature string
	raw       map[string]any // the content_block as started, for replay
}

// Stream implements provider.LLM.
func (c *Client) Stream(ctx context.Context, req provider.ChatRequest) (<-chan provider.ChatEvent, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	system, msgs := c.convert(req.Messages)
	resp, err := c.post(ctx, c.body(system, msgs, req.Tools, req.MaxTokens, req.Temperature, true), true)
	if err != nil {
		cancel()
		return nil, err
	}
	ch := make(chan provider.ChatEvent, 16)
	go func() {
		defer close(ch)
		defer cancel()
		defer resp.Body.Close()
		fail := func(err error) {
			select {
			case ch <- provider.ChatEvent{Err: err}:
			case <-time.After(time.Second):
			}
		}
		var (
			blocks     = map[int]*blockState{}
			order      []int
			stopReason string
			stopped    bool
		)
		r := sse.NewReader(resp.Body)
		for !stopped {
			ev, err := r.Next()
			if err == io.EOF {
				if ctx.Err() != nil {
					fail(ctx.Err())
				} else {
					fail(errors.New("anthropic llm: stream ended before message_stop"))
				}
				return
			}
			if err != nil {
				if ctx.Err() != nil {
					fail(ctx.Err())
				} else {
					fail(fmt.Errorf("anthropic llm: reading stream: %w", err))
				}
				return
			}
			if strings.TrimSpace(ev.Data) == "" {
				continue
			}
			var se streamEvent
			if err := json.Unmarshal([]byte(ev.Data), &se); err != nil {
				fail(fmt.Errorf("anthropic llm: bad stream event: %w", err))
				return
			}
			switch se.Type {
			case "content_block_start":
				var raw map[string]any
				if err := json.Unmarshal(se.ContentBlock, &raw); err != nil {
					fail(fmt.Errorf("anthropic llm: bad content block: %w", err))
					return
				}
				bs := &blockState{raw: raw}
				bs.kind, _ = raw["type"].(string)
				bs.id, _ = raw["id"].(string)
				bs.name, _ = raw["name"].(string)
				if t, ok := raw["text"].(string); ok && t != "" && bs.kind == "text" {
					select {
					case ch <- provider.ChatEvent{Text: t}:
					case <-ctx.Done():
						fail(ctx.Err())
						return
					}
				}
				if _, seen := blocks[se.Index]; !seen {
					order = append(order, se.Index)
				}
				blocks[se.Index] = bs
			case "content_block_delta":
				bs := blocks[se.Index]
				if bs == nil {
					continue
				}
				switch se.Delta.Type {
				case "text_delta":
					if se.Delta.Text != "" {
						select {
						case ch <- provider.ChatEvent{Text: se.Delta.Text}:
						case <-ctx.Done():
							fail(ctx.Err())
							return
						}
					}
				case "input_json_delta":
					bs.input.WriteString(se.Delta.PartialJSON)
				case "thinking_delta":
					bs.thinking.WriteString(se.Delta.Thinking)
				case "signature_delta":
					bs.signature += se.Delta.Signature
				}
			case "message_delta":
				if se.Delta.StopReason != "" {
					stopReason = se.Delta.StopReason
				}
			case "message_stop":
				stopped = true
			case "error":
				msg := "unknown error"
				if se.Error != nil {
					msg = se.Error.Type + ": " + se.Error.Message
				}
				fail(fmt.Errorf("anthropic llm: stream error: %s", msg))
				return
			}
		}
		if stopReason == "refusal" {
			fail(errors.New("anthropic llm: the model declined to respond"))
			return
		}
		if stopReason == "max_tokens" {
			c.log.Warn("anthropic llm: reply truncated at max_tokens", "max_tokens", c.opts.MaxTokens)
		}
		var (
			calls    []provider.ToolCall
			thinking []json.RawMessage
		)
		for _, idx := range order {
			bs := blocks[idx]
			switch bs.kind {
			case "tool_use":
				in := strings.TrimSpace(bs.input.String())
				if in == "" {
					in = "{}"
				}
				if !json.Valid([]byte(in)) {
					if stopReason == "max_tokens" {
						continue // cut off mid-call; drop it
					}
					fail(fmt.Errorf("anthropic llm: tool call %q has invalid JSON input", bs.name))
					return
				}
				calls = append(calls, provider.ToolCall{ID: bs.id, Name: bs.name, Arguments: json.RawMessage(in)})
			case "thinking":
				raw := bs.raw
				start, _ := raw["thinking"].(string)
				raw["thinking"] = start + bs.thinking.String()
				if bs.signature != "" {
					raw["signature"] = bs.signature
				}
				thinking = append(thinking, block(raw))
			case "redacted_thinking":
				thinking = append(thinking, block(bs.raw))
			}
		}
		if len(calls) > 0 {
			c.storeThinking(calls[0].ID, thinking)
		}
		select {
		case ch <- provider.ChatEvent{Done: true, ToolCalls: calls}:
		case <-ctx.Done():
			fail(ctx.Err())
		}
	}()
	return ch, nil
}

// ---- vision

// Describe implements provider.VisionModel.
func (c *Client) Describe(ctx context.Context, question string, image []byte, mimeType string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if mimeType == "" {
		mimeType = "image/jpeg"
	}
	msgs := []wireMessage{{Role: "user", Content: []json.RawMessage{
		block(map[string]any{"type": "image", "source": map[string]any{
			"type": "base64", "media_type": mimeType, "data": base64.StdEncoding.EncodeToString(image),
		}}),
		textBlock(question),
	}}}
	resp, err := c.post(ctx, c.body("", msgs, nil, 0, nil, false), false)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		StopReason string `json:"stop_reason"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return "", fmt.Errorf("anthropic llm: decoding vision response: %w", err)
	}
	if out.StopReason == "refusal" {
		return "", errors.New("anthropic llm: the model declined to describe the image")
	}
	var sb strings.Builder
	for _, b := range out.Content {
		if b.Type == "text" {
			sb.WriteString(b.Text)
		}
	}
	return strings.TrimSpace(sb.String()), nil
}
