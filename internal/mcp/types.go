// Package mcp implements the client side of the Model Context Protocol
// (JSON-RPC 2.0), used in two places:
//
//   - DeviceClient talks to the tools a device exposes over its WebSocket
//     session (the device is the MCP server).
//   - Client talks to external MCP servers (stdio or Streamable HTTP) that the
//     operator configures to extend the assistant.
package mcp

import (
	"encoding/json"
	"fmt"
	"strings"
)

// ProtocolVersion is the MCP revision this client speaks.
const ProtocolVersion = "2024-11-05"

// JSON-RPC error codes.
const (
	CodeParseError     = -32700
	CodeInvalidRequest = -32600
	CodeMethodNotFound = -32601
	CodeInvalidParams  = -32602
	CodeInternalError  = -32603
)

// Message is any JSON-RPC 2.0 message. Exactly which fields are set tells
// requests (Method+ID), notifications (Method only) and responses (ID plus
// Result or Error) apart.
type Message struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method,omitempty"`
	Params  json.RawMessage `json:"params,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *RPCError       `json:"error,omitempty"`
}

// IsResponse reports whether m is a response to one of our requests.
func (m *Message) IsResponse() bool {
	return m.Method == "" && len(m.ID) > 0 && (m.Result != nil || m.Error != nil)
}

// IsRequest reports whether m is a request from the peer that needs a reply.
func (m *Message) IsRequest() bool { return m.Method != "" && len(m.ID) > 0 && string(m.ID) != "null" }

// RPCError is a JSON-RPC error object. The device firmware sends only
// "message" (no code), so Code may be zero.
type RPCError struct {
	Code    int             `json:"code,omitempty"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *RPCError) Error() string {
	if e.Code != 0 {
		return fmt.Sprintf("rpc error %d: %s", e.Code, e.Message)
	}
	return "rpc error: " + e.Message
}

// Tool is one entry of a tools/list result.
type Tool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

// ListToolsResult is the result of tools/list.
type ListToolsResult struct {
	Tools      []Tool `json:"tools"`
	NextCursor string `json:"nextCursor,omitempty"`
}

// Content is one item of a tools/call result.
type Content struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	MimeType string `json:"mimeType,omitempty"`
	Data     string `json:"data,omitempty"`
}

// CallToolResult is the result of tools/call.
type CallToolResult struct {
	Content []Content `json:"content"`
	IsError bool      `json:"isError,omitempty"`
}

// Text joins the text content items. Non-text items are summarised so the
// model knows something was returned.
func (r *CallToolResult) Text() string {
	var b strings.Builder
	for i, c := range r.Content {
		if i > 0 {
			b.WriteByte('\n')
		}
		if c.Type == "text" || c.Type == "" {
			b.WriteString(c.Text)
		} else {
			fmt.Fprintf(&b, "[%s content omitted]", c.Type)
		}
	}
	return b.String()
}

// ClientInfo identifies this server to MCP peers.
type ClientInfo struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

// MaxTools caps how many tools are accepted from one MCP peer, and MaxPages
// how many tools/list pages are fetched. A misbehaving peer cannot grow
// memory or the model's prompt without bound.
const (
	MaxTools = 128
	MaxPages = 16
)

// NormalizeSchema returns a usable JSON Schema object for a tool's input:
// the given schema if it is a JSON object, otherwise an empty object schema.
func NormalizeSchema(s json.RawMessage) json.RawMessage {
	var m map[string]any
	if len(s) == 0 || json.Unmarshal(s, &m) != nil || m == nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	if _, ok := m["type"]; !ok {
		m["type"] = "object"
	}
	if m["type"] == "object" {
		if _, ok := m["properties"]; !ok {
			m["properties"] = map[string]any{}
		}
	}
	out, err := json.Marshal(m)
	if err != nil {
		return json.RawMessage(`{"type":"object","properties":{}}`)
	}
	return out
}
