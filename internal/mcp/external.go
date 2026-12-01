package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"regexp"
	"slices"
	"sync"
	"time"

	"little-wisdom-server/internal/tools"
)

// ServerConfig configures one external MCP server.
type ServerConfig struct {
	Name           string            `json:"name"`      // [a-zA-Z0-9_-]{1,32}; tool-name prefix
	Transport      string            `json:"transport"` // "stdio" | "http"
	Command        string            `json:"command,omitempty"`
	Args           []string          `json:"args,omitempty"`
	Env            map[string]string `json:"env,omitempty"`
	Dir            string            `json:"dir,omitempty"`
	URL            string            `json:"url,omitempty"`
	Headers        map[string]string `json:"headers,omitempty"`
	AllowedTools   []string          `json:"allowed_tools,omitempty"` // empty = all
	TimeoutSeconds int               `json:"timeout_seconds,omitempty"`
	Disabled       bool              `json:"disabled,omitempty"`
}

var serverNameRE = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,32}$`)

// Validate checks the configuration.
func (c ServerConfig) Validate() error {
	if !serverNameRE.MatchString(c.Name) {
		return fmt.Errorf("mcp server name %q must match [a-zA-Z0-9_-]{1,32}", c.Name)
	}
	if c.TimeoutSeconds < 0 {
		return fmt.Errorf("mcp server %s: timeout_seconds must not be negative", c.Name)
	}
	switch c.Transport {
	case "stdio":
		if c.Command == "" {
			return fmt.Errorf("mcp server %s: stdio transport needs a command", c.Name)
		}
		if c.URL != "" || len(c.Headers) > 0 {
			return fmt.Errorf("mcp server %s: url/headers are only valid for the http transport", c.Name)
		}
	case "http":
		u, err := url.Parse(c.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
			return fmt.Errorf("mcp server %s: http transport needs an absolute http(s) url", c.Name)
		}
		if c.Command != "" || len(c.Args) > 0 || len(c.Env) > 0 {
			return fmt.Errorf("mcp server %s: command/args/env are only valid for the stdio transport", c.Name)
		}
		for k := range c.Headers {
			if k == "" {
				return fmt.Errorf("mcp server %s: empty header name", c.Name)
			}
		}
	default:
		return fmt.Errorf("mcp server %s: transport must be \"stdio\" or \"http\", got %q", c.Name, c.Transport)
	}
	return nil
}

func (c ServerConfig) timeout() time.Duration {
	if c.TimeoutSeconds <= 0 {
		return DefaultCallTimeout
	}
	return time.Duration(c.TimeoutSeconds) * time.Second
}

// ServerStatus reports one server's state for the admin API.
type ServerStatus struct {
	Name      string `json:"name"`
	Transport string `json:"transport"`
	Disabled  bool   `json:"disabled"`
	Connected bool   `json:"connected"`
	Tools     int    `json:"tools"`
	LastError string `json:"last_error,omitempty"`
}

type extServer struct {
	cfg ServerConfig

	mu      sync.Mutex
	client  *Client
	tools   []Tool
	lastErr string
}

// Manager connects to the configured external MCP servers and exposes their
// tools. It is safe for concurrent use.
type Manager struct {
	info    ClientInfo
	logger  *slog.Logger
	servers []*extServer

	// Reconnect backoff bounds; fields so tests can shorten them.
	minBackoff, maxBackoff time.Duration

	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewManager builds a manager. Invalid or duplicate entries are logged and
// skipped (config loading should already have validated them).
func NewManager(cfgs []ServerConfig, info ClientInfo, logger *slog.Logger) *Manager {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	m := &Manager{info: info, logger: logger, minBackoff: time.Second, maxBackoff: time.Minute}
	seen := map[string]bool{}
	for _, c := range cfgs {
		if err := c.Validate(); err != nil {
			logger.Error("skipping mcp server", "err", err)
			continue
		}
		if seen[c.Name] {
			logger.Error("skipping duplicate mcp server", "name", c.Name)
			continue
		}
		seen[c.Name] = true
		m.servers = append(m.servers, &extServer{cfg: c})
	}
	return m
}

// Start connects to all enabled servers in the background. Failures are
// logged and retried with backoff.
func (m *Manager) Start(ctx context.Context) {
	ctx, m.cancel = context.WithCancel(ctx)
	for _, s := range m.servers {
		if s.cfg.Disabled {
			continue
		}
		m.wg.Add(1)
		go m.run(ctx, s)
	}
}

func (m *Manager) run(ctx context.Context, s *extServer) {
	defer m.wg.Done()
	log := m.logger.With("mcp_server", s.cfg.Name)
	backoff := m.minBackoff
	for {
		connCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		client, toolList, err := m.connect(connCtx, s.cfg)
		cancel()
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			s.mu.Lock()
			s.lastErr = err.Error()
			s.mu.Unlock()
			log.Warn("mcp server connect failed", "err", err, "retry_in", backoff)
			select {
			case <-ctx.Done():
				return
			case <-time.After(backoff):
			}
			backoff = min(backoff*2, m.maxBackoff)
			continue
		}
		backoff = m.minBackoff
		s.mu.Lock()
		s.client, s.tools, s.lastErr = client, toolList, ""
		s.mu.Unlock()
		log.Info("mcp server connected", "tools", len(toolList))

		select {
		case <-ctx.Done():
			s.disconnect("")
			return
		case <-client.Done():
			s.disconnect("connection lost")
			log.Warn("mcp server disconnected; reconnecting")
		}
	}
}

func (s *extServer) disconnect(reason string) {
	s.mu.Lock()
	c := s.client
	s.client, s.tools = nil, nil
	if reason != "" {
		s.lastErr = reason
	}
	s.mu.Unlock()
	if c != nil {
		_ = c.Close()
	}
}

func (m *Manager) connect(ctx context.Context, cfg ServerConfig) (*Client, []Tool, error) {
	var t Transport
	switch cfg.Transport {
	case "stdio":
		st, err := NewStdioTransport(StdioConfig{Command: cfg.Command, Args: cfg.Args, Env: cfg.Env, Dir: cfg.Dir},
			m.logger.With("mcp_server", cfg.Name))
		if err != nil {
			return nil, nil, err
		}
		t = st
	case "http":
		t = NewHTTPTransport(HTTPConfig{URL: cfg.URL, Headers: cfg.Headers})
	default:
		return nil, nil, fmt.Errorf("unknown transport %q", cfg.Transport)
	}
	c := NewClient(t, m.logger.With("mcp_server", cfg.Name))
	if _, err := c.Initialize(ctx, m.info); err != nil {
		_ = c.Close()
		return nil, nil, err
	}
	list, err := c.ListTools(ctx)
	if err != nil {
		_ = c.Close()
		return nil, nil, err
	}
	if len(cfg.AllowedTools) > 0 {
		list = slices.DeleteFunc(list, func(t Tool) bool { return !slices.Contains(cfg.AllowedTools, t.Name) })
	}
	return c, list, nil
}

// Tools returns a snapshot of the tools of all connected servers. Each tool
// is named "<server>__<tool>".
func (m *Manager) Tools() []tools.Tool {
	var out []tools.Tool
	for _, s := range m.servers {
		s.mu.Lock()
		list := s.tools
		connected := s.client != nil
		s.mu.Unlock()
		if !connected {
			continue
		}
		for _, t := range list {
			out = append(out, tools.Tool{
				Name:        s.cfg.Name + "__" + t.Name,
				Description: t.Description,
				Schema:      NormalizeSchema(t.InputSchema),
				Source:      s.cfg.Name,
				Call:        s.caller(t.Name),
			})
		}
	}
	return out
}

func (s *extServer) caller(name string) func(context.Context, json.RawMessage) (string, error) {
	return func(ctx context.Context, args json.RawMessage) (string, error) {
		s.mu.Lock()
		c := s.client
		s.mu.Unlock()
		if c == nil {
			return "", fmt.Errorf("mcp server %s is not connected", s.cfg.Name)
		}
		ctx, cancel := context.WithTimeout(ctx, s.cfg.timeout())
		defer cancel()
		res, err := c.CallTool(ctx, name, args)
		if err != nil {
			return "", err
		}
		text := tools.Truncate(res.Text())
		if res.IsError {
			if text == "" {
				text = "tool reported an error"
			}
			return "", errors.New(text)
		}
		return text, nil
	}
}

// Status reports the state of every configured server.
func (m *Manager) Status() []ServerStatus {
	out := make([]ServerStatus, 0, len(m.servers))
	for _, s := range m.servers {
		s.mu.Lock()
		out = append(out, ServerStatus{
			Name:      s.cfg.Name,
			Transport: s.cfg.Transport,
			Disabled:  s.cfg.Disabled,
			Connected: s.client != nil,
			Tools:     len(s.tools),
			LastError: s.lastErr,
		})
		s.mu.Unlock()
	}
	return out
}

// Close disconnects all servers and stops reconnecting.
func (m *Manager) Close() error {
	if m.cancel != nil {
		m.cancel()
	}
	m.wg.Wait()
	for _, s := range m.servers {
		s.disconnect("")
	}
	return nil
}
