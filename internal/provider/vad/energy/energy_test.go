package energy

import (
	"math"
	"math/rand"
	"testing"

	"little-wisdom-server/internal/provider"
)

const rate = 16000

// gen returns ms milliseconds of a 300 Hz tone at amp plus white noise at
// noiseAmp (both as fractions of full scale).
func gen(rng *rand.Rand, ms int, amp, noiseAmp float64) []int16 {
	n := rate * ms / 1000
	out := make([]int16, n)
	for i := range out {
		v := amp*math.Sin(2*math.Pi*300*float64(i)/rate) + noiseAmp*(rng.Float64()*2-1)
		out[i] = int16(v * 32767)
	}
	return out
}

type event struct {
	ev provider.VADEvent
	at int // ms
}

// feed pushes audio in 60 ms chunks (the device frame size) and records
// events with the time at the end of the chunk.
func feed(v provider.VAD, pcm []int16, startMS int) []event {
	var evs []event
	chunk := rate * 60 / 1000
	for off := 0; off < len(pcm); off += chunk {
		end := min(off+chunk, len(pcm))
		if e := v.Process(pcm[off:end]); e != provider.VADNone {
			evs = append(evs, event{e, startMS + end*1000/rate})
		}
	}
	return evs
}

func TestSpeechStartAndEnd(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	v := New(Options{}).NewVAD(rate)
	var pcm []int16
	pcm = append(pcm, gen(rng, 1000, 0, 0.001)...)   // quiet room
	pcm = append(pcm, gen(rng, 1500, 0.3, 0.001)...) // speech at 1000 ms
	pcm = append(pcm, gen(rng, 1500, 0, 0.001)...)   // silence at 2500 ms
	evs := feed(v, pcm, 0)
	if len(evs) != 2 || evs[0].ev != provider.VADSpeechStart || evs[1].ev != provider.VADSpeechEnd {
		t.Fatalf("events = %+v", evs)
	}
	if evs[0].at < 1100 || evs[0].at > 1240 {
		t.Errorf("start at %d ms, want ~1120-1180", evs[0].at)
	}
	if evs[1].at < 3200 || evs[1].at > 3300 {
		t.Errorf("end at %d ms, want ~3200-3260", evs[1].at)
	}
	if v.Speaking() {
		t.Error("still speaking")
	}
}

func TestSteadyNoiseDoesNotTrigger(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	v := New(Options{}).NewVAD(rate)
	// Fairly loud fan noise (~-30 dBFS) for 10 seconds.
	if evs := feed(v, gen(rng, 10000, 0, 0.05), 0); len(evs) != 0 {
		t.Fatalf("noise triggered: %+v", evs)
	}
	// Speech well above the noise is still detected.
	evs := feed(v, gen(rng, 800, 0.5, 0.05), 10000)
	if len(evs) != 1 || evs[0].ev != provider.VADSpeechStart {
		t.Fatalf("speech over noise: %+v", evs)
	}
}

func TestShortClickIgnored(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	v := New(Options{}).NewVAD(rate)
	feed(v, gen(rng, 500, 0, 0.001), 0)
	// 60 ms click is shorter than start_ms (120 ms).
	if evs := feed(v, gen(rng, 60, 0.5, 0.001), 500); len(evs) != 0 {
		t.Fatalf("click triggered: %+v", evs)
	}
	if evs := feed(v, gen(rng, 500, 0, 0.001), 560); len(evs) != 0 {
		t.Fatalf("events after click: %+v", evs)
	}
}

func TestQuietSignalBelowMinLevel(t *testing.T) {
	rng := rand.New(rand.NewSource(4))
	v := New(Options{}).NewVAD(rate)
	feed(v, gen(rng, 0, 0, 0), 0)
	// Digital silence then a -60 dBFS tone: above the floor but below min_level.
	pcm := append(make([]int16, rate/2), gen(rng, 1000, 0.001, 0)...)
	if evs := feed(v, pcm, 0); len(evs) != 0 {
		t.Fatalf("quiet tone triggered: %+v", evs)
	}
}

func TestOddChunkSizes(t *testing.T) {
	rng := rand.New(rand.NewSource(5))
	v := New(Options{StartMS: 100, SilenceMS: 300}).NewVAD(rate)
	pcm := append(gen(rng, 500, 0, 0.001), gen(rng, 500, 0.3, 0.001)...)
	pcm = append(pcm, gen(rng, 600, 0, 0.001)...)
	var got []provider.VADEvent
	for off := 0; off < len(pcm); off += 77 {
		if e := v.Process(pcm[off:min(off+77, len(pcm))]); e != provider.VADNone {
			got = append(got, e)
		}
	}
	if len(got) != 2 || got[0] != provider.VADSpeechStart || got[1] != provider.VADSpeechEnd {
		t.Fatalf("events = %v", got)
	}
}

func TestRegistered(t *testing.T) {
	f, err := provider.NewVAD(provider.Config{Type: "energy", Options: []byte(`{"type":"energy","silence_ms":500}`)}, provider.Deps{})
	if err != nil {
		t.Fatal(err)
	}
	if v := f.NewVAD(rate).(*VAD); v.silentWindows != 25 {
		t.Fatalf("silentWindows = %d", v.silentWindows)
	}
}

// syllables returns ms of a 200 Hz tone whose loudness rises and falls at
// 4 Hz, like speech, over light noise.
func syllables(rng *rand.Rand, ms int) []int16 {
	n := rate * ms / 1000
	out := make([]int16, n)
	for i := range out {
		env := 0.5 + 0.5*math.Sin(2*math.Pi*4*float64(i)/rate)
		v := 0.3*env*env*math.Sin(2*math.Pi*200*float64(i)/rate) + 0.002*(rng.Float64()*2-1)
		out[i] = int16(v * 32767)
	}
	return out
}

// The user often starts talking the instant listening begins (right after
// the wake word). That speech must not be learned as the noise floor.
func TestSpeechAtStartIsDetected(t *testing.T) {
	rng := rand.New(rand.NewSource(3))
	v := New(Options{}).NewVAD(rate)
	pcm := append(syllables(rng, 1500), gen(rng, 1200, 0, 0.002)...)
	evs := feed(v, pcm, 0)
	if len(evs) != 2 || evs[0].ev != provider.VADSpeechStart || evs[1].ev != provider.VADSpeechEnd {
		t.Fatalf("events = %+v", evs)
	}
	if evs[0].at > 600 {
		t.Errorf("speech start at %d ms, want within 600 ms", evs[0].at)
	}
}
