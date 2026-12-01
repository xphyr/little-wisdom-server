// Package vision serves the endpoint camera devices post photos to. The
// device's camera tool uploads a JPEG with a question; the answer becomes the
// tool result the language model sees. Photos are never stored.
package vision

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"mime"
	"mime/multipart"
	"net/http"
	"strings"
	"time"

	"little-wisdom-server/internal/auth"
	"little-wisdom-server/internal/devices"
	"little-wisdom-server/internal/httpx"
	"little-wisdom-server/internal/provider"
)

// Limits.
const (
	MaxImage    = 5 << 20
	maxQuestion = 2000
)

// Handler answers questions about photos.
type Handler struct {
	Reg        *devices.Registry
	Model      provider.VisionModel
	Log        *slog.Logger
	Limiter    *httpx.Limiter // per device
	TrustProxy bool
	Timeout    time.Duration
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		httpx.Error(w, http.StatusMethodNotAllowed, "POST only")
		return
	}
	dev, err := h.Reg.AuthenticateVision(auth.BearerToken(r.Header.Get("Authorization")), r.Header.Get("Device-Id"))
	if err != nil {
		httpx.Error(w, http.StatusUnauthorized, "invalid or expired token")
		return
	}
	if !h.Limiter.Allow(dev.ID) {
		httpx.Error(w, http.StatusTooManyRequests, "rate limited")
		return
	}
	question, img, err := readForm(w, r)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	ctype := http.DetectContentType(img)
	switch ctype {
	case "image/jpeg", "image/png", "image/gif", "image/webp", "image/bmp":
	default:
		httpx.Error(w, http.StatusBadRequest, "file is not a supported image")
		return
	}
	if question == "" {
		question = "Describe what you see."
	}
	timeout := h.Timeout
	if timeout == 0 {
		timeout = 60 * time.Second
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	start := time.Now()
	answer, err := h.Model.Describe(ctx, question, img, ctype)
	if err != nil {
		h.Log.Error("vision model failed", "device", dev.ID, "err", err)
		httpx.Error(w, http.StatusInternalServerError, "vision model failed")
		return
	}
	h.Log.Info("vision request", "device", dev.ID, "bytes", len(img), "ms", time.Since(start).Milliseconds())
	httpx.JSON(w, http.StatusOK, map[string]any{"success": true, "result": answer})
}

// readForm streams the multipart body, keeping only the "question" text and
// the "file" image, each with a size limit.
func readForm(w http.ResponseWriter, r *http.Request) (string, []byte, error) {
	mt, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		return "", nil, errors.New("expected multipart/form-data")
	}
	body := http.MaxBytesReader(w, r.Body, MaxImage+64<<10)
	mr := multipart.NewReader(body, params["boundary"])
	var question string
	var img []byte
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", nil, errors.New("malformed or oversized upload")
		}
		switch p.FormName() {
		case "question":
			b, err := io.ReadAll(io.LimitReader(p, maxQuestion+1))
			if err != nil || len(b) > maxQuestion {
				return "", nil, errors.New("question too long")
			}
			question = strings.TrimSpace(string(b))
		case "file":
			b, err := io.ReadAll(io.LimitReader(p, MaxImage+1))
			if err != nil {
				return "", nil, errors.New("malformed or oversized upload")
			}
			if len(b) > MaxImage {
				return "", nil, errors.New("image too large")
			}
			img = b
		default:
			_, _ = io.Copy(io.Discard, io.LimitReader(p, 64<<10))
		}
		p.Close()
	}
	if len(img) == 0 {
		return "", nil, errors.New("missing file")
	}
	return question, img, nil
}
