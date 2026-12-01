// Package admin serves the operator API and a small web page for approving
// devices. Every API call needs "Authorization: Bearer <admin token>" (the
// token is in <data_dir>/admin.token). Using a header rather than a cookie
// means there is no CSRF exposure. The listener defaults to loopback.
package admin

import (
	_ "embed"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"little-wisdom-server/internal/auth"
	"little-wisdom-server/internal/devices"
	"little-wisdom-server/internal/httpx"
	"little-wisdom-server/internal/mcp"
	"little-wisdom-server/internal/session"
	"little-wisdom-server/internal/store"
)

//go:embed index.html
var indexHTML []byte

//go:embed app.js
var appJS []byte

// Handler is the admin HTTP handler.
type Handler struct {
	Reg      *devices.Registry
	Keys     *auth.Keys
	Sessions *session.Server
	MCP      *mcp.Manager // may be nil
	History  *session.History
	Log      *slog.Logger
	Version  string
	Started  time.Time
	// AuthLimiter limits failed authentication attempts per client IP.
	AuthLimiter *httpx.Limiter
	TrustProxy  bool
}

// Routes returns the admin mux.
func (h *Handler) Routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", h.page)
	mux.HandleFunc("GET /app.js", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/javascript; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(appJS)
	})
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.Handle("GET /api/status", h.authed(h.status))
	mux.Handle("GET /api/devices", h.authed(h.listDevices))
	mux.Handle("POST /api/activate", h.authed(h.activate))
	mux.Handle("POST /api/devices/{id}/approve", h.authed(h.deviceAction))
	mux.Handle("POST /api/devices/{id}/revoke", h.authed(h.deviceAction))
	mux.Handle("POST /api/devices/{id}/disconnect", h.authed(h.deviceAction))
	mux.Handle("POST /api/devices/{id}/forget-history", h.authed(h.deviceAction))
	mux.Handle("PATCH /api/devices/{id}", h.authed(h.rename))
	mux.Handle("DELETE /api/devices/{id}", h.authed(h.deviceAction))
	return mux
}

func (h *Handler) page(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'unsafe-inline'; connect-src 'self'; form-action 'none'; frame-ancestors 'none'")
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write(indexHTML)
}

func (h *Handler) authed(fn http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !h.Keys.CheckAdmin(auth.BearerToken(r.Header.Get("Authorization"))) {
			if !h.AuthLimiter.Allow(httpx.ClientIP(r, h.TrustProxy)) {
				httpx.Error(w, http.StatusTooManyRequests, "too many failed attempts")
				return
			}
			httpx.Error(w, http.StatusUnauthorized, "admin token required")
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 16<<10)
		fn(w, r)
	})
}

type deviceView struct {
	store.Device
	Online bool `json:"online"`
}

func (h *Handler) listDevices(w http.ResponseWriter, r *http.Request) {
	online := map[string]bool{}
	for _, s := range h.Sessions.Sessions() {
		online[s.Device] = true
	}
	var out []deviceView
	for _, d := range h.Reg.Store.List() {
		d.Challenge = "" // not useful to the operator
		out = append(out, deviceView{Device: d, Online: online[d.ID]})
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"devices": out})
}

func (h *Handler) status(w http.ResponseWriter, r *http.Request) {
	resp := map[string]any{
		"version":  h.Version,
		"uptime_s": int(time.Since(h.Started).Seconds()),
		"sessions": h.Sessions.Sessions(),
	}
	if h.MCP != nil {
		resp["mcp_servers"] = h.MCP.Status()
	}
	httpx.JSON(w, http.StatusOK, resp)
}

func (h *Handler) activate(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Code string `json:"code"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpx.Error(w, http.StatusBadRequest, "expected {\"code\":\"123456\"}")
		return
	}
	d, err := h.Reg.ApproveCode(body.Code)
	if err != nil {
		httpx.Error(w, http.StatusNotFound, err.Error())
		return
	}
	h.Log.Info("device approved", "device", d.ID, "via", "code")
	httpx.JSON(w, http.StatusOK, map[string]any{"success": true, "device": d})
}

func (h *Handler) deviceAction(w http.ResponseWriter, r *http.Request) {
	id, err := store.NormalizeDeviceID(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid device id")
		return
	}
	var (
		d   store.Device
		act string
	)
	switch {
	case r.Method == http.MethodDelete:
		act = "deleted"
		err = h.Reg.Store.Delete(id)
		h.Sessions.Kick(id)
		h.History.Clear(id)
	case hasSuffix(r.URL.Path, "/approve"):
		act = "approved"
		d, err = h.Reg.ApproveID(id)
	case hasSuffix(r.URL.Path, "/revoke"):
		act = "revoked"
		d, err = h.Reg.Revoke(id)
		h.Sessions.Kick(id)
	case hasSuffix(r.URL.Path, "/disconnect"):
		act = "disconnected"
		if !h.Sessions.Kick(id) {
			err = errors.New("device is not connected")
		}
	case hasSuffix(r.URL.Path, "/forget-history"):
		act = "history cleared"
		h.History.Clear(id)
	}
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, store.ErrNotFound) {
			status = http.StatusNotFound
		}
		httpx.Error(w, status, err.Error())
		return
	}
	h.Log.Info("admin action", "device", id, "action", act)
	httpx.JSON(w, http.StatusOK, map[string]any{"success": true, "action": act, "device": d})
}

func (h *Handler) rename(w http.ResponseWriter, r *http.Request) {
	id, err := store.NormalizeDeviceID(r.PathValue("id"))
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid device id")
		return
	}
	var body struct {
		Name string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		httpx.Error(w, http.StatusBadRequest, "expected {\"name\":\"...\"}")
		return
	}
	d, err := h.Reg.Rename(id, body.Name)
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, err.Error())
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"success": true, "device": d})
}

func hasSuffix(s, suf string) bool { return len(s) >= len(suf) && s[len(s)-len(suf):] == suf }
