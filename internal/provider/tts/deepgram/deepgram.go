// Package deepgram implements text-to-speech with Deepgram Aura's REST API,
// requesting raw 16-bit PCM so no decoding is needed.
//
// Options (type "deepgram"):
//
//	{
//	  "type": "deepgram",
//	  "api_key": "${DEEPGRAM_API_KEY}",      // required
//	  "base_url": "https://api.deepgram.com", // default
//	  "model": "aura-2-thalia-en",            // default; the voice
//	  "sample_rate": 24000,                   // default 24000
//	  "timeout_seconds": 30                   // default 30
//	}
//
// A per-request voice (TTSOptions.Voice) replaces the model name.
package deepgram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"little-wisdom-server/internal/audio"
	"little-wisdom-server/internal/provider"
)

const maxResponse = 20 << 20

// Options configures the provider.
type Options struct {
	BaseURL        string `json:"base_url"`
	APIKey         string `json:"api_key"`
	Model          string `json:"model"`
	SampleRate     int    `json:"sample_rate"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

func init() {
	provider.RegisterTTS("deepgram", func(cfg provider.Config, deps provider.Deps) (provider.TTS, error) {
		var o Options
		if err := cfg.Decode(&o); err != nil {
			return nil, fmt.Errorf("tts deepgram: %w", err)
		}
		return New(o, deps)
	})
}

// TTS is the provider.
type TTS struct {
	opts   Options
	client *http.Client
}

// New builds the provider with defaults applied.
func New(o Options, deps provider.Deps) (*TTS, error) {
	if o.APIKey == "" {
		return nil, errors.New("tts deepgram: api_key is required")
	}
	if o.BaseURL == "" {
		o.BaseURL = "https://api.deepgram.com"
	}
	if o.Model == "" {
		o.Model = "aura-2-thalia-en"
	}
	if o.SampleRate <= 0 {
		o.SampleRate = 24000
	}
	if o.TimeoutSeconds <= 0 {
		o.TimeoutSeconds = 30
	}
	c := deps.HTTPClient
	if c == nil {
		c = provider.DefaultHTTPClient()
	}
	return &TTS{opts: o, client: c}, nil
}

// Synthesize implements provider.TTS.
func (t *TTS) Synthesize(ctx context.Context, text string, opts provider.TTSOptions) (provider.Audio, error) {
	model := t.opts.Model
	if opts.Voice != "" {
		model = opts.Voice
	}
	q := url.Values{}
	q.Set("model", model)
	q.Set("encoding", "linear16")
	q.Set("sample_rate", strconv.Itoa(t.opts.SampleRate))
	q.Set("container", "none")
	body, _ := json.Marshal(map[string]string{"text": text})

	ctx, cancel := context.WithTimeout(ctx, time.Duration(t.opts.TimeoutSeconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, provider.JoinURL(t.opts.BaseURL, "v1/speak")+"?"+q.Encode(), bytes.NewReader(body))
	if err != nil {
		return provider.Audio{}, fmt.Errorf("tts deepgram: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Token "+t.opts.APIKey)
	resp, err := t.client.Do(req)
	if err != nil {
		return provider.Audio{}, fmt.Errorf("tts deepgram: request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return provider.Audio{}, fmt.Errorf("tts deepgram: %w", provider.HTTPError(resp))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return provider.Audio{}, fmt.Errorf("tts deepgram: reading audio: %w", err)
	}
	if len(data) > maxResponse {
		return provider.Audio{}, errors.New("tts deepgram: audio response too large")
	}
	return provider.Audio{PCM: audio.BytesToPCM(data), SampleRate: t.opts.SampleRate}, nil
}
