// Package store persists device records in a single JSON file in the data
// directory. A home server has a handful of devices, so the whole set is
// held in memory and rewritten atomically (temp file + rename) on change.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

// Status of a device.
type Status string

const (
	StatusPending  Status = "pending"  // seen at OTA, waiting for approval
	StatusApproved Status = "approved" // may open sessions
	StatusRevoked  Status = "revoked"  // explicitly blocked
)

// Device is one known device.
type Device struct {
	ID       string `json:"id"`        // normalised MAC, aa:bb:cc:dd:ee:ff
	ClientID string `json:"client_id"` // firmware install UUID, bound at approval
	Name     string `json:"name,omitempty"`
	Status   Status `json:"status"`

	Board      string          `json:"board,omitempty"`
	AppVersion string          `json:"app_version,omitempty"`
	ChipModel  string          `json:"chip_model,omitempty"`
	Language   string          `json:"language,omitempty"`
	UserAgent  string          `json:"user_agent,omitempty"`
	Features   json.RawMessage `json:"features,omitempty"`

	FirstSeen  time.Time `json:"first_seen"`
	LastSeen   time.Time `json:"last_seen"`
	ApprovedAt time.Time `json:"approved_at,omitzero"`
	// TokenGen is mixed into the device's token. Incrementing it revokes
	// every token issued so far.
	TokenGen int `json:"token_gen"`

	// Pending activation. Code is what the device shows; Challenge is sent
	// so the firmware polls /activate.
	ActivationCode    string    `json:"activation_code,omitempty"`
	ActivationExpires time.Time `json:"activation_expires,omitzero"`
	Challenge         string    `json:"challenge,omitempty"`
	// PendingClientID is set when an approved device checks in with a
	// different client id (firmware re-flashed, or someone spoofing the
	// MAC). The device stays approved for its old client id until an
	// operator approves the new one with its activation code.
	PendingClientID string `json:"pending_client_id,omitempty"`
}

// Store is the device database.
type Store struct {
	path    string
	mu      sync.RWMutex
	devices map[string]*Device
}

// Open loads (or creates) the store at dir/devices.json.
func Open(dir string) (*Store, error) {
	s := &Store{path: filepath.Join(dir, "devices.json"), devices: map[string]*Device{}}
	b, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	var list []*Device
	if err := json.Unmarshal(b, &list); err != nil {
		return nil, fmt.Errorf("store: %s: %w", s.path, err)
	}
	for _, d := range list {
		id, err := NormalizeDeviceID(d.ID)
		if err != nil {
			continue
		}
		d.ID = id
		s.devices[id] = d
	}
	return s, nil
}

// Get returns a copy of a device.
func (s *Store) Get(id string) (Device, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	d, ok := s.devices[id]
	if !ok {
		return Device{}, false
	}
	return *d, true
}

// List returns copies of all devices, sorted by ID.
func (s *Store) List() []Device {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]Device, 0, len(s.devices))
	for _, d := range s.devices {
		out = append(out, *d)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Update applies fn to the device with id, creating it first if create is
// set, and persists the result. fn may return an error to abort.
func (s *Store) Update(id string, create bool, fn func(d *Device) error) (Device, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.devices[id]
	if !ok {
		if !create {
			return Device{}, ErrNotFound
		}
		d = &Device{ID: id, Status: StatusPending, FirstSeen: time.Now().UTC()}
	}
	cp := *d
	if err := fn(&cp); err != nil {
		return Device{}, err
	}
	s.devices[id] = &cp
	if err := s.saveLocked(); err != nil {
		if ok {
			s.devices[id] = d
		} else {
			delete(s.devices, id)
		}
		return Device{}, err
	}
	return cp, nil
}

// FindByCode returns the pending device showing activation code code.
func (s *Store) FindByCode(code string, now time.Time) (Device, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, d := range s.devices {
		if d.Status == StatusPending && d.ActivationCode != "" && d.ActivationCode == code && now.Before(d.ActivationExpires) {
			return *d, true
		}
	}
	return Device{}, false
}

// Delete forgets a device.
func (s *Store) Delete(id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.devices[id]
	if !ok {
		return ErrNotFound
	}
	delete(s.devices, id)
	if err := s.saveLocked(); err != nil {
		s.devices[id] = d
		return err
	}
	return nil
}

// ErrNotFound is returned for unknown devices.
var ErrNotFound = errors.New("device not found")

func (s *Store) saveLocked() error {
	list := make([]*Device, 0, len(s.devices))
	for _, d := range s.devices {
		list = append(list, d)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].ID < list[j].ID })
	b, err := json.MarshalIndent(list, "", "  ")
	if err != nil {
		return err
	}
	return WriteFileAtomic(s.path, b, 0o600)
}

// WriteFileAtomic writes data to a temp file in the same directory and
// renames it over path, so readers never see a partial file.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp) // no-op after a successful rename
	if err := f.Chmod(perm); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

var hexRe = regexp.MustCompile(`^[0-9a-f]{12}$`)

// NormalizeDeviceID accepts a MAC address with ':' or '-' separators (or
// none) in any case and returns it as lowercase aa:bb:cc:dd:ee:ff, the
// form the firmware sends. Anything else is rejected.
func NormalizeDeviceID(s string) (string, error) {
	h := strings.ToLower(strings.NewReplacer(":", "", "-", "").Replace(strings.TrimSpace(s)))
	if !hexRe.MatchString(h) {
		return "", fmt.Errorf("invalid device id")
	}
	var b strings.Builder
	for i := 0; i < 12; i += 2 {
		if i > 0 {
			b.WriteByte(':')
		}
		b.WriteString(h[i : i+2])
	}
	return b.String(), nil
}

var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// NormalizeClientID validates a firmware install UUID and lowercases it.
func NormalizeClientID(s string) (string, error) {
	s = strings.TrimSpace(s)
	if !uuidRe.MatchString(s) {
		return "", fmt.Errorf("invalid client id")
	}
	return strings.ToLower(s), nil
}
