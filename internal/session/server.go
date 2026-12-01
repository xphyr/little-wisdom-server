// Package session implements the device WebSocket session: handshake,
// message routing, speech recognition, the LLM/tool/TTS turn pipeline and
// paced audio playback.
package session

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"little-wisdom-server/internal/auth"
	"little-wisdom-server/internal/config"
	"little-wisdom-server/internal/devices"
	"little-wisdom-server/internal/mcp"
	"little-wisdom-server/internal/protocol"
	"little-wisdom-server/internal/provider"
	"little-wisdom-server/internal/tools"
)

// Deps are the shared services a session uses.
type Deps struct {
	Config   *config.Config
	Registry *devices.Registry
	ASR      provider.ASR
	LLM      provider.LLM
	TTS      provider.TTS
	VAD      provider.VADFactory
	// External is the set of tools from external MCP servers (may be nil).
	External interface{ Tools() []tools.Tool }
	History  *History
	Location *time.Location
	Log      *slog.Logger
	Version  string
	// VisionEnabled advertises the vision endpoint to camera devices.
	VisionEnabled bool
}

// Server accepts device WebSocket connections.
type Server struct {
	d       Deps
	mu      sync.Mutex
	byDev   map[string]*Session
	closing bool
	wg      sync.WaitGroup
}

// NewServer returns a session server.
func NewServer(d Deps) *Server {
	return &Server{d: d, byDev: map[string]*Session{}}
}

// Info describes an active session for the admin API.
type Info struct {
	Device    string    `json:"device"`
	SessionID string    `json:"session_id"`
	Since     time.Time `json:"since"`
	Mode      string    `json:"mode"`
	Remote    string    `json:"remote"`
}

// Sessions lists active sessions.
func (s *Server) Sessions() []Info {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Info, 0, len(s.byDev))
	for _, ss := range s.byDev {
		out = append(out, ss.info())
	}
	return out
}

// Kick closes a device's session, if any.
func (s *Server) Kick(device string) bool {
	s.mu.Lock()
	ss := s.byDev[device]
	s.mu.Unlock()
	if ss == nil {
		return false
	}
	ss.close(websocket.StatusNormalClosure, "closed by operator")
	return true
}

// Shutdown closes all sessions and waits for them to finish.
func (s *Server) Shutdown(ctx context.Context) {
	s.mu.Lock()
	s.closing = true
	list := make([]*Session, 0, len(s.byDev))
	for _, ss := range s.byDev {
		list = append(list, ss)
	}
	s.mu.Unlock()
	for _, ss := range list {
		ss.close(websocket.StatusGoingAway, "server shutting down")
	}
	done := make(chan struct{})
	go func() { s.wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// ServeHTTP authenticates and upgrades a device connection.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	cfg := s.d.Config
	log := s.d.Log.With("remote", r.RemoteAddr)

	// Browsers always send Origin; the firmware never does. Refuse browser
	// origins unless explicitly allowed, so a web page can't open sessions.
	var originHosts []string
	if o := r.Header.Get("Origin"); o != "" {
		allowed := false
		for _, a := range cfg.Server.AllowedOrigins {
			if strings.EqualFold(strings.TrimRight(a, "/"), strings.TrimRight(o, "/")) {
				allowed = true
				if u, err := url.Parse(a); err == nil {
					originHosts = append(originHosts, u.Host)
				}
			}
		}
		if !allowed {
			http.Error(w, "origin not allowed", http.StatusForbidden)
			return
		}
	}

	version := 1
	if v := r.Header.Get("Protocol-Version"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > 3 {
			http.Error(w, "unsupported Protocol-Version", http.StatusBadRequest)
			return
		}
		version = n
	}

	dev, err := s.d.Registry.Authenticate(
		auth.BearerToken(r.Header.Get("Authorization")),
		r.Header.Get("Device-Id"), r.Header.Get("Client-Id"))
	if err != nil {
		log.Warn("websocket auth failed", "device", sanitizeID(r.Header.Get("Device-Id")))
		w.Header().Set("WWW-Authenticate", `Bearer realm="device"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}

	s.mu.Lock()
	if s.closing {
		s.mu.Unlock()
		http.Error(w, "shutting down", http.StatusServiceUnavailable)
		return
	}
	old := s.byDev[dev.ID]
	if old == nil && len(s.byDev) >= cfg.Devices.MaxSessions {
		s.mu.Unlock()
		http.Error(w, "too many sessions", http.StatusServiceUnavailable)
		return
	}
	s.mu.Unlock()
	if old != nil {
		// One session per device: a reconnect replaces a stale one.
		old.close(websocket.StatusNormalClosure, "replaced by new connection")
		old.wait(2 * time.Second)
	}

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{OriginPatterns: originHosts})
	if err != nil {
		log.Warn("websocket accept failed", "err", err)
		return
	}
	conn.SetReadLimit(protocol.MaxTextFrame)

	ss := newSession(s, conn, dev, version, r.RemoteAddr)
	s.mu.Lock()
	if cur := s.byDev[dev.ID]; cur != nil {
		// Lost a race with another connection from the same device.
		s.mu.Unlock()
		conn.Close(websocket.StatusTryAgainLater, "duplicate session")
		return
	}
	s.byDev[dev.ID] = ss
	s.wg.Add(1)
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		if s.byDev[dev.ID] == ss {
			delete(s.byDev, dev.ID)
		}
		s.mu.Unlock()
		s.wg.Done()
	}()
	ss.run(r.Context())
}

func sanitizeID(s string) string {
	if len(s) > 32 {
		s = s[:32]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return '?'
		}
		return r
	}, s)
}

// builtinTools returns the server's own tools for one turn.
func builtinTools(t *turn) []tools.Tool {
	return []tools.Tool{{
		Name:        "end_conversation",
		Description: "End the conversation and put the device to sleep. Call this after saying goodbye, when the user says goodbye or asks you to stop listening.",
		Schema:      json.RawMessage(`{"type":"object","properties":{}}`),
		Source:      "builtin",
		Call: func(ctx context.Context, _ json.RawMessage) (string, error) {
			t.endSession.Store(true)
			return "The conversation will end after your reply. Don't call any more tools.", nil
		},
	}}
}

var errSessionClosed = errors.New("session closed")

// clientInfo identifies the server to device MCP.
func (s *Server) clientInfo() mcp.ClientInfo {
	return mcp.ClientInfo{Name: "little-wisdom-server", Version: s.d.Version}
}
