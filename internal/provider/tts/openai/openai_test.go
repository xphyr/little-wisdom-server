package openai

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"little-wisdom-server/internal/audio"
	"little-wisdom-server/internal/provider"
)

func TestPCM(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/speech" || r.Header.Get("Authorization") != "Bearer k" {
			t.Errorf("bad request %s auth=%q", r.URL.Path, r.Header.Get("Authorization"))
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["input"] != "Hi." || req["voice"] != "nova" || req["response_format"] != "pcm" || req["model"] != "gpt-4o-mini-tts" {
			t.Errorf("body = %v", req)
		}
		if _, ok := req["speed"]; ok {
			t.Errorf("speed should be omitted")
		}
		_, _ = w.Write(audio.PCMToBytes([]int16{1, -2, 3}))
	}))
	defer srv.Close()
	tts, _ := New(Options{BaseURL: srv.URL + "/v1", APIKey: "k"}, provider.Deps{})
	a, err := tts.Synthesize(context.Background(), "Hi.", provider.TTSOptions{Voice: "nova"})
	if err != nil {
		t.Fatal(err)
	}
	if a.SampleRate != 24000 || len(a.PCM) != 3 || a.PCM[1] != -2 {
		t.Fatalf("audio = %+v", a)
	}
}

func TestWAV(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(audio.EncodeWAV([]int16{5, 6, 7, 8}, 22050))
	}))
	defer srv.Close()
	tts, _ := New(Options{BaseURL: srv.URL, ResponseFormat: "wav"}, provider.Deps{})
	a, err := tts.Synthesize(context.Background(), "x", provider.TTSOptions{})
	if err != nil || a.SampleRate != 22050 || len(a.PCM) != 4 {
		t.Fatalf("a=%+v err=%v", a, err)
	}
}

func TestErrors(t *testing.T) {
	if _, err := New(Options{ResponseFormat: "mp3"}, provider.Deps{}); err == nil {
		t.Fatal("mp3 should be rejected")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "nope", http.StatusTooManyRequests)
	}))
	defer srv.Close()
	tts, _ := New(Options{BaseURL: srv.URL, APIKey: "topsecret"}, provider.Deps{})
	_, err := tts.Synthesize(context.Background(), "x", provider.TTSOptions{})
	if err == nil || strings.Contains(err.Error(), "topsecret") || !strings.Contains(err.Error(), "429") {
		t.Fatalf("err = %v", err)
	}
}
