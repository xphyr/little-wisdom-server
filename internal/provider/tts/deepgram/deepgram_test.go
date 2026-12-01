package deepgram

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

func TestSpeak(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/v1/speak" || q.Get("model") != "aura-2-luna-en" || q.Get("encoding") != "linear16" ||
			q.Get("sample_rate") != "16000" || q.Get("container") != "none" || r.Header.Get("Authorization") != "Token k" {
			t.Errorf("bad request %s", r.URL)
		}
		var body map[string]string
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["text"] != "Hello." {
			t.Errorf("body = %v", body)
		}
		_, _ = w.Write(audio.PCMToBytes([]int16{9, 8}))
	}))
	defer srv.Close()
	tts, err := New(Options{BaseURL: srv.URL, APIKey: "k", SampleRate: 16000}, provider.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	a, err := tts.Synthesize(context.Background(), "Hello.", provider.TTSOptions{Voice: "aura-2-luna-en"})
	if err != nil || a.SampleRate != 16000 || len(a.PCM) != 2 {
		t.Fatalf("a=%+v err=%v", a, err)
	}
}

func TestErrors(t *testing.T) {
	if _, err := New(Options{}, provider.Deps{}); err == nil {
		t.Fatal("missing key should fail")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad", http.StatusBadRequest)
	}))
	defer srv.Close()
	tts, _ := New(Options{BaseURL: srv.URL, APIKey: "hidden-key"}, provider.Deps{})
	_, err := tts.Synthesize(context.Background(), "x", provider.TTSOptions{})
	if err == nil || strings.Contains(err.Error(), "hidden-key") {
		t.Fatalf("err = %v", err)
	}
}
