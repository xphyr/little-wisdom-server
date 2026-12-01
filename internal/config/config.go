// Package config loads and validates the server configuration.
//
// The file is JSON, with two conveniences: // and /* */ comments are allowed,
// and "${VAR}" inside any string value is replaced with the environment
// variable VAR (so API keys can come from the environment or a Kubernetes
// Secret instead of the file). Substitution happens after parsing, on string
// values only, so a variable's contents can never change the JSON structure.
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"little-wisdom-server/internal/mcp"
	"little-wisdom-server/internal/provider"
)

// Config is the whole configuration file.
type Config struct {
	Server   Server             `json:"server"`
	Admin    Admin              `json:"admin"`
	DataDir  string             `json:"data_dir"`
	Log      Log                `json:"log"`
	Devices  Devices            `json:"devices"`
	Session  Session            `json:"session"`
	Agent    Agent              `json:"agent"`
	LLM      provider.Config    `json:"llm"`
	ASR      provider.Config    `json:"asr"`
	TTS      provider.Config    `json:"tts"`
	VAD      provider.Config    `json:"vad"`
	Vision   *provider.Config   `json:"vision,omitempty"` // an LLM config with image support; omit to disable
	MCP      []mcp.ServerConfig `json:"mcp_servers"`
	Firmware Firmware           `json:"firmware"`
}

// Server is the device-facing listener: OTA, WebSocket, vision, firmware.
type Server struct {
	Listen string `json:"listen"`
	// PublicURL is how devices reach this server, e.g.
	// "http://192.168.1.10:8000" or "https://voice.example.com". It is used to
	// build the WebSocket, vision and firmware URLs sent to devices, so it
	// must not be localhost. Required.
	PublicURL     string `json:"public_url"`
	OTAPath       string `json:"ota_path"`
	WebSocketPath string `json:"websocket_path"`
	VisionPath    string `json:"vision_path"`
	FirmwarePath  string `json:"firmware_path"`
	TLSCert       string `json:"tls_cert"`
	TLSKey        string `json:"tls_key"`
	// AllowedOrigins lists browser origins allowed to open device
	// WebSockets. Empty means browsers are refused (devices send no Origin).
	AllowedOrigins []string `json:"allowed_origins"`
	// TrustProxy makes rate limiting use X-Forwarded-For. Only enable it
	// behind a reverse proxy that sets the header.
	TrustProxy bool `json:"trust_proxy"`
}

// Admin is the operator API and web page. It should not be exposed to the
// internet; by default it listens on loopback only.
type Admin struct {
	Listen string `json:"listen"` // "" disables the admin listener
}

// Log controls logging.
type Log struct {
	Level  string `json:"level"`  // debug, info, warn, error
	Format string `json:"format"` // text or json
	// Transcripts logs what users said and the assistant's replies. Off by
	// default because transcripts are personal data.
	Transcripts bool `json:"transcripts"`
}

// Devices controls provisioning and admission.
type Devices struct {
	// Timezone (IANA name) reported to devices; daylight saving is applied
	// at the time of each check-in. Default: the server's local zone.
	Timezone string `json:"timezone"`
	// AutoApprove admits every new device without an activation code. Only
	// for isolated test networks.
	AutoApprove bool `json:"auto_approve"`
	// Allow pre-approves devices by MAC address.
	Allow []string `json:"allow"`
	// ActivationCodeTTL is how long a displayed activation code is valid.
	ActivationCodeTTL Duration `json:"activation_code_ttl"`
	MaxSessions       int      `json:"max_sessions"`
	VisionTokenTTL    Duration `json:"vision_token_ttl"`
}

// Session controls conversation behaviour.
type Session struct {
	// IdleTimeout closes a session after this long with no speech and no
	// reply in progress. The firmware leaves closing to the server.
	IdleTimeout Duration `json:"idle_timeout"`
	// MaxUtterance forces the end of an utterance that runs this long.
	MaxUtterance Duration `json:"max_utterance"`
	// HelloTimeout closes connections that don't send hello in time.
	HelloTimeout Duration `json:"hello_timeout"`
	// DownlinkSampleRate is the Opus rate sent to devices (24000 for
	// current firmware).
	DownlinkSampleRate int `json:"downlink_sample_rate"`
	// OpusBitrate for downlink audio, bits per second.
	OpusBitrate int `json:"opus_bitrate"`
	// WakeWords are wake phrases (as sent in listen/detect). A detect with
	// one of these just starts listening (optionally after WakeReply).
	WakeWords []string `json:"wake_words"`
	// WakeReply, if set, is spoken after a wake word.
	WakeReply string `json:"wake_reply"`
	// Cues maps non-wake-word detect texts sent by the firmware to an
	// instruction for the model. Coglet sends a cue when a reminder fires
	// or a dance ends, and expects the server to speak first. Detect texts
	// that are neither wake words nor cues are treated as cues verbatim.
	Cues map[string]string `json:"cues"`
	// HistoryTurns is how many past exchanges are kept per device, and
	// HistoryTTL how long they are kept after the last one.
	HistoryTurns int      `json:"history_turns"`
	HistoryTTL   Duration `json:"history_ttl"`
	// MaxToolRounds bounds model→tool→model loops in one turn.
	MaxToolRounds int `json:"max_tool_rounds"`
	// ToolTimeout bounds each tool call.
	ToolTimeout Duration `json:"tool_timeout"`
	// DeviceTools lets the model use the device's MCP tools.
	DeviceTools *bool `json:"device_tools"`
}

