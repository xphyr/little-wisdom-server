package provider

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"sync"
	"time"
)

// Config is the configuration block of one provider. Type selects the
// implementation; Options is the whole JSON object (including "type"), which
// the implementation decodes into its own options struct.
type Config struct {
	Type    string
	Options json.RawMessage
}

// UnmarshalJSON keeps the raw object and extracts "type".
func (c *Config) UnmarshalJSON(b []byte) error {
	var head struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(b, &head); err != nil {
		return err
	}
	c.Type = head.Type
	c.Options = append(json.RawMessage(nil), b...)
	return nil
}

// MarshalJSON returns the raw object.
func (c Config) MarshalJSON() ([]byte, error) {
	if len(c.Options) == 0 {
		return []byte("null"), nil
	}
	return c.Options, nil
}

// Decode unmarshals the options into v, rejecting unknown fields so typos in
// the configuration are reported instead of silently ignored.
func (c Config) Decode(v any) error {
	if len(c.Options) == 0 {
		return nil
	}
	return DecodeStrict(c.Options, v)
}

// DecodeStrict unmarshals JSON into v and fails on unknown fields. The "type"
// field is always permitted.
func DecodeStrict(b []byte, v any) error {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(b, &m); err != nil {
		return err
	}
	delete(m, "type")
	clean, err := json.Marshal(m)
	if err != nil {
		return err
	}
	dec := json.NewDecoder(bytesReader(clean))
	dec.DisallowUnknownFields()
	return dec.Decode(v)
}

// Deps are shared resources handed to provider constructors.
type Deps struct {
	// HTTPClient is used for all provider HTTP calls. It has sensible
	// timeouts; providers should still pass a context on each request.
	HTTPClient *http.Client
	// Logger is for provider diagnostics. Never log API keys or audio.
	Logger *slog.Logger
}

// DefaultHTTPClient returns a client suitable for provider calls.
func DefaultHTTPClient() *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.MaxIdleConnsPerHost = 8
	tr.ResponseHeaderTimeout = 60 * time.Second
	return &http.Client{Transport: tr}
}

type (
	ASRFactory func(cfg Config, deps Deps) (ASR, error)
	LLMFactory func(cfg Config, deps Deps) (LLM, error)
	TTSFactory func(cfg Config, deps Deps) (TTS, error)
	VADMaker   func(cfg Config, deps Deps) (VADFactory, error)
)

var (
	mu   sync.RWMutex
	asrs = map[string]ASRFactory{}
	llms = map[string]LLMFactory{}
	ttss = map[string]TTSFactory{}
	vads = map[string]VADMaker{}
)

// RegisterASR registers an ASR implementation under name. It panics on a
// duplicate name, since that is a programming error.
func RegisterASR(name string, f ASRFactory) { register(asrs, "asr", name, f) }

// RegisterLLM registers an LLM implementation under name.
func RegisterLLM(name string, f LLMFactory) { register(llms, "llm", name, f) }

// RegisterTTS registers a TTS implementation under name.
func RegisterTTS(name string, f TTSFactory) { register(ttss, "tts", name, f) }

// RegisterVAD registers a VAD implementation under name.
func RegisterVAD(name string, f VADMaker) { register(vads, "vad", name, f) }

func register[F any](m map[string]F, kind, name string, f F) {
	mu.Lock()
	defer mu.Unlock()
	if _, dup := m[name]; dup {
		panic(fmt.Sprintf("provider: duplicate %s provider %q", kind, name))
	}
	m[name] = f
}

func lookup[F any](m map[string]F, kind string, cfg Config) (F, error) {
	mu.RLock()
	defer mu.RUnlock()
	f, ok := m[cfg.Type]
	if !ok {
		var zero F
		return zero, fmt.Errorf("unknown %s provider type %q (available: %v)", kind, cfg.Type, names(m))
	}
	return f, nil
}

func names[F any](m map[string]F) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// NewASR builds the configured ASR provider.
func NewASR(cfg Config, deps Deps) (ASR, error) {
	f, err := lookup(asrs, "asr", cfg)
	if err != nil {
		return nil, err
	}
	return f(cfg, deps)
}

// NewLLM builds the configured LLM provider.
func NewLLM(cfg Config, deps Deps) (LLM, error) {
	f, err := lookup(llms, "llm", cfg)
	if err != nil {
		return nil, err
	}
	return f(cfg, deps)
}

// NewTTS builds the configured TTS provider.
func NewTTS(cfg Config, deps Deps) (TTS, error) {
	f, err := lookup(ttss, "tts", cfg)
	if err != nil {
		return nil, err
	}
	return f(cfg, deps)
}

// NewVAD builds the configured VAD factory.
func NewVAD(cfg Config, deps Deps) (VADFactory, error) {
	f, err := lookup(vads, "vad", cfg)
	if err != nil {
		return nil, err
	}
	return f(cfg, deps)
}
