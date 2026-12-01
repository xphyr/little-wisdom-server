// Package tools collects the functions the language model may call during a
// turn: server built-ins, the device's own MCP tools, and tools from external
// MCP servers. It handles name sanitising (LLM APIs restrict function names)
// and maps names back to the original tool.
package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"little-wisdom-server/internal/provider"
)

// Tool is something the model can call.
type Tool struct {
	// Name is the original name (e.g. "self.audio_speaker.set_volume").
	Name        string
	Description string
	Schema      json.RawMessage
	// Source is a short label for logs: "builtin", "device", or the
	// external MCP server's name.
	Source string
	// Call runs the tool. The returned text goes back to the model. An error
	// is reported to the model as a failed tool call.
	Call func(ctx context.Context, args json.RawMessage) (string, error)
}

// Set is an immutable-after-build collection of tools with LLM-safe names.
type Set struct {
	order  []string
	byName map[string]Tool // keyed by LLM-facing name
}

// MaxNameLen is the longest function name accepted by common LLM APIs.
const MaxNameLen = 64

var invalidChars = regexp.MustCompile(`[^a-zA-Z0-9_-]`)

// SafeName converts a tool name to one accepted by LLM function-calling
// APIs (^[a-zA-Z0-9_-]{1,64}$).
func SafeName(name string) string {
	s := invalidChars.ReplaceAllString(name, "_")
	if s == "" {
		s = "tool"
	}
	if len(s) > MaxNameLen {
		s = s[:MaxNameLen]
	}
	return s
}

// NewSet builds a set from groups of tools. Earlier groups win name
// collisions; later duplicates get a numeric suffix.
func NewSet(groups ...[]Tool) *Set {
	s := &Set{byName: map[string]Tool{}}
	for _, g := range groups {
		for _, t := range g {
			s.add(t)
		}
	}
	return s
}

func (s *Set) add(t Tool) {
	base := SafeName(t.Name)
	name := base
	for i := 2; ; i++ {
		if _, taken := s.byName[name]; !taken {
			break
		}
		suffix := fmt.Sprintf("_%d", i)
		if len(base)+len(suffix) > MaxNameLen {
			name = base[:MaxNameLen-len(suffix)] + suffix
		} else {
			name = base + suffix
		}
	}
	s.byName[name] = t
	s.order = append(s.order, name)
}

// Len returns the number of tools.
func (s *Set) Len() int {
	if s == nil {
		return 0
	}
	return len(s.order)
}

// Defs returns the tool definitions to send to the model.
func (s *Set) Defs() []provider.ToolDef {
	if s == nil {
		return nil
	}
	out := make([]provider.ToolDef, 0, len(s.order))
	for _, n := range s.order {
		t := s.byName[n]
		out = append(out, provider.ToolDef{
			Name:        n,
			Description: t.Description,
			Parameters:  t.Schema,
		})
	}
	return out
}

// Lookup returns the tool for an LLM-facing name.
func (s *Set) Lookup(name string) (Tool, bool) {
	if s == nil {
		return Tool{}, false
	}
	t, ok := s.byName[name]
	return t, ok
}

// Names returns the LLM-facing names, sorted, for logging.
func (s *Set) Names() []string {
	if s == nil {
		return nil
	}
	out := append([]string(nil), s.order...)
	sort.Strings(out)
	return out
}

// MaxResultLen bounds tool output fed back to the model.
const MaxResultLen = 16 << 10

// Truncate shortens tool output to MaxResultLen bytes on a rune boundary.
func Truncate(s string) string {
	if len(s) <= MaxResultLen {
		return s
	}
	cut := MaxResultLen
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "\n[output truncated]"
}

func utf8RuneStart(b byte) bool { return b&0xC0 != 0x80 }

// Describe formats a one-line list of tool names for logs.
func (s *Set) Describe() string {
	return strings.Join(s.Names(), ", ")
}
