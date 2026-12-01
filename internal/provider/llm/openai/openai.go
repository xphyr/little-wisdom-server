// Package openai is an LLM provider for the OpenAI Chat Completions API and
// the many servers that implement it: OpenAI, Ollama, vLLM, LM Studio,
// llama.cpp server, OpenRouter, Groq and others.
//
// Configuration (type "openai"):
//
//	{
//	  "type": "openai",
//	  "base_url": "http://ollama:11434/v1",  // default https://api.openai.com/v1
//	  "api_key": "${OPENAI_API_KEY}",        // optional; local servers need none
//	  "model": "llama3.1:8b",                // required
//	  "max_tokens": 400,                     // optional
//	  "max_tokens_param": "max_tokens",      // or "max_completion_tokens" (newer OpenAI models)
//	  "temperature": 0.7,                    // optional
//	  "timeout_seconds": 60,                 // whole-request timeout, default 60
//	  "extra_headers": {"X-Title": "home"}   // optional, sent on every request
//	}
//
// The provider also implements provider.VisionModel when the model accepts
// image input (images are sent as data: URLs).
package openai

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
	"sort"
	"strings"
	"time"

	"little-wisdom-server/internal/provider"
	"little-wisdom-server/internal/provider/sse"
)

func init() {
	provider.RegisterLLM("openai", func(cfg provider.Config, deps provider.Deps) (provider.LLM, error) {
		return New(cfg, deps)
	})
}

// Options are the configuration fields.
type Options struct {
	BaseURL        string            `json:"base_url"`
	APIKey         string            `json:"api_key"`
	Model          string            `json:"model"`
	MaxTokens      int               `json:"max_tokens"`
	MaxTokensParam string            `json:"max_tokens_param"`
	Temperature    *float64          `json:"temperature"`
	TimeoutSeconds int               `json:"timeout_seconds"`
	ExtraHeaders   map[string]string `json:"extra_headers"`
}

// Client implements provider.LLM and provider.VisionModel.
type Client struct {
	opts    Options
	http    *http.Client
	log     *slog.Logger
	timeout time.Duration
}

// New builds a client from configuration.
func New(cfg provider.Config, deps provider.Deps) (*Client, error) {
	var o Options
	if err := cfg.Decode(&o); err != nil {
		return nil, fmt.Errorf("openai llm: %w", err)
	}
	if o.Model == "" {
		return nil, errors.New("openai llm: model is required")
	}
	if o.BaseURL == "" {
		o.BaseURL = "https://api.openai.com/v1"
	}
	switch o.MaxTokensParam {
	case "":
		o.MaxTokensParam = "max_tokens"
	case "max_tokens", "max_completion_tokens":
	default:
		return nil, fmt.Errorf("openai llm: max_tokens_param must be max_tokens or max_completion_tokens")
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
	return &Client{opts: o, http: hc, log: lg, timeout: time.Duration(o.TimeoutSeconds) * time.Second}, nil
}

// ---- wire types

type wireMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content"` // string, []contentPart, or nil
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
}

type contentPart struct {
	Type     string    `json:"type"`
	Text     string    `json:"text,omitempty"`
	ImageURL *imageURL `json:"image_url,omitempty"`
}

type imageURL struct {
	URL string `json:"url"`
}

type wireToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function wireFunction `json:"function"`
}

type wireFunction struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type wireTool struct {
	Type     string      `json:"type"`
	Function wireToolDef `json:"function"`
}

type wireToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	Parameters  json.RawMessage `json:"parameters"`
}

func toWireMessages(msgs []provider.Message) []wireMessage {
	out := make([]wireMessage, 0, len(msgs))
	for _, m := range msgs {
		wm := wireMessage{Role: m.Role}
		switch m.Role {
		case provider.RoleAssistant:
			if m.Content != "" || len(m.ToolCalls) == 0 {
				wm.Content = m.Content
			}
			for _, tc := range m.ToolCalls {
				args := string(tc.Arguments)
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				wm.ToolCalls = append(wm.ToolCalls, wireToolCall{
					ID: tc.ID, Type: "function",
					Function: wireFunction{Name: tc.Name, Arguments: args},
				})
			}
		case provider.RoleTool:
			wm.ToolCallID = m.ToolCallID
			c := m.Content
			if m.IsError && !strings.HasPrefix(c, "Error") {
				c = "Error: " + c
			}
			wm.Content = c
		default:
			wm.Content = m.Content
		}
		out = append(out, wm)
	}
	return out
}

func toWireTools(defs []provider.ToolDef) []wireTool {
	if len(defs) == 0 {
		return nil
	}
	out := make([]wireTool, 0, len(defs))
	for _, d := range defs {
		params := d.Parameters
		if len(params) == 0 {
			params = json.RawMessage(`{"type":"object","properties":{}}`)
		}
		out = append(out, wireTool{Type: "function", Function: wireToolDef{
			Name: d.Name, Description: d.Description, Parameters: params,
		}})
	}
	return out
}

func (c *Client) body(msgs []wireMessage, tools []wireTool, maxTokens int, temp *float64, stream bool) map[string]any {
	b := map[string]any{
		"model":    c.opts.Model,
		"messages": msgs,
	}
	if stream {
		b["stream"] = true
	}
	if len(tools) > 0 {
		b["tools"] = tools
	}
	if maxTokens == 0 {
		maxTokens = c.opts.MaxTokens
	}
	if maxTokens > 0 {
		b[c.opts.MaxTokensParam] = maxTokens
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, provider.JoinURL(c.opts.BaseURL, "chat/completions"), bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if stream {
		req.Header.Set("Accept", "text/event-stream")
	}
	for k, v := range c.opts.ExtraHeaders {
		req.Header.Set(k, v)
	}
	if c.opts.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+c.opts.APIKey)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, fmt.Errorf("openai llm: %w", scrubErr(err))
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, fmt.Errorf("openai llm: %w", provider.HTTPError(resp))
	}
	return resp, nil
}

