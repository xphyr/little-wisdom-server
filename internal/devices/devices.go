// Package devices implements device admission: OTA check-in, activation
// codes, operator approval, revocation, and authentication of WebSocket and
// vision requests.
//
// Admission model:
//
//  1. An unknown device checks in at OTA. It is recorded as pending and given
//     a 6-digit activation code (shown and spoken by the device) and a
//     challenge (which makes the firmware poll /activate). It gets no
//     WebSocket token.
//  2. The operator enters the code in the admin page (or approves the device
//     from the pending list). This binds the device's MAC to the Client-Id
//     (firmware install UUID) it presented.
//  3. The device's next poll or check-in succeeds and it receives its token.
//
// Tokens are bound to MAC + Client-Id. The MAC is visible to anyone on the
// LAN, but the Client-Id is not broadcast, so knowing a MAC is not enough to
// obtain a token.
package devices

import (
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"strings"
	"time"

	"little-wisdom-server/internal/auth"
	"little-wisdom-server/internal/store"
)

// Errors returned to handlers.
var (
	ErrBadIdentity  = errors.New("invalid device or client id")
	ErrRevoked      = errors.New("device is revoked")
	ErrUnauthorized = errors.New("unauthorized")
	ErrBadCode      = errors.New("unknown or expired activation code")
)

// Registry wraps the store with admission logic.
type Registry struct {
	Store   *store.Store
	Keys    *auth.Keys
	Log     *slog.Logger
	CodeTTL time.Duration
	// AutoApprove admits every new device (test networks only).
	AutoApprove bool
	// Allow pre-approves these normalised MACs.
	Allow map[string]bool
	Now   func() time.Time
}

// CheckIn is the identity and metadata from an OTA request.
type CheckIn struct {
	DeviceID, ClientID string // raw header values
	UserAgent          string
	Language           string
	Board              string
	AppVersion         string
	ChipModel          string
	Features           json.RawMessage
}

// Activation is returned for devices that must be approved.
type Activation struct {
	Code      string
	Challenge string
	Expires   time.Time
}

// CheckInResult tells the OTA handler what to send.
type CheckInResult struct {
	Device     store.Device
	Token      string      // set when the device may connect
	Activation *Activation // set when the device must be approved
}

func (r *Registry) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// Identify normalises the identity headers.
func Identify(deviceID, clientID string) (string, string, error) {
	id, err := store.NormalizeDeviceID(deviceID)
	if err != nil {
		return "", "", ErrBadIdentity
	}
	cid, err := store.NormalizeClientID(clientID)
	if err != nil {
		return "", "", ErrBadIdentity
	}
	return id, cid, nil
}

// CheckIn records an OTA check-in and decides what the device gets.
func (r *Registry) CheckIn(in CheckIn) (CheckInResult, error) {
	id, cid, err := Identify(in.DeviceID, in.ClientID)
	if err != nil {
		return CheckInResult{}, err
	}
	now := r.now()
	// Pick a candidate code before taking the store lock (the uniqueness
	// check reads the store). It is used only if the device needs one.
	candidate, err := r.uniqueCode(now)
	if err != nil {
		return CheckInResult{}, err
	}
	var res CheckInResult
	d, err := r.Store.Update(id, true, func(d *store.Device) error {
		if d.Status == store.StatusRevoked {
			return ErrRevoked
		}
		d.LastSeen = now.UTC()
		setIf(&d.UserAgent, in.UserAgent, 128)
		setIf(&d.Language, in.Language, 16)
		setIf(&d.Board, in.Board, 64)
		setIf(&d.AppVersion, in.AppVersion, 32)
		setIf(&d.ChipModel, in.ChipModel, 32)
		if len(in.Features) > 0 && len(in.Features) < 2048 {
			d.Features = in.Features
		}

		if d.Status == store.StatusPending && (r.AutoApprove || r.Allow[id]) {
			r.approveLocked(d, cid, now)
			r.Log.Info("device auto-approved", "device", id)
		}

		switch {
		case d.Status == store.StatusApproved && d.ClientID == cid:
			// Normal case. A pending re-bind from someone else stays pending.
			return nil
		case d.Status == store.StatusApproved:
			// Approved MAC, different install: needs approval of the new
			// client id; the existing binding keeps working meanwhile.
			if d.PendingClientID != cid {
				d.PendingClientID = cid
				d.ActivationCode = ""
			}
		default: // pending
			d.ClientID = cid
		}
		return r.ensureCodeLocked(d, candidate, now)
	})
	if err != nil {
		return CheckInResult{}, err
	}
	res.Device = d
	if d.Status == store.StatusApproved && d.ClientID == cid {
		res.Token = r.Keys.DeviceToken(d.ID, d.ClientID, d.TokenGen)
	} else {
		res.Activation = &Activation{Code: d.ActivationCode, Challenge: d.Challenge, Expires: d.ActivationExpires}
	}
	return res, nil
}

func (r *Registry) ensureCodeLocked(d *store.Device, code string, now time.Time) error {
	if d.ActivationCode != "" && now.Before(d.ActivationExpires) {
		return nil
	}
	ch, err := auth.RandomHex(16)
	if err != nil {
		return err
	}
	d.ActivationCode = code
	d.Challenge = ch
	d.ActivationExpires = now.Add(r.CodeTTL).UTC()
	return nil
}

