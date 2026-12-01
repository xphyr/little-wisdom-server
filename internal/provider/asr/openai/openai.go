// Package openai implements batch speech recognition against any
// OpenAI-compatible /audio/transcriptions endpoint (OpenAI, speaches /
// faster-whisper-server, Groq, LocalAI).
//
// Audio is buffered for the whole utterance and posted as a WAV file when the
// utterance ends, so this provider relies on server-side VAD for
// end-pointing.
//
// Options (type "openai"):
//
//	{
//	  "type": "openai",
//	  "base_url": "https://api.openai.com/v1",   // default
//	  "api_key": "${OPENAI_API_KEY}",            // optional for local servers
//	  "model": "whisper-1",                      // default
//	  "language": "en",                          // optional; overrides the session language
//	  "prompt": "Coglet",                        // optional vocabulary hint
//	  "timeout_seconds": 30,                     // default 30
//	  "max_seconds": 60                          // cap on buffered audio, default 60
//	}
package openai

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"strings"
	"sync"
	"time"

	"little-wisdom-server/internal/audio"
	"little-wisdom-server/internal/provider"
)

const sampleRate = 16000

// Options configures the provider.
type Options struct {
	BaseURL        string `json:"base_url"`
	APIKey         string `json:"api_key"`
	Model          string `json:"model"`
	Language       string `json:"language"`
	Prompt         string `json:"prompt"`
	TimeoutSeconds int    `json:"timeout_seconds"`
	MaxSeconds     int    `json:"max_seconds"`
}

func init() {
	provider.RegisterASR("openai", func(cfg provider.Config, deps provider.Deps) (provider.ASR, error) {
		var o Options
		if err := cfg.Decode(&o); err != nil {
			return nil, fmt.Errorf("asr openai: %w", err)
		}
		return New(o, deps)
	})
}

// ASR is the provider.
type ASR struct {
	opts   Options
	client *http.Client
}

// New builds the provider with defaults applied.
func New(o Options, deps provider.Deps) (*ASR, error) {
	if o.BaseURL == "" {
		o.BaseURL = "https://api.openai.com/v1"
	}
	if o.Model == "" {
		o.Model = "whisper-1"
	}
	if o.TimeoutSeconds <= 0 {
		o.TimeoutSeconds = 30
	}
	if o.MaxSeconds <= 0 {
		o.MaxSeconds = 60
	}
	c := deps.HTTPClient
	if c == nil {
		c = provider.DefaultHTTPClient()
	}
	return &ASR{opts: o, client: c}, nil
}

// SampleRate implements provider.ASR.
func (a *ASR) SampleRate() int { return sampleRate }

// NewStream implements provider.ASR.
func (a *ASR) NewStream(ctx context.Context, opts provider.ASROptions) (provider.ASRStream, error) {
	lang := a.opts.Language
	if lang == "" {
		lang = opts.Language
	}
	return &stream{a: a, lang: shortLang(lang), max: a.opts.MaxSeconds * sampleRate}, nil
}

// shortLang reduces a BCP-47 tag to its primary language subtag ("en-US" -> "en").
func shortLang(tag string) string {
	tag = strings.TrimSpace(tag)
	if i := strings.IndexAny(tag, "-_"); i >= 0 {
		tag = tag[:i]
	}
	return strings.ToLower(tag)
}

type stream struct {
	a    *ASR
	lang string
	max  int

	mu     sync.Mutex
	pcm    []int16
	closed bool
}

var errClosed = errors.New("asr stream closed")

func (s *stream) Write(pcm []int16) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return errClosed
	}
	room := s.max - len(s.pcm)
	if room <= 0 {
		return nil // drop audio beyond the cap
	}
	if len(pcm) > room {
		pcm = pcm[:room]
	}
	s.pcm = append(s.pcm, pcm...)
	return nil
}

func (s *stream) Finish(ctx context.Context) (string, error) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return "", errClosed
	}
	s.closed = true
	pcm := s.pcm
	s.pcm = nil
	s.mu.Unlock()

	if len(pcm) < sampleRate/5 { // < 200 ms: nothing worth sending
		return "", nil
	}
	return s.a.transcribe(ctx, pcm, s.lang)
}

func (s *stream) Close() error {
	s.mu.Lock()
	s.closed = true
	s.pcm = nil
	s.mu.Unlock()
	return nil
}

func (a *ASR) transcribe(ctx context.Context, pcm []int16, lang string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, time.Duration(a.opts.TimeoutSeconds)*time.Second)
	defer cancel()

	var body bytes.Buffer
	mw := multipart.NewWriter(&body)
	fw, err := mw.CreateFormFile("file", "audio.wav")
	if err != nil {
		return "", err
	}
	if _, err := fw.Write(audio.EncodeWAV(pcm, sampleRate)); err != nil {
		return "", err
	}
	_ = mw.WriteField("model", a.opts.Model)
	_ = mw.WriteField("response_format", "json")
	if lang != "" {
		_ = mw.WriteField("language", lang)
	}
	if a.opts.Prompt != "" {
		_ = mw.WriteField("prompt", a.opts.Prompt)
	}
	if err := mw.Close(); err != nil {
		return "", err
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, provider.JoinURL(a.opts.BaseURL, "audio/transcriptions"), &body)
	if err != nil {
		return "", fmt.Errorf("asr openai: %w", err)
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	if a.opts.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+a.opts.APIKey)
	}
	resp, err := a.client.Do(req)
	if err != nil {
		return "", fmt.Errorf("asr openai: request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("asr openai: %w", provider.HTTPError(resp))
	}
	var out struct {
		Text string `json:"text"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", fmt.Errorf("asr openai: bad response: %w", err)
	}
	return strings.TrimSpace(out.Text), nil
}