// scrubErr drops the URL from transport errors (url.Error) - harmless here,
// but base URLs can embed credentials.
func scrubErr(err error) error {
	var ue interface{ Unwrap() error }
	if errors.As(err, &ue) {
		if inner := ue.Unwrap(); inner != nil && strings.Contains(err.Error(), "://") {
			return inner
		}
	}
	return err
}

// ---- streaming

type streamChunk struct {
	Choices []struct {
		Delta struct {
			Content   *string `json:"content"`
			ToolCalls []struct {
				Index    *int   `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

type partialCall struct {
	id, name string
	args     strings.Builder
}

// Stream implements provider.LLM.
func (c *Client) Stream(ctx context.Context, req provider.ChatRequest) (<-chan provider.ChatEvent, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	body := c.body(toWireMessages(req.Messages), toWireTools(req.Tools), req.MaxTokens, req.Temperature, true)
	resp, err := c.post(ctx, body, true)
	if err != nil {
		cancel()
		return nil, err
	}
	ch := make(chan provider.ChatEvent, 16)
	go func() {
		defer close(ch)
		defer cancel()
		defer resp.Body.Close()
		send := func(ev provider.ChatEvent) bool {
			select {
			case ch <- ev:
				return true
			case <-ctx.Done():
				return false
			}
		}
		fail := func(err error) {
			// Always deliver the terminal event, even if ctx is done, so
			// consumers never see a closed channel without Done/Err. The
			// buffer may be full; try without blocking forever.
			select {
			case ch <- provider.ChatEvent{Err: err}:
			case <-time.After(time.Second):
			}
		}
		calls := map[int]*partialCall{}
		r := sse.NewReader(resp.Body)
		for {
			ev, err := r.Next()
			if err == io.EOF {
				break // some servers end without [DONE]
			}
			if err != nil {
				if ctx.Err() != nil {
					fail(ctx.Err())
				} else {
					fail(fmt.Errorf("openai llm: reading stream: %w", err))
				}
				return
			}
			data := strings.TrimSpace(ev.Data)
			if data == "" {
				continue
			}
			if data == "[DONE]" {
				break
			}
			var chunk streamChunk
			if err := json.Unmarshal([]byte(data), &chunk); err != nil {
				fail(fmt.Errorf("openai llm: bad stream chunk: %w", err))
				return
			}
			if chunk.Error != nil {
				fail(fmt.Errorf("openai llm: stream error: %s", chunk.Error.Message))
				return
			}
			for _, choice := range chunk.Choices {
				if choice.Delta.Content != nil && *choice.Delta.Content != "" {
					if !send(provider.ChatEvent{Text: *choice.Delta.Content}) {
						fail(ctx.Err())
						return
					}
				}
				for i, tc := range choice.Delta.ToolCalls {
					idx := i
					if tc.Index != nil {
						idx = *tc.Index
					}
					p := calls[idx]
					if p == nil {
						p = &partialCall{}
						calls[idx] = p
					}
					if tc.ID != "" {
						p.id = tc.ID
					}
					if tc.Function.Name != "" {
						p.name += tc.Function.Name
					}
					p.args.WriteString(tc.Function.Arguments)
				}
			}
		}
		toolCalls, err := finishCalls(calls)
		if err != nil {
			fail(err)
			return
		}
		select {
		case ch <- provider.ChatEvent{Done: true, ToolCalls: toolCalls}:
		case <-ctx.Done():
			fail(ctx.Err())
		}
	}()
	return ch, nil
}

func finishCalls(calls map[int]*partialCall) ([]provider.ToolCall, error) {
	if len(calls) == 0 {
		return nil, nil
	}
	idxs := make([]int, 0, len(calls))
	for i := range calls {
		idxs = append(idxs, i)
	}
	sort.Ints(idxs)
	out := make([]provider.ToolCall, 0, len(calls))
	for n, i := range idxs {
		p := calls[i]
		if p.name == "" {
			return nil, fmt.Errorf("openai llm: tool call %d has no name", i)
		}
		args := strings.TrimSpace(p.args.String())
		if args == "" {
			args = "{}"
		}
		if !json.Valid([]byte(args)) {
			return nil, fmt.Errorf("openai llm: tool call %q has invalid JSON arguments", p.name)
		}
		id := p.id
		if id == "" { // some local servers omit ids
			id = fmt.Sprintf("call_%d", n)
		}
		out = append(out, provider.ToolCall{ID: id, Name: p.name, Arguments: json.RawMessage(args)})
	}
	return out, nil
}

// ---- vision

// Describe implements provider.VisionModel.
func (c *Client) Describe(ctx context.Context, question string, image []byte, mimeType string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()
	if mimeType == "" {
		mimeType = "image/jpeg"
	}
	url := "data:" + mimeType + ";base64," + base64.StdEncoding.EncodeToString(image)
	msgs := []wireMessage{{
		Role: provider.RoleUser,
		Content: []contentPart{
			{Type: "text", Text: question},
			{Type: "image_url", ImageURL: &imageURL{URL: url}},
		},
	}}
	resp, err := c.post(ctx, c.body(msgs, nil, 0, nil, false), false)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4<<20)).Decode(&out); err != nil {
		return "", fmt.Errorf("openai llm: decoding vision response: %w", err)
	}
	if len(out.Choices) == 0 {
		return "", errors.New("openai llm: vision response has no choices")
	}
	return strings.TrimSpace(out.Choices[0].Message.Content), nil
}
