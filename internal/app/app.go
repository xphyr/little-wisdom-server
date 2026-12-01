// Package app wires the server together from a configuration. It is used by
// the main command and by end-to-end tests.
package app

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"little-wisdom-server/internal/admin"
	"little-wisdom-server/internal/auth"
	"little-wisdom-server/internal/config"
	"little-wisdom-server/internal/devices"
	"little-wisdom-server/internal/httpx"
	"little-wisdom-server/internal/mcp"
	"little-wisdom-server/internal/ota"
	"little-wisdom-server/internal/provider"
	"little-wisdom-server/internal/session"
	"little-wisdom-server/internal/store"
	"little-wisdom-server/internal/vision"
)

// Providers are the speech and language back ends.
type Providers struct {
	ASR    provider.ASR
	LLM    provider.LLM
	TTS    provider.TTS
	VAD    provider.VADFactory
	Vision provider.VisionModel // nil disables the vision endpoint
}

// BuildProviders constructs the providers named in the configuration.
func BuildProviders(cfg *config.Config, log *slog.Logger) (*Providers, error) {
	deps := provider.Deps{HTTPClient: provider.DefaultHTTPClient(), Logger: log}
	var p Providers
	var err error
	if p.ASR, err = provider.NewASR(cfg.ASR, deps); err != nil {
		return nil, fmt.Errorf("asr: %w", err)
	}
	if p.LLM, err = provider.NewLLM(cfg.LLM, deps); err != nil {
		return nil, fmt.Errorf("llm: %w", err)
	}
	if p.TTS, err = provider.NewTTS(cfg.TTS, deps); err != nil {
		return nil, fmt.Errorf("tts: %w", err)
	}
	if p.VAD, err = provider.NewVAD(cfg.VAD, deps); err != nil {
		return nil, fmt.Errorf("vad: %w", err)
	}
	if cfg.Vision != nil {
		m, err := provider.NewLLM(*cfg.Vision, deps)
		if err != nil {
			return nil, fmt.Errorf("vision: %w", err)
		}
		vm, ok := m.(provider.VisionModel)
		if !ok {
			return nil, fmt.Errorf("vision: provider type %q does not support images", cfg.Vision.Type)
		}
		p.Vision = vm
	}
	return &p, nil
}

// App is a running server's components.
type App struct {
	Config   *config.Config
	Log      *slog.Logger
	Keys     *auth.Keys
	Registry *devices.Registry
	Sessions *session.Server
	History  *session.History
	MCP      *mcp.Manager

	// Device serves OTA, WebSocket, vision and firmware.
	Device http.Handler
	// Admin serves the operator API and page.
	Admin http.Handler
	// AdminTokenCreated is true if this start generated the admin token.
	AdminTokenCreated bool
}

// New builds the application. Start external MCP servers with StartMCP.
func New(cfg *config.Config, prov *Providers, log *slog.Logger, version string) (*App, error) {
	if err := os.MkdirAll(cfg.DataDir, 0o700); err != nil {
		return nil, err
	}
	keys, created, err := auth.LoadOrCreate(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return nil, err
	}
	loc := time.Local
	if cfg.Devices.Timezone != "" {
		if loc, err = time.LoadLocation(cfg.Devices.Timezone); err != nil {
			return nil, err
		}
	}
	allow := map[string]bool{}
	for _, m := range cfg.Devices.Allow {
		id, err := store.NormalizeDeviceID(m)
		if err != nil {
			return nil, fmt.Errorf("devices.allow: %q is not a MAC address", m)
		}
		allow[id] = true
	}
	if cfg.Devices.AutoApprove {
		log.Warn("devices.auto_approve is on: any device that checks in will be admitted")
	}
	reg := &devices.Registry{
		Store: st, Keys: keys, Log: log, CodeTTL: cfg.Devices.ActivationCodeTTL.Duration,
		AutoApprove: cfg.Devices.AutoApprove, Allow: allow,
	}

	a := &App{Config: cfg, Log: log, Keys: keys, Registry: reg, AdminTokenCreated: created}
	if len(cfg.MCP) > 0 {
		a.MCP = mcp.NewManager(cfg.MCP, mcp.ClientInfo{Name: "little-wisdom-server", Version: version}, log.With("component", "mcp"))
	}
	a.History = session.NewHistory(cfg.Session.HistoryTurns, cfg.Session.HistoryTTL.Duration)
	sdeps := session.Deps{
		Config: cfg, Registry: reg, ASR: prov.ASR, LLM: prov.LLM, TTS: prov.TTS, VAD: prov.VAD,
		History: a.History, Location: loc, Log: log, Version: version, VisionEnabled: prov.Vision != nil,
	}
	if a.MCP != nil {
		sdeps.External = a.MCP
	}
	a.Sessions = session.NewServer(sdeps)

	mux := http.NewServeMux()
	(&ota.Handler{
		Reg: reg, Log: log, PublicURL: cfg.Server.PublicURL, WSPath: cfg.Server.WebSocketPath,
		FirmwarePath: cfg.Server.FirmwarePath, FirmwareDir: cfg.Firmware.Dir, Location: loc,
		TrustProxy: cfg.Server.TrustProxy, Limiter: httpx.NewLimiter(30, 10),
	}).Register(mux, cfg.Server.OTAPath)
	ws := strings.TrimSuffix(cfg.Server.WebSocketPath, "/")
	mux.Handle(ws, a.Sessions)
	mux.Handle(ws+"/", a.Sessions)
	if prov.Vision != nil {
		mux.Handle(cfg.Server.VisionPath, &vision.Handler{
			Reg: reg, Model: prov.Vision, Log: log, Limiter: httpx.NewLimiter(10, 5), TrustProxy: cfg.Server.TrustProxy,
		})
	}
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { fmt.Fprintln(w, "ok") })
	a.Device = httpx.Recover(log, httpx.SecurityHeaders(mux))

	ah := &admin.Handler{
		Reg: reg, Keys: keys, Sessions: a.Sessions, MCP: a.MCP, History: a.History, Log: log,
		Version: version, Started: time.Now(), AuthLimiter: httpx.NewLimiter(10, 5), TrustProxy: cfg.Server.TrustProxy,
	}
	a.Admin = httpx.Recover(log, httpx.SecurityHeaders(ah.Routes()))
	return a, nil
}

// StartMCP connects external MCP servers in the background.
func (a *App) StartMCP(ctx context.Context) {
	if a.MCP != nil {
		a.MCP.Start(ctx)
	}
}

// Shutdown closes sessions and external MCP servers.
func (a *App) Shutdown(ctx context.Context) {
	a.Sessions.Shutdown(ctx)
	if a.MCP != nil {
		_ = a.MCP.Close()
	}
}
