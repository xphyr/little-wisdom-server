package auth

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestKeysPersistAndTokens(t *testing.T) {
	dir := t.TempDir()
	k, created, err := LoadOrCreate(dir)
	if err != nil || !created {
		t.Fatalf("create: %v %v", created, err)
	}
	for _, f := range []string{"signing.key", "admin.token"} {
		fi, err := os.Stat(filepath.Join(dir, f))
		if err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode %v %v", f, fi.Mode(), err)
		}
	}
	k2, created, err := LoadOrCreate(dir)
	if err != nil || created {
		t.Fatalf("reload: %v %v", created, err)
	}
	tok := k.DeviceToken("aa:bb:cc:dd:ee:ff", "c1", 0)
	if !k2.CheckDeviceToken(tok, "aa:bb:cc:dd:ee:ff", "c1", 0) {
		t.Fatal("token not stable across restarts")
	}
	if k2.CheckDeviceToken(tok, "aa:bb:cc:dd:ee:ff", "c1", 1) || k2.CheckDeviceToken(tok, "aa:bb:cc:dd:ee:ff", "c2", 0) {
		t.Fatal("token accepted for other generation or client")
	}

	now := time.Now()
	v := k.VisionToken("aa:bb:cc:dd:ee:ff", 0, now.Add(time.Hour))
	if !k.CheckVisionToken(v, "aa:bb:cc:dd:ee:ff", 0, now) {
		t.Fatal("vision token rejected")
	}
	if k.CheckVisionToken(v, "aa:bb:cc:dd:ee:ff", 0, now.Add(2*time.Hour)) {
		t.Fatal("expired vision token accepted")
	}
	if k.CheckVisionToken(v, "aa:bb:cc:dd:ee:00", 0, now) || k.CheckVisionToken(v, "aa:bb:cc:dd:ee:ff", 1, now) {
		t.Fatal("vision token accepted for other device or generation")
	}
	if k.CheckAdmin("") || k.CheckAdmin("nope") || !k.CheckAdmin(k.admin) {
		t.Fatal("admin check")
	}
}

func TestRefusesWorldReadableKey(t *testing.T) {
	dir := t.TempDir()
	if _, _, err := LoadOrCreate(dir); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(dir, "signing.key"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, _, err := LoadOrCreate(dir); err == nil {
		t.Fatal("expected error for world-readable key")
	}
}

func TestRandomCode(t *testing.T) {
	c, err := RandomCode(6)
	if err != nil || len(c) != 6 {
		t.Fatal(c, err)
	}
	for _, r := range c {
		if r < '0' || r > '9' {
			t.Fatal(c)
		}
	}
}
