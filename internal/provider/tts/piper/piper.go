// Package piper implements text-to-speech with a local Piper HTTP server
// (`python -m piper.http_server`), which returns WAV audio.
//
// Options (type "piper"):
//
//	{
//	  "type": "piper",
//	  "base_url": "http://piper:5000",   // required
//	  "voice": "en_US-lessac-medium",    // optional; server default otherwise
//	  "speaker_id": 0,                   // optional, multi-speaker voices
//	  "length_scale": 1.0,               // optional; >1 is slower
//	  "timeout_seconds": 30              // default 30
//	}
package piper

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"little-wisdom-server/internal/audio"
	"little-wisdom-server/internal/provider"
)

const maxResponse = 20 << 20

// Options configures the provider.
type Options struct {
	BaseURL        string   `json:"base_url"`
	Voice          string   `json:"voice"`
	SpeakerID      *int     `json:"speaker_id"`
	LengthScale    *float64 `json:"length_scale"`
	TimeoutSeconds int      `json:"timeout_seconds"`
}

func init() {
	provider.RegisterTTS("piper", func(cfg provider.Config, deps provider.Deps) (provider.TTS, error) {
		var o Options
		if err := cfg.Decode(&o); err != nil {
			return nil, fmt.Errorf("tts piper: %w", err)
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
	if o.BaseURL == "" {
		return nil, errors.New("tts piper: base_url is required")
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

type request struct {
	Text        string   `json:"text"`
	Voice       string   `json:"voice,omitempty"`
	SpeakerID   *int     `json:"speaker_id,omitempty"`
	LengthScale *float64 `json:"length_scale,omitempty"`
}

// Synthesize implements provider.TTS.
func (t *TTS) Synthesize(ctx context.Context, text string, opts provider.TTSOptions) (provider.Audio, error) {
	voice := t.opts.Voice
	if opts.Voice != "" {
		voice = opts.Voice
	}
	body, _ := json.Marshal(request{Text: text, Voice: voice, SpeakerID: t.opts.SpeakerID, LengthScale: t.opts.LengthScale})
	ctx, cancel := context.WithTimeout(ctx, time.Duration(t.opts.TimeoutSeconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, provider.JoinURL(t.opts.BaseURL, ""), bytes.NewReader(body))
	if err != nil {
		return provider.Audio{}, fmt.Errorf("tts piper: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := t.client.Do(req)
	if err != nil {
		return provider.Audio{}, fmt.Errorf("tts piper: request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return provider.Audio{}, fmt.Errorf("tts piper: %w", provider.HTTPError(resp))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return provider.Audio{}, fmt.Errorf("tts piper: reading audio: %w", err)
	}
	if len(data) > maxResponse {
		return provider.Audio{}, errors.New("tts piper: audio response too large")
	}
	pcm, rate, err := audio.DecodeWAV(data)
	if err != nil {
		return provider.Audio{}, fmt.Errorf("tts piper: %w", err)
	}
	return provider.Audio{PCM: pcm, SampleRate: rate}, nil
}
