package protocol

import (
	"bytes"
	"testing"
)

func TestBinaryRoundTrip(t *testing.T) {
	payload := []byte{1, 2, 3, 4, 5}
	for _, v := range []int{1, 2, 3} {
		b := EncodeAudio(v, payload, 1234)
		got, typ, ts, err := DecodeBinary(v, b)
		if err != nil {
			t.Fatalf("v%d: %v", v, err)
		}
		if !bytes.Equal(got, payload) || typ != FrameAudio {
			t.Fatalf("v%d: got %v type %d", v, got, typ)
		}
		if v == 2 && ts != 1234 {
			t.Fatalf("v2 timestamp %d", ts)
		}
	}
}

func TestV2BigEndian(t *testing.T) {
	b := EncodeAudio(2, []byte{9}, 0x01020304)
	want := []byte{0, 2, 0, 0, 0, 0, 0, 0, 1, 2, 3, 4, 0, 0, 0, 1, 9}
	if !bytes.Equal(b, want) {
		t.Fatalf("got % x", b)
	}
}

func TestDecodeBinaryRejectsLies(t *testing.T) {
	if _, _, _, err := DecodeBinary(2, []byte{0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0xff, 0xff, 0xff, 0xff}); err == nil {
		t.Fatal("expected size error")
	}
	if _, _, _, err := DecodeBinary(3, []byte{0, 0, 0, 9, 1}); err == nil {
		t.Fatal("expected size error")
	}
	if _, _, _, err := DecodeBinary(3, []byte{0}); err == nil {
		t.Fatal("expected short error")
	}
}

func TestParseClientHello(t *testing.T) {
	h, err := ParseClientHello([]byte(`{"type":"hello","version":1,"features":{"mcp":true,"aec":"x"},"transport":"websocket","audio_params":{"format":"opus","sample_rate":16000,"channels":1,"frame_duration":60}}`))
	if err != nil {
		t.Fatal(err)
	}
	if !h.Features["mcp"] || h.Features["aec"] {
		t.Fatalf("features %v", h.Features)
	}
	if _, err := ParseClientHello([]byte(`{"type":"hello","audio_params":{"format":"mp3"}}`)); err == nil {
		t.Fatal("expected format error")
	}
	if _, err := ParseClientHello([]byte(`{"type":"listen"}`)); err == nil {
		t.Fatal("expected type error")
	}
	if _, err := ParseClientHello([]byte(`{"type":"hello","audio_params":{"sample_rate":"x"}}`)); err == nil {
		t.Fatal("expected type error")
	}
}

func TestParseListen(t *testing.T) {
	l, err := ParseListen([]byte(`{"type":"listen","state":"start"}`))
	if err != nil || l.Mode != ModeAuto {
		t.Fatalf("%v %v", l, err)
	}
	if _, err := ParseListen([]byte(`{"type":"listen"}`)); err == nil {
		t.Fatal("missing state accepted")
	}
	if _, err := ParseListen([]byte(`{"type":"listen","state":5}`)); err == nil {
		t.Fatal("wrong type accepted")
	}
}

func FuzzDecodeBinary(f *testing.F) {
	f.Add(2, []byte{0, 2, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1, 9})
	f.Add(3, []byte{0, 0, 0, 1, 9})
	f.Fuzz(func(t *testing.T, v int, b []byte) {
		_, _, _, _ = DecodeBinary(v, b)
	})
}

func FuzzParseMessages(f *testing.F) {
	f.Add([]byte(`{"type":"hello","features":{"mcp":true}}`))
	f.Add([]byte(`{"type":"listen","state":"detect","text":"hi"}`))
	f.Fuzz(func(t *testing.T, b []byte) {
		_, _ = ParseClientHello(b)
		_, _ = ParseListen(b)
	})
}
