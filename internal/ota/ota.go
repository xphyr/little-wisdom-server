// Package ota serves the device provisioning endpoints: the OTA check-in,
// activation polling, and firmware downloads.
package ota

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"little-wisdom-server/internal/devices"
	"little-wisdom-server/internal/httpx"
)

// Handler serves OTA and activation.
type Handler struct {
	Reg          *devices.Registry
	Log          *slog.Logger
	PublicURL    string // e.g. https://voice.example.com
	WSPath       string
	FirmwarePath string // URL prefix for firmware downloads
	FirmwareDir  string // "" disables firmware updates
	Location     *time.Location
	TrustProxy   bool
	Limiter      *httpx.Limiter // per client IP

	Now func() time.Time
}

const maxBody = 64 << 10

// Register adds the routes under otaPath (which ends in "/").
func (h *Handler) Register(mux *http.ServeMux, otaPath string) {
	base := strings.TrimSuffix(otaPath, "/")
	mux.HandleFunc("POST "+base, h.checkIn)
	mux.HandleFunc("POST "+base+"/", h.checkIn)
	mux.HandleFunc("GET "+base, h.health)
	mux.HandleFunc("GET "+base+"/", h.health)
	// The firmware appends "activate" to the OTA URL (adding "/" if missing).
	mux.HandleFunc("POST "+base+"/activate", h.activate)
	if h.FirmwareDir != "" {
		mux.HandleFunc("GET "+strings.TrimSuffix(h.FirmwarePath, "/")+"/{board}/{file}", h.firmware)
	}
}

func (h *Handler) now() time.Time {
	if h.Now != nil {
		return h.Now()
	}
	return time.Now()
}

func (h *Handler) health(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintln(w, "OTA endpoint is running. Devices POST their check-in here.")
}

// checkInBody is the part of the device's report we use. Everything is
// parsed leniently: unexpected types are ignored, not rejected.
type checkInBody struct {
	Language    json.RawMessage `json:"language"`
	MACAddress  json.RawMessage `json:"mac_address"`
	UUID        json.RawMessage `json:"uuid"`
	ChipModel   json.RawMessage `json:"chip_model_name"`
	Application struct {
		Version json.RawMessage `json:"version"`
	} `json:"application"`
	Board struct {
		Type json.RawMessage `json:"type"`
	} `json:"board"`
	Protocol struct {
		Features json.RawMessage `json:"features"`
	} `json:"protocol"`
}

func str(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

func (h *Handler) checkIn(w http.ResponseWriter, r *http.Request) {
	if !h.Limiter.Allow(httpx.ClientIP(r, h.TrustProxy)) {
		httpx.Error(w, http.StatusTooManyRequests, "rate limited")
		return
	}
	deviceID := r.Header.Get("Device-Id")
	if deviceID == "" {
		httpx.Error(w, http.StatusBadRequest, "Device-Id header is required")
		return
	}
	var body checkInBody
	b, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		httpx.Error(w, http.StatusRequestEntityTooLarge, "request body too large")
		return
	}
	if len(strings.TrimSpace(string(b))) > 0 {
		if err := json.Unmarshal(b, &body); err != nil {
			httpx.Error(w, http.StatusBadRequest, "body must be a JSON object")
			return
		}
	}
	clientID := r.Header.Get("Client-Id")
	if clientID == "" {
		clientID = str(body.UUID)
	} else if u := str(body.UUID); u != "" && !strings.EqualFold(u, clientID) {
		httpx.Error(w, http.StatusBadRequest, "Client-Id does not match body uuid")
		return
	}
	var features json.RawMessage
	if len(body.Protocol.Features) > 0 && body.Protocol.Features[0] == '{' {
		features = body.Protocol.Features
	}
	lang := str(body.Language)
	if lang == "" {
		lang = r.Header.Get("Accept-Language")
	}
	res, err := h.Reg.CheckIn(devices.CheckIn{
		DeviceID:   deviceID,
		ClientID:   clientID,
		UserAgent:  r.Header.Get("User-Agent"),
		Language:   lang,
		Board:      str(body.Board.Type),
		AppVersion: str(body.Application.Version),
		ChipModel:  str(body.ChipModel),
		Features:   features,
	})
	switch {
	case errors.Is(err, devices.ErrBadIdentity):
		httpx.Error(w, http.StatusBadRequest, "invalid Device-Id or Client-Id")
		return
	case errors.Is(err, devices.ErrRevoked):
		httpx.Error(w, http.StatusForbidden, "device is not allowed")
		return
	case err != nil:
		h.Log.Error("check-in failed", "err", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}

	now := h.now()
	_, offset := now.In(h.Location).Zone()
	resp := map[string]any{
		"server_time": map[string]any{
			"timestamp":       now.UnixMilli(),
			"timezone_offset": offset / 60,
		},
	}
	if res.Token != "" {
		resp["websocket"] = map[string]any{
			"url":     WebSocketURL(h.PublicURL, h.WSPath),
			"token":   res.Token,
			"version": 1,
		}
		if fw := h.latestFirmware(res.Device.Board, res.Device.AppVersion); fw != nil {
			resp["firmware"] = fw
		} else {
			resp["firmware"] = map[string]any{"version": res.Device.AppVersion, "url": ""}
		}
		h.Log.Info("device check-in", "device", res.Device.ID, "board", res.Device.Board, "version", res.Device.AppVersion)
	}
	if a := res.Activation; a != nil {
		resp["activation"] = map[string]any{
			"code":       a.Code,
			"message":    activationMessage(lang, a.Code),
			"challenge":  a.Challenge,
			"timeout_ms": int(time.Until(a.Expires).Milliseconds()),
		}
		h.Log.Info("device awaiting approval", "device", res.Device.ID, "code", a.Code)
	}
	httpx.JSON(w, http.StatusOK, resp)
}

func activationMessage(lang, code string) string {
	// The firmware shows this on screen and plays the digits. Only English
	// is provided; translations can be added here keyed on lang.
	_ = lang
	return "Approve this device on your server with code\n" + code
}

func (h *Handler) activate(w http.ResponseWriter, r *http.Request) {
	if !h.Limiter.Allow(httpx.ClientIP(r, h.TrustProxy)) {
		httpx.Error(w, http.StatusTooManyRequests, "rate limited")
		return
	}
	_, _ = io.Copy(io.Discard, http.MaxBytesReader(w, r.Body, maxBody))
	d, ok, err := h.Reg.Poll(r.Header.Get("Device-Id"), r.Header.Get("Client-Id"))
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid Device-Id or Client-Id")
		return
	}
	if !ok {
		httpx.JSON(w, http.StatusAccepted, map[string]any{"message": "Device activation timeout"})
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"message": "Device activated", "device_id": devices.RecordID(d.ID)})
}