func (r *Registry) uniqueCode(now time.Time) (string, error) {
	for range 20 {
		c, err := auth.RandomCode(6)
		if err != nil {
			return "", err
		}
		if _, taken := r.Store.FindByCode(c, now); !taken {
			return c, nil
		}
	}
	return "", errors.New("could not allocate activation code")
}

func (r *Registry) approveLocked(d *store.Device, cid string, now time.Time) {
	if d.ClientID != "" && d.ClientID != cid {
		d.TokenGen++ // the old install's token stops working
	}
	d.Status = store.StatusApproved
	d.ClientID = cid
	d.PendingClientID = ""
	d.ActivationCode = ""
	d.Challenge = ""
	d.ActivationExpires = time.Time{}
	d.ApprovedAt = now.UTC()
}

// Poll answers an /activate poll: true once the device (with this client
// id) is approved.
func (r *Registry) Poll(deviceID, clientID string) (store.Device, bool, error) {
	id, cid, err := Identify(deviceID, clientID)
	if err != nil {
		return store.Device{}, false, err
	}
	d, ok := r.Store.Get(id)
	if !ok {
		return store.Device{}, false, nil
	}
	return d, d.Status == store.StatusApproved && d.ClientID == cid, nil
}

// ApproveCode approves the device showing code.
func (r *Registry) ApproveCode(code string) (store.Device, error) {
	code = strings.TrimSpace(code)
	now := r.now()
	d, ok := r.Store.FindByCode(code, now)
	if !ok {
		// Codes for re-binding an approved device live on approved records.
		for _, x := range r.Store.List() {
			if x.PendingClientID != "" && x.ActivationCode == code && now.Before(x.ActivationExpires) {
				d, ok = x, true
				break
			}
		}
	}
	if !ok {
		return store.Device{}, ErrBadCode
	}
	return r.approve(d.ID, code)
}

// ApproveID approves a pending device (or a pending re-bind) by id.
func (r *Registry) ApproveID(id string) (store.Device, error) { return r.approve(id, "") }

func (r *Registry) approve(id, code string) (store.Device, error) {
	now := r.now()
	return r.Store.Update(id, false, func(d *store.Device) error {
		if code != "" && d.ActivationCode != code {
			return ErrBadCode
		}
		cid := d.ClientID
		if d.PendingClientID != "" {
			cid = d.PendingClientID
		}
		if cid == "" {
			return fmt.Errorf("device has not checked in yet")
		}
		r.approveLocked(d, cid, now)
		return nil
	})
}

// Revoke blocks a device and invalidates its tokens.
func (r *Registry) Revoke(id string) (store.Device, error) {
	return r.Store.Update(id, false, func(d *store.Device) error {
		d.Status = store.StatusRevoked
		d.TokenGen++
		d.ActivationCode, d.Challenge, d.PendingClientID = "", "", ""
		return nil
	})
}

// Rename sets a display name.
func (r *Registry) Rename(id, name string) (store.Device, error) {
	name = strings.TrimSpace(name)
	if len(name) > 64 {
		return store.Device{}, errors.New("name too long")
	}
	return r.Store.Update(id, false, func(d *store.Device) error { d.Name = name; return nil })
}

// Authenticate checks the credentials of a WebSocket upgrade.
func (r *Registry) Authenticate(token, deviceID, clientID string) (store.Device, error) {
	id, cid, err := Identify(deviceID, clientID)
	if err != nil {
		return store.Device{}, ErrUnauthorized
	}
	d, ok := r.Store.Get(id)
	if !ok || d.Status != store.StatusApproved || d.ClientID != cid {
		return store.Device{}, ErrUnauthorized
	}
	if !r.Keys.CheckDeviceToken(token, d.ID, d.ClientID, d.TokenGen) {
		return store.Device{}, ErrUnauthorized
	}
	return d, nil
}

// VisionToken issues a vision token for an approved device.
func (r *Registry) VisionToken(d store.Device, ttl time.Duration) string {
	return r.Keys.VisionToken(d.ID, d.TokenGen, r.now().Add(ttl))
}

// AuthenticateVision checks a vision request's token for its Device-Id.
func (r *Registry) AuthenticateVision(token, deviceID string) (store.Device, error) {
	id, err := store.NormalizeDeviceID(deviceID)
	if err != nil {
		return store.Device{}, ErrUnauthorized
	}
	d, ok := r.Store.Get(id)
	if !ok || d.Status != store.StatusApproved {
		return store.Device{}, ErrUnauthorized
	}
	if !r.Keys.CheckVisionToken(token, d.ID, d.TokenGen, r.now()) {
		return store.Device{}, ErrUnauthorized
	}
	return d, nil
}

// RecordID is the small integer the activation response reports as
// device_id. The firmware only logs it.
func RecordID(id string) uint32 {
	h := fnv.New32a()
	h.Write([]byte(id))
	return h.Sum32() & 0x7fffffff
}

func setIf(dst *string, v string, max int) {
	v = strings.TrimSpace(v)
	if v == "" {
		return
	}
	if len(v) > max {
		v = v[:max]
	}
	// keep only printable ASCII in stored metadata
	*dst = strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return -1
		}
		return r
	}, v)
}
