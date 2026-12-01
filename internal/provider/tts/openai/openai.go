// Package openai implements text-to-speech against any OpenAI-compatible
// /audio/speech endpoint (OpenAI, Kokoro-FastAPI, speaches).
//
// By default it requests raw PCM ("pcm": signed 16-bit little-endian mono at
// pcm_sample_rate, 24000 Hz for OpenAI), which avoids decoding compressed
// audio. "wav" is also supported for servers that can't return raw PCM.
//
// Options (type "openai"):
//
//	{
//	  "type": "openai",
//	  "base_url": "https://api.openai.com/v1",  // default
//	  "api_key": "${OPENAI_API_KEY}",           // optional for local servers
//	  "model": "gpt-4o-mini-tts",               // default
//	  "voice": "alloy",                         // default
//	  "response_format": "pcm",                 // "pcm" (default) or "wav"
//	  "pcm_sample_rate": 24000,                 // rate of "pcm" output, default 24000
//	  "speed": 1.0,                             // optional
//	  "instructions": "Speak warmly.",          // optional (gpt-4o-mini-tts)
//	  "timeout_seconds": 30                     // default 30
//	}
package openai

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

// maxResponse caps the audio body we are willing to read.
const maxResponse = 20 << 20

// Options configures the provider.
type Options struct {
	BaseURL        string  `json:"base_url"`
	APIKey         string  `json:"api_key"`
	Model          string  `json:"model"`
	Voice          string  `json:"voice"`
	ResponseFormat string  `json:"response_format"`
	PCMSampleRate  int     `json:"pcm_sample_rate"`
	Speed          float64 `json:"speed"`
	Instructions   string  `json:"instructions"`
	TimeoutSeconds int     `json:"timeout_seconds"`
}

func init() {
	provider.RegisterTTS("openai", func(cfg provider.Config, deps provider.Deps) (provider.TTS, error) {
		var o Options
		if err := cfg.Decode(&o); err != nil {
			return nil, fmt.Errorf("tts openai: %w", err)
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
		o.BaseURL = "https://api.openai.com/v1"
	}
	if o.Model == "" {
		o.Model = "gpt-4o-mini-tts"
	}
	if o.Voice == "" {
		o.Voice = "alloy"
	}
	switch o.ResponseFormat {
	case "":
		o.ResponseFormat = "pcm"
	case "pcm", "wav":
	default:
		return nil, fmt.Errorf("tts openai: response_format must be \"pcm\" or \"wav\", got %q", o.ResponseFormat)
	}
	if o.PCMSampleRate <= 0 {
		o.PCMSampleRate = 24000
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
	Model          string  `json:"model"`
	Input          string  `json:"input"`
	Voice          string  `json:"voice"`
	ResponseFormat string  `json:"response_format"`
	Speed          float64 `json:"speed,omitempty"`
	Instructions   string  `json:"instructions,omitempty"`
}

// Synthesize implements provider.TTS.
func (t *TTS) Synthesize(ctx context.Context, text string, opts provider.TTSOptions) (provider.Audio, error) {
	voice := t.opts.Voice
	if opts.Voice != "" {
		voice = opts.Voice
	}
	body, _ := json.Marshal(request{
		Model:          t.opts.Model,
		Input:          text,
		Voice:          voice,
		ResponseFormat: t.opts.ResponseFormat,
		Speed:          t.opts.Speed,
		Instructions:   t.opts.Instructions,
	})
	ctx, cancel := context.WithTimeout(ctx, time.Duration(t.opts.TimeoutSeconds)*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, provider.JoinURL(t.opts.BaseURL, "audio/speech"), bytes.NewReader(body))
	if err != nil {
		return provider.Audio{}, fmt.Errorf("tts openai: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	if t.opts.APIKey != "" {
		req.Header.Set("Authorization", "Bearer "+t.opts.APIKey)
	}
	resp, err := t.client.Do(req)
	if err != nil {
		return provider.Audio{}, fmt.Errorf("tts openai: request failed: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return provider.Audio{}, fmt.Errorf("tts openai: %w", provider.HTTPError(resp))
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse+1))
	if err != nil {
		return provider.Audio{}, fmt.Errorf("tts openai: reading audio: %w", err)
	}
	if len(data) > maxResponse {
		return provider.Audio{}, errors.New("tts openai: audio response too large")
	}
	if t.opts.ResponseFormat == "wav" {
		pcm, rate, err := audio.DecodeWAV(data)
		if err != nil {
			return provider.Audio{}, fmt.Errorf("tts openai: %w", err)
		}
		return provider.Audio{PCM: pcm, SampleRate: rate}, nil
	}
	return provider.Audio{PCM: audio.BytesToPCM(data), SampleRate: t.opts.PCMSampleRate}, nil
}
