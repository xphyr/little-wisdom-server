package store

import "testing"

func TestNormalizeDeviceID(t *testing.T) {
	good := map[string]string{
		"aa:bb:cc:dd:ee:ff":  "aa:bb:cc:dd:ee:ff",
		"AA-BB-CC-DD-EE-FF":  "aa:bb:cc:dd:ee:ff",
		"aabbccddeeff":       "aa:bb:cc:dd:ee:ff",
		" Aa:bB:cc:dd:ee:ff": "aa:bb:cc:dd:ee:ff",
	}
	for in, want := range good {
		if got, err := NormalizeDeviceID(in); err != nil || got != want {
			t.Errorf("%q -> %q %v", in, got, err)
		}
	}
	for _, bad := range []string{"", "aa:bb", "../../etc/passwd", "gg:bb:cc:dd:ee:ff", "aa:bb:cc:dd:ee:ff:00"} {
		if _, err := NormalizeDeviceID(bad); err == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}

func TestStorePersists(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update("aa:bb:cc:dd:ee:ff", true, func(d *Device) error { d.Name = "desk"; return nil }); err != nil {
		t.Fatal(err)
	}
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if d, ok := s2.Get("aa:bb:cc:dd:ee:ff"); !ok || d.Name != "desk" || d.Status != StatusPending {
		t.Fatalf("%+v %v", d, ok)
	}
}
