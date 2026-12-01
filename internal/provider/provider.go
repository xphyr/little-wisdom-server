// Package provider defines the pluggable speech and language interfaces
// (ASR, LLM, TTS, VAD) and a registry that maps a configured "type" name to
// a constructor.
//
// To add a provider, implement the interface in its own package and register
// a factory from that package's init function, then blank-import the package
// from cmd/little-wisdom/providers.go.
package provider

import (
	"context"
	"encoding/json"
)

// ---------------------------------------------------------------- ASR

// ASR turns speech into text. One ASR value is shared by all sessions; each
// utterance gets its own stream.
type ASR interface {
	// SampleRate is the PCM rate the provider wants on Write. The session
	// resamples uplink audio to this rate.
	SampleRate() int
	// NewStream starts recognition of one utterance.
	NewStream(ctx context.Context, opts ASROptions) (ASRStream, error)
}

// ASROptions are per-utterance options.
type ASROptions struct {
	Language string // BCP-47, e.g. "en-US"
}

// ASRStream receives the audio of a single utterance.
type ASRStream interface {
	// Write appends mono 16-bit PCM at the provider's SampleRate. It must not
	// block for long: streaming providers should buffer internally.
	Write(pcm []int16) error
	// Finish marks the end of the audio and returns the final transcript.
	Finish(ctx context.Context) (string, error)
	// Close abandons the stream and frees resources. Safe after Finish.
	Close() error
}

// ASREndpointer is optionally implemented by an ASRStream whose provider
// detects the end of an utterance itself (streaming end-pointing). The
// returned channel is closed when the provider decides the user has stopped
// speaking. Server-side VAD still applies; whichever fires first wins.
type ASREndpointer interface {
	Endpoint() <-chan struct{}
}

// ---------------------------------------------------------------- LLM

// Role values for Message.Role.
const (
	RoleSystem    = "system"
	RoleUser      = "user"
	RoleAssistant = "assistant"
	RoleTool      = "tool"
)

// Message is one entry of a conversation.
type Message struct {
	Role       string     `json:"role"`
	Content    string     `json:"content,omitempty"`
	ToolCalls  []ToolCall `json:"tool_calls,omitempty"`   // assistant messages
	ToolCallID string     `json:"tool_call_id,omitempty"` // tool messages
	IsError    bool       `json:"is_error,omitempty"`     // tool messages
}

// ToolCall is a function call requested by the model.
type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"` // a JSON object
}

// ToolDef describes a tool offered to the model.
type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"` // JSON Schema, type object
}

// ChatRequest is one model call. A system prompt, if any, is Messages[0]
// with Role == RoleSystem.
type ChatRequest struct {
	Messages    []Message
	Tools       []ToolDef
	MaxTokens   int      // 0 = provider default
	Temperature *float64 // nil = provider default
}

// ChatEvent is streamed from LLM.Stream. Text events carry deltas. The last
// event has Done set and carries any tool calls the model made, or has Err
// set. The channel is closed after the last event.
type ChatEvent struct {
	Text      string
	ToolCalls []ToolCall
	Done      bool
	Err       error
}

// LLM is a streaming chat model with function calling.
type LLM interface {
	Stream(ctx context.Context, req ChatRequest) (<-chan ChatEvent, error)
}

// VisionModel is optionally implemented by an LLM that can answer a question
// about an image. It backs the device vision endpoint.
type VisionModel interface {
	Describe(ctx context.Context, question string, image []byte, mimeType string) (string, error)
}

// ---------------------------------------------------------------- TTS

// TTS turns text into speech.
type TTS interface {
	Synthesize(ctx context.Context, text string, opts TTSOptions) (Audio, error)
}

// TTSOptions are per-request options. Empty fields mean the provider's
// configured default.
type TTSOptions struct {
	Voice    string
	Language string
}

// Audio is mono 16-bit PCM.
type Audio struct {
	PCM        []int16
	SampleRate int
}

// ---------------------------------------------------------------- VAD

// VADEvent is reported by VAD.Process.
type VADEvent int

const (
	VADNone        VADEvent = iota
	VADSpeechStart          // speech began in this chunk
	VADSpeechEnd            // enough trailing silence: the utterance ended
)

// VAD is a per-stream voice activity detector. Not safe for concurrent use.
type VAD interface {
	// Process consumes mono PCM at the rate given to the factory.
	Process(pcm []int16) VADEvent
	// Speaking reports whether the detector is inside an utterance.
	Speaking() bool
	Reset()
}

// VADFactory creates detectors; one per session.
type VADFactory interface {
	NewVAD(sampleRate int) VAD
}
