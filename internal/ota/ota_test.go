package ota

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

func TestFirmwareServingIsConfined(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "cognog-v3"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"1.2.0", "1.10.0", "1.9.9"} {
		_ = os.WriteFile(filepath.Join(dir, "cognog-v3", v+".bin"), []byte("fw"+v), 0o644)
	}
	secret := filepath.Join(t.TempDir(), "9.9.9.bin")
	_ = os.WriteFile(secret, []byte("secret"), 0o644)
	_ = os.Symlink(secret, filepath.Join(dir, "cognog-v3", "9.9.9.bin"))

	h := &Handler{FirmwareDir: dir, FirmwarePath: "/firmware/", PublicURL: "https://voice.example.com"}
	fw := h.latestFirmware("cognog-v3", "1.0.0")
	if fw == nil || fw["version"] != "1.10.0" || fw["url"] != "https://voice.example.com/firmware/cognog-v3/1.10.0.bin" {
		t.Fatalf("latest = %v", fw)
	}
	if h.latestFirmware("../etc", "") != nil {
		t.Fatal("bad board accepted")
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /firmware/{board}/{file}", h.firmware)
	get := func(p string) int {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest("GET", p, nil))
		return rr.Code
	}
	if c := get("/firmware/cognog-v3/1.10.0.bin"); c != 200 {
		t.Fatalf("valid download: %d", c)
	}
	for _, p := range []string{"/firmware/cognog-v3/9.9.9.bin", "/firmware/cognog-v3/..%2f..%2fx.bin", "/firmware/..%2f/1.0.bin", "/firmware/cognog-v3/a.bin"} {
		if c := get(p); c == 200 {
			t.Errorf("%s served", p)
		}
	}
}

func TestWebSocketURL(t *testing.T) {
	if u := WebSocketURL("https://v.example.com/base/", "/xiaozhi/v1/"); u != "wss://v.example.com/base/xiaozhi/v1/" {
		t.Fatal(u)
	}
	if u := WebSocketURL("http://10.0.0.2:8000", "/xiaozhi/v1/"); u != "ws://10.0.0.2:8000/xiaozhi/v1/" {
		t.Fatal(u)
	}
}