// WebSocketURL derives the ws:// or wss:// URL from the public base URL.
func WebSocketURL(public, path string) string {
	u, err := url.Parse(public)
	if err != nil {
		return ""
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	u.Path = strings.TrimRight(u.Path, "/") + path
	return u.String()
}

// ---------------------------------------------------------------- firmware

var (
	boardRe   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	versionRe = regexp.MustCompile(`^[0-9]+(\.[0-9]+){0,3}$`)
)

// parseVersion turns "1.6.2" into comparable integers.
func parseVersion(v string) ([]int, bool) {
	if !versionRe.MatchString(v) {
		return nil, false
	}
	parts := strings.Split(v, ".")
	out := make([]int, len(parts))
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			return nil, false
		}
		out[i] = n
	}
	return out, true
}

func compareVersions(a, b []int) int {
	for i := 0; i < max(len(a), len(b)); i++ {
		var x, y int
		if i < len(a) {
			x = a[i]
		}
		if i < len(b) {
			y = b[i]
		}
		if x != y {
			if x < y {
				return -1
			}
			return 1
		}
	}
	return 0
}

// latestFirmware returns the firmware object for the newest image for
// board, or nil if there is none.
func (h *Handler) latestFirmware(board, _ string) map[string]any {
	if h.FirmwareDir == "" || !boardRe.MatchString(board) {
		return nil
	}
	entries, err := os.ReadDir(filepath.Join(h.FirmwareDir, board))
	if err != nil {
		return nil
	}
	var best []int
	var bestName string
	for _, e := range entries {
		if !e.Type().IsRegular() || !strings.HasSuffix(e.Name(), ".bin") {
			continue
		}
		v, ok := parseVersion(strings.TrimSuffix(e.Name(), ".bin"))
		if !ok {
			continue
		}
		if best == nil || compareVersions(v, best) > 0 {
			best, bestName = v, e.Name()
		}
	}
	if best == nil {
		return nil
	}
	u := strings.TrimRight(h.PublicURL, "/") + strings.TrimSuffix(h.FirmwarePath, "/") + "/" + url.PathEscape(board) + "/" + url.PathEscape(bestName)
	return map[string]any{"version": strings.TrimSuffix(bestName, ".bin"), "url": u}
}

func (h *Handler) firmware(w http.ResponseWriter, r *http.Request) {
	board, file := r.PathValue("board"), r.PathValue("file")
	ver := strings.TrimSuffix(file, ".bin")
	if !boardRe.MatchString(board) || !strings.HasSuffix(file, ".bin") || !versionRe.MatchString(ver) {
		http.NotFound(w, r)
		return
	}
	// os.Root confines the open to FirmwareDir, including through symlinks.
	root, err := os.OpenRoot(h.FirmwareDir)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer root.Close()
	f, err := root.Open(filepath.Join(board, file))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		http.NotFound(w, r)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeContent(w, r, file, fi.ModTime(), f)
}
