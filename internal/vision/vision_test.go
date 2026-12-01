package vision

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"little-wisdom-server/internal/auth"
	"little-wisdom-server/internal/devices"
	"little-wisdom-server/internal/httpx"
	"little-wisdom-server/internal/store"
)

type fakeModel struct{ got []byte }

func (f *fakeModel) Describe(_ context.Context, q string, img []byte, mime string) (string, error) {
	f.got = img
	return "a mug (" + mime + ")", nil
}

var jpeg = append([]byte{0xFF, 0xD8, 0xFF, 0xE0}, bytes.Repeat([]byte{0}, 64)...)

func setup(t *testing.T) (*Handler, string) {
	dir := t.TempDir()
	keys, _, err := auth.LoadOrCreate(dir)
	if err != nil {
		t.Fatal(err)
	}
	st, _ := store.Open(dir)
	reg := &devices.Registry{Store: st, Keys: keys, Log: slog.New(slog.NewTextHandler(io.Discard, nil)), CodeTTL: time.Minute, AutoApprove: true}
	if _, err := reg.CheckIn(devices.CheckIn{DeviceID: "aa:bb:cc:dd:ee:ff", ClientID: "6f1b8a4e-2c7d-4b5e-9a10-3c2d1e0f9a8b"}); err != nil {
		t.Fatal(err)
	}
	d, _ := st.Get("aa:bb:cc:dd:ee:ff")
	h := &Handler{Reg: reg, Model: &fakeModel{}, Log: reg.Log, Limiter: httpx.NewLimiter(100, 100)}
	return h, reg.VisionToken(d, time.Hour)
}

func upload(h http.Handler, token string, file []byte) *httptest.ResponseRecorder {
	var body bytes.Buffer
	w := multipart.NewWriter(&body)
	_ = w.WriteField("question", "What is this?")
	fw, _ := w.CreateFormFile("file", "camera.jpg")
	_, _ = fw.Write(file)
	_ = w.Close()
	req := httptest.NewRequest(http.MethodPost, "/xiaozhi/vision", &body)
	req.Header.Set("Content-Type", w.FormDataContentType())
	req.Header.Set("Device-Id", "aa:bb:cc:dd:ee:ff")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rr := httptest.NewRecorder()
	h.ServeHTTP(rr, req)
	return rr
}

func TestVision(t *testing.T) {
	h, token := setup(t)
	if rr := upload(h, token, jpeg); rr.Code != 200 || !bytes.Contains(rr.Body.Bytes(), []byte(`"success":true`)) {
		t.Fatalf("good upload: %d %s", rr.Code, rr.Body)
	}
	if rr := upload(h, "", jpeg); rr.Code != 401 {
		t.Errorf("no token: %d", rr.Code)
	}
	if rr := upload(h, token+"x", jpeg); rr.Code != 401 {
		t.Errorf("bad token: %d", rr.Code)
	}
	if rr := upload(h, token, []byte("#!/bin/sh\necho not an image")); rr.Code != 400 {
		t.Errorf("non-image: %d", rr.Code)
	}
	if rr := upload(h, token, append(jpeg, make([]byte, MaxImage)...)); rr.Code != 400 {
		t.Errorf("oversized: %d", rr.Code)
	}
}
