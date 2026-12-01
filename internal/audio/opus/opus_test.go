package opus

import (
	"math"
	"testing"
)

func TestRoundTrip(t *testing.T) {
	const rate = 24000
	enc, err := NewEncoder(rate, 60, 32000)
	if err != nil {
		t.Fatal(err)
	}
	dec, err := NewDecoder(rate, 1)
	if err != nil {
		t.Fatal(err)
	}
	pcm := make([]int16, rate/2) // 500 ms of 440 Hz
	for i := range pcm {
		pcm[i] = int16(8000 * math.Sin(2*math.Pi*440*float64(i)/rate))
	}
	pkts, err := enc.EncodeAll(pcm)
	if err != nil {
		t.Fatal(err)
	}
	if want := (len(pcm) + 1439) / 1440; len(pkts) != want {
		t.Fatalf("got %d packets, want %d", len(pkts), want)
	}
	var energy float64
	for _, p := range pkts {
		out, err := dec.Decode(p)
		if err != nil {
			t.Fatal(err)
		}
		if len(out) != 1440 {
			t.Fatalf("decoded %d samples, want 1440", len(out))
		}
		for _, s := range out {
			energy += float64(s) * float64(s)
		}
	}
	if energy == 0 {
		t.Fatal("decoded silence")
	}
}

func TestDecodeRejectsJunk(t *testing.T) {
	dec, _ := NewDecoder(16000, 1)
	if _, err := dec.Decode(nil); err == nil {
		t.Fatal("expected error for empty packet")
	}
	if _, err := dec.Decode(make([]byte, MaxPacket+1)); err == nil {
		t.Fatal("expected error for oversized packet")
	}
}
