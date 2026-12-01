package piper

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"little-wisdom-server/internal/audio"
	"little-wisdom-server/internal/provider"
)

func TestPiper(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/" || r.Method != http.MethodPost {
			t.Errorf("bad request %s %s", r.Method, r.URL.Path)
		}
		var req map[string]any
		_ = json.NewDecoder(r.Body).Decode(&req)
		if req["text"] != "Hello." || req["voice"] != "v1" || req["speaker_id"] != float64(2) {
			t.Errorf("body = %v", req)
		}
		if _, ok := req["length_scale"]; ok {
			t.Errorf("length_scale should be omitted")
		}
		_, _ = w.Write(audio.EncodeWAV([]int16{1, 2, 3}, 22050))
	}))
	defer srv.Close()
	sid := 2
	tts, err := New(Options{BaseURL: srv.URL, Voice: "v1", SpeakerID: &sid}, provider.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	a, err := tts.Synthesize(context.Background(), "Hello.", provider.TTSOptions{})
	if err != nil || a.SampleRate != 22050 || len(a.PCM) != 3 {
		t.Fatalf("a=%+v err=%v", a, err)
	}
}

func TestRequiresURL(t *testing.T) {
	if _, err := New(Options{}, provider.Deps{}); err == nil {
		t.Fatal("expected error")
	}
}

func TestNonWAV(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte("not audio"))
	}))
	defer srv.Close()
	tts, _ := New(Options{BaseURL: srv.URL}, provider.Deps{})
	if _, err := tts.Synthesize(context.Background(), "x", provider.TTSOptions{}); err == nil {
		t.Fatal("expected error")
	}
}