// Agent is the assistant's persona.
type Agent struct {
	Name         string `json:"name"`
	SystemPrompt string `json:"system_prompt"`
	Language     string `json:"language"` // BCP-47
	Voice        string `json:"voice"`    // passed to TTS; "" = provider default
}

// Firmware serves OTA updates. Images are found at
// <dir>/<board-type>/<version>.bin; the highest version for the device's
// board is offered. Leave Dir empty to disable.
type Firmware struct {
	Dir string `json:"dir"`
}

// Duration is a time.Duration that reads "30s"-style strings from JSON.
type Duration struct{ time.Duration }

func (d *Duration) UnmarshalJSON(b []byte) error {
	var s string
	if err := json.Unmarshal(b, &s); err != nil {
		var n float64
		if err2 := json.Unmarshal(b, &n); err2 != nil {
			return fmt.Errorf("duration must be a string like \"30s\"")
		}
		d.Duration = time.Duration(n * float64(time.Second))
		return nil
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

func (d Duration) MarshalJSON() ([]byte, error) { return json.Marshal(d.String()) }

// DefaultSystemPrompt is used when agent.system_prompt is empty.
const DefaultSystemPrompt = `You are {name}, a small, friendly desktop robot companion with a voice.
Everything you say is spoken aloud through a small speaker, so:
- Reply in short, natural spoken sentences: usually one to three.
- Never use Markdown, lists, code, URLs or emoji in the middle of a reply.
- Begin every reply with exactly one emoji that matches your mood (for example 😊 😂 😢 😮 🤔 😎 😴); it sets your facial expression and is not spoken.
- If you don't know something, say so briefly.
You can move and act using your tools. Use them when the user asks, and don't describe the tool call, just do it and respond naturally.
When the user says goodbye or clearly wants to stop talking, say a short goodbye and call the end_conversation tool.`

// Load reads, expands and validates a configuration file.
func Load(path string) (*Config, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return Parse(raw, os.LookupEnv)
}

// Parse decodes configuration bytes. lookup resolves ${VAR} references.
func Parse(raw []byte, lookup func(string) (string, bool)) (*Config, error) {
	stripped, err := StripComments(raw)
	if err != nil {
		return nil, err
	}
	var tree any
	if err := json.Unmarshal(stripped, &tree); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	var missing []string
	tree = expand(tree, lookup, &missing)
	if len(missing) > 0 {
		return nil, fmt.Errorf("config: environment variables not set: %s", strings.Join(dedupe(missing), ", "))
	}
	expanded, err := json.Marshal(tree)
	if err != nil {
		return nil, err
	}
	cfg := Defaults()
	dec := json.NewDecoder(strings.NewReader(string(expanded)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(cfg); err != nil {
		return nil, fmt.Errorf("config: %w", err)
	}
	cfg.applyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return cfg, nil
}

// Defaults returns a configuration with every default filled in.
func Defaults() *Config {
	c := &Config{}
	c.applyDefaults()
	return c
}

func (c *Config) applyDefaults() {
	def := func(s *string, v string) {
		if *s == "" {
			*s = v
		}
	}
	defD := func(d *Duration, v time.Duration) {
		if d.Duration == 0 {
			d.Duration = v
		}
	}
	defI := func(i *int, v int) {
		if *i == 0 {
			*i = v
		}
	}
	def(&c.Server.Listen, ":8000")
	def(&c.Server.OTAPath, "/xiaozhi/ota/")
	def(&c.Server.WebSocketPath, "/xiaozhi/v1/")
	def(&c.Server.VisionPath, "/xiaozhi/vision")
	def(&c.Server.FirmwarePath, "/firmware/")
	def(&c.DataDir, "./data")
	def(&c.Log.Level, "info")
	def(&c.Log.Format, "text")
	defD(&c.Devices.ActivationCodeTTL, 10*time.Minute)
	defD(&c.Devices.VisionTokenTTL, 24*time.Hour)
	defI(&c.Devices.MaxSessions, 16)
	defD(&c.Session.IdleTimeout, 30*time.Second)
	defD(&c.Session.MaxUtterance, 30*time.Second)
	defD(&c.Session.HelloTimeout, 10*time.Second)
	defI(&c.Session.DownlinkSampleRate, 24000)
	defI(&c.Session.OpusBitrate, 32000)
	defI(&c.Session.HistoryTurns, 10)
	defD(&c.Session.HistoryTTL, 30*time.Minute)
	defI(&c.Session.MaxToolRounds, 5)
	defD(&c.Session.ToolTimeout, 20*time.Second)
	if c.Session.DeviceTools == nil {
		t := true
		c.Session.DeviceTools = &t
	}
	if c.Session.WakeWords == nil {
		c.Session.WakeWords = []string{"hello coglet", "hello esp", "hi esp", "你好小智"}
	}
	if c.Session.Cues == nil {
		c.Session.Cues = map[string]string{
			"（有提醒到点了）": "A reminder you set for the user is due now. Call the reminder last_due tool to get its text, then tell the user about it in one or two short sentences.",
			"（跳完舞了）":   "You just finished dancing for the user. Say something short and cheerful about it.",
		}
	}
	def(&c.Agent.Name, "Coglet")
	def(&c.Agent.Language, "en-US")
	if c.VAD.Type == "" {
		c.VAD = provider.Config{Type: "energy", Options: json.RawMessage(`{"type":"energy"}`)}
	}
}

var pathRe = regexp.MustCompile(`^/[A-Za-z0-9._~/-]*$`)

// Validate checks the configuration for errors.
func (c *Config) Validate() error {
	var errs []error
	bad := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }

	if c.Server.PublicURL == "" {
		bad("server.public_url is required (the address devices use to reach this server)")
	} else if u, err := url.Parse(c.Server.PublicURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		bad("server.public_url must be an absolute http:// or https:// URL")
	} else if h := u.Hostname(); h == "localhost" || h == "127.0.0.1" || h == "::1" {
		bad("server.public_url must be reachable from devices, not %s", h)
	}
	for name, p := range map[string]string{
		"server.ota_path": c.Server.OTAPath, "server.websocket_path": c.Server.WebSocketPath,
		"server.vision_path": c.Server.VisionPath, "server.firmware_path": c.Server.FirmwarePath,
	} {
		if !pathRe.MatchString(p) || strings.Contains(p, "..") {
			bad("%s %q must be an absolute URL path", name, p)
		}
	}
	if (c.Server.TLSCert == "") != (c.Server.TLSKey == "") {
		bad("server.tls_cert and server.tls_key must be set together")
	}
	if c.Devices.Timezone != "" {
		if _, err := time.LoadLocation(c.Devices.Timezone); err != nil {
			bad("devices.timezone: %v", err)
		}
	}
	if c.Devices.MaxSessions < 1 {
		bad("devices.max_sessions must be at least 1")
	}
	switch c.Session.DownlinkSampleRate {
	case 8000, 12000, 16000, 24000, 48000:
	default:
		bad("session.downlink_sample_rate must be an Opus rate (8000, 12000, 16000, 24000, 48000)")
	}
	if c.LLM.Type == "" {
		bad("llm.type is required")
	}
	if c.ASR.Type == "" {
		bad("asr.type is required")
	}
	if c.TTS.Type == "" {
		bad("tts.type is required")
	}
	names := map[string]bool{}
	for i, m := range c.MCP {
		if err := m.Validate(); err != nil {
			bad("mcp_servers[%d]: %v", i, err)
		}
		if names[m.Name] {
			bad("mcp_servers: duplicate name %q", m.Name)
		}
		names[m.Name] = true
	}
	if c.Log.Level != "" {
		switch strings.ToLower(c.Log.Level) {
		case "debug", "info", "warn", "error":
		default:
			bad("log.level must be debug, info, warn or error")
		}
	}
	if c.Log.Format != "text" && c.Log.Format != "json" {
		bad("log.format must be text or json")
	}
	return errors.Join(errs...)
}

// ---------------------------------------------------------------- helpers

var envRef = regexp.MustCompile(`\$\{([A-Za-z_][A-Za-z0-9_]*)\}`)

func expand(v any, lookup func(string) (string, bool), missing *[]string) any {
	switch t := v.(type) {
	case string:
		return envRef.ReplaceAllStringFunc(t, func(m string) string {
			name := m[2 : len(m)-1]
			val, ok := lookup(name)
			if !ok {
				*missing = append(*missing, name)
			}
			return val
		})
	case map[string]any:
		for k, e := range t {
			t[k] = expand(e, lookup, missing)
		}
	case []any:
		for i, e := range t {
			t[i] = expand(e, lookup, missing)
		}
	}
	return v
}

func dedupe(s []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range s {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// StripComments removes // line comments and /* */ block comments that are
// outside JSON strings.
func StripComments(b []byte) ([]byte, error) {
	out := make([]byte, 0, len(b))
	inStr, esc := false, false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inStr {
			out = append(out, c)
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out = append(out, c)
			continue
		}
		if c == '/' && i+1 < len(b) {
			switch b[i+1] {
			case '/':
				for i < len(b) && b[i] != '\n' {
					i++
				}
				if i < len(b) {
					out = append(out, '\n')
				}
				continue
			case '*':
				end := strings.Index(string(b[i+2:]), "*/")
				if end < 0 {
					return nil, errors.New("config: unterminated /* comment")
				}
				// keep newlines so JSON error line numbers stay right
				for _, cc := range b[i : i+2+end+2] {
					if cc == '\n' {
						out = append(out, '\n')
					}
				}
				i += 2 + end + 1
				continue
			}
		}
		out = append(out, c)
	}
	return out, nil
}
