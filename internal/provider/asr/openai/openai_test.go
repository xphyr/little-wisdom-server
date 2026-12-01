package openai

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"little-wisdom-server/internal/audio"
	"little-wisdom-server/internal/provider"
)

func TestTranscribe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/audio/transcriptions" || r.Method != http.MethodPost {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer k" {
			t.Errorf("auth = %q", got)
		}
		if err := r.ParseMultipartForm(1 << 22); err != nil {
			t.Fatal(err)
		}
		if r.FormValue("model") != "m" || r.FormValue("language") != "en" || r.FormValue("response_format") != "json" {
			t.Errorf("form = %v", r.MultipartForm.Value)
		}
		f, _, err := r.FormFile("file")
		if err != nil {
			t.Fatal(err)
		}
		b, _ := io.ReadAll(f)
		pcm, rate, err := audio.DecodeWAV(b)
		if err != nil || rate != 16000 || len(pcm) != 8000 {
			t.Errorf("wav: rate=%d n=%d err=%v", rate, len(pcm), err)
		}
		_, _ = io.WriteString(w, `{"text":"  hello world "}`)
	}))
	defer srv.Close()

	a, _ := New(Options{BaseURL: srv.URL + "/v1/", APIKey: "k", Model: "m"}, provider.Deps{})
	s, _ := a.NewStream(context.Background(), provider.ASROptions{Language: "en-US"})
	_ = s.Write(make([]int16, 4000))
	_ = s.Write(make([]int16, 4000))
	text, err := s.Finish(context.Background())
	if err != nil || text != "hello world" {
		t.Fatalf("text=%q err=%v", text, err)
	}
}

func TestShortAudioSkipsRequest(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { calls.Add(1) }))
	defer srv.Close()
	a, _ := New(Options{BaseURL: srv.URL}, provider.Deps{})
	s, _ := a.NewStream(context.Background(), provider.ASROptions{})
	_ = s.Write(make([]int16, 1000))
	text, err := s.Finish(context.Background())
	if err != nil || text != "" || calls.Load() != 0 {
		t.Fatalf("text=%q err=%v calls=%d", text, err, calls.Load())
	}
}

func TestErrorHasNoKey(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad key", http.StatusUnauthorized)
	}))
	defer srv.Close()
	a, _ := New(Options{BaseURL: srv.URL, APIKey: "sekrit"}, provider.Deps{})
	s, _ := a.NewStream(context.Background(), provider.ASROptions{})
	_ = s.Write(make([]int16, 16000))
	_, err := s.Finish(context.Background())
	if err == nil || strings.Contains(err.Error(), "sekrit") || !strings.Contains(err.Error(), "401") {
		t.Fatalf("err = %v", err)
	}
}

func TestMaxSeconds(t *testing.T) {
	a, _ := New(Options{MaxSeconds: 1}, provider.Deps{})
	s, _ := a.NewStream(context.Background(), provider.ASROptions{})
	_ = s.Write(make([]int16, 20000))
	if n := len(s.(*stream).pcm); n != 16000 {
		t.Fatalf("buffered %d", n)
	}
}

func TestRegistered(t *testing.T) {
	_, err := provider.NewASR(provider.Config{Type: "openai", Options: []byte(`{"type":"openai","model":"x"}`)}, provider.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	_, err = provider.NewASR(provider.Config{Type: "openai", Options: []byte(`{"type":"openai","modle":"x"}`)}, provider.Deps{})
	if err == nil {
		t.Fatal("expected unknown-field error")
	}
}
