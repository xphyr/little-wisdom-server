// Package auth issues and checks the server's credentials:
//
//   - Device tokens, sent to approved devices at OTA and presented as
//     "Authorization: Bearer" on the WebSocket upgrade. A token is an HMAC
//     over the device id, its bound client id and a generation counter, so
//     the server can re-send the same token on every check-in without
//     storing it, and revoke all of a device's tokens by bumping the counter.
//   - Vision tokens, which carry their own expiry.
//   - The admin token for the operator API.
//
// All secrets are generated with crypto/rand on first start and stored in
// the data directory with mode 0600. There are no default secrets.
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// Keys holds the server's secrets.
type Keys struct {
	signing []byte // HMAC key for device and vision tokens
	admin   string // admin API bearer token
}

const (
	signingFile = "signing.key"
	adminFile   = "admin.token"
)

// LoadOrCreate reads the keys from dir, creating any that are missing.
// created reports whether the admin token was newly generated (so the
// caller can tell the operator where to find it).
func LoadOrCreate(dir string) (k *Keys, created bool, err error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, false, err
	}
	k = &Keys{}
	k.signing, _, err = loadOrCreate(filepath.Join(dir, signingFile), 32, false)
	if err != nil {
		return nil, false, err
	}
	admin, created, err := loadOrCreate(filepath.Join(dir, adminFile), 32, true)
	if err != nil {
		return nil, false, err
	}
	k.admin = string(admin)
	return k, created, nil
}

func loadOrCreate(path string, n int, text bool) ([]byte, bool, error) {
	b, err := os.ReadFile(path)
	if err == nil {
		if fi, statErr := os.Stat(path); statErr == nil && fi.Mode().Perm()&0o077 != 0 {
			return nil, false, fmt.Errorf("%s is readable by other users (mode %v); run: chmod 600 %s", path, fi.Mode().Perm(), path)
		}
		if text {
			b = []byte(strings.TrimSpace(string(b)))
		}
		if len(b) < n/2 {
			return nil, false, fmt.Errorf("%s is too short to be a key", path)
		}
		return b, false, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	b = make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return nil, false, err
	}
	if text {
		b = []byte(base64.RawURLEncoding.EncodeToString(b))
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return nil, false, err
	}
	out := b
	if text {
		out = append(append([]byte(nil), b...), '\n')
	}
	if _, err := f.Write(out); err != nil {
		f.Close()
		return nil, false, err
	}
	return b, true, f.Close()
}

// AdminTokenPath is where the admin token is stored.
func AdminTokenPath(dir string) string { return filepath.Join(dir, adminFile) }

func (k *Keys) mac(parts ...string) []byte {
	h := hmac.New(sha256.New, k.signing)
	for _, p := range parts {
		var l [4]byte
		binary.BigEndian.PutUint32(l[:], uint32(len(p)))
		h.Write(l[:])
		h.Write([]byte(p))
	}
	return h.Sum(nil)
}

// DeviceToken returns the WebSocket token for a device.
func (k *Keys) DeviceToken(deviceID, clientID string, gen int) string {
	return "lw1." + base64.RawURLEncoding.EncodeToString(k.mac("device", deviceID, clientID, strconv.Itoa(gen)))
}

// CheckDeviceToken compares a presented token in constant time.
func (k *Keys) CheckDeviceToken(token, deviceID, clientID string, gen int) bool {
	want := k.DeviceToken(deviceID, clientID, gen)
	return subtle.ConstantTimeCompare([]byte(token), []byte(want)) == 1
}

// VisionToken returns a token for the vision endpoint, valid until exp.
// Format: v1.<device>.<unix-exp>.<mac>
func (k *Keys) VisionToken(deviceID string, gen int, exp time.Time) string {
	e := strconv.FormatInt(exp.Unix(), 10)
	sig := base64.RawURLEncoding.EncodeToString(k.mac("vision", deviceID, strconv.Itoa(gen), e))
	return "v1." + strings.ReplaceAll(deviceID, ":", "") + "." + e + "." + sig
}

// CheckVisionToken validates a vision token for deviceID at time now.
func (k *Keys) CheckVisionToken(token, deviceID string, gen int, now time.Time) bool {
	parts := strings.Split(token, ".")
	if len(parts) != 4 || parts[0] != "v1" || parts[1] != strings.ReplaceAll(deviceID, ":", "") {
		return false
	}
	exp, err := strconv.ParseInt(parts[2], 10, 64)
	if err != nil || now.Unix() >= exp {
		return false
	}
	want := base64.RawURLEncoding.EncodeToString(k.mac("vision", deviceID, strconv.Itoa(gen), parts[2]))
	return subtle.ConstantTimeCompare([]byte(parts[3]), []byte(want)) == 1
}

// CheckAdmin compares a presented admin token in constant time.
func (k *Keys) CheckAdmin(token string) bool {
	return token != "" && subtle.ConstantTimeCompare([]byte(token), []byte(k.admin)) == 1
}

// RandomCode returns an n-digit decimal code from crypto/rand.
func RandomCode(n int) (string, error) {
	var b strings.Builder
	for range n {
		d, err := rand.Int(rand.Reader, big.NewInt(10))
		if err != nil {
			return "", err
		}
		b.WriteByte(byte('0' + d.Int64()))
	}
	return b.String(), nil
}

// RandomHex returns n random bytes, hex encoded.
func RandomHex(n int) (string, error) {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", b), nil
}

// BearerToken extracts the token from an Authorization header value.
func BearerToken(h string) string {
	const p = "bearer "
	if len(h) > len(p) && strings.EqualFold(h[:len(p)], p) {
		return strings.TrimSpace(h[len(p):])
	}
	return ""
}

// NewUUID returns a random version 4 UUID.
func NewUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
