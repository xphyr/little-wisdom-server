package session

import (
	"sync"
	"time"

	"little-wisdom-server/internal/provider"
)

// History keeps recent exchanges per device in memory, so a conversation
// continues across the short sessions the device opens (it closes the
// socket between wakes). Nothing is written to disk.
type History struct {
	mu    sync.Mutex
	turns int
	ttl   time.Duration
	m     map[string]*deviceHistory
}

type deviceHistory struct {
	msgs    []provider.Message
	updated time.Time
}

// NewHistory keeps up to turns user/assistant pairs for ttl after the last.
func NewHistory(turns int, ttl time.Duration) *History {
	return &History{turns: turns, ttl: ttl, m: map[string]*deviceHistory{}}
}

// Get returns a copy of the device's recent messages.
func (h *History) Get(device string) []provider.Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.m[device]
	if d == nil {
		return nil
	}
	if time.Since(d.updated) > h.ttl {
		delete(h.m, device)
		return nil
	}
	return append([]provider.Message(nil), d.msgs...)
}

// Add appends one exchange.
func (h *History) Add(device, user, assistant string) {
	if h.turns <= 0 || (user == "" && assistant == "") {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.m[device]
	if d == nil || time.Since(d.updated) > h.ttl {
		d = &deviceHistory{}
		h.m[device] = d
	}
	if user == "" {
		user = "(no words; the device started this exchange)"
	}
	d.msgs = append(d.msgs,
		provider.Message{Role: provider.RoleUser, Content: user},
		provider.Message{Role: provider.RoleAssistant, Content: assistant})
	if over := len(d.msgs) - 2*h.turns; over > 0 {
		d.msgs = append([]provider.Message(nil), d.msgs[over:]...)
	}
	d.updated = time.Now()
	// Opportunistic cleanup of other expired entries.
	for k, v := range h.m {
		if time.Since(v.updated) > h.ttl {
			delete(h.m, k)
		}
	}
}

// Clear forgets a device's history.
func (h *History) Clear(device string) {
	h.mu.Lock()
	delete(h.m, device)
	h.mu.Unlock()
}
