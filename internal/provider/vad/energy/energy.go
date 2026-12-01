// Package energy implements an adaptive energy-based voice activity
// detector. It needs no model files and is cheap enough to run on every
// session. It tracks the background noise floor and treats audio as speech
// when it is clearly louder than that floor.
//
// Options (type "energy"):
//
//	{
//	  "type": "energy",
//	  "threshold_db": 12,     // speech must exceed the noise floor by this much (default 12)
//	  "min_level_dbfs": -50,  // and be at least this loud (default -50)
//	  "start_ms": 120,        // consecutive speech needed to start an utterance (default 120)
//	  "silence_ms": 700       // trailing silence that ends an utterance (default 700)
//	}
package energy

import (
	"fmt"
	"math"

	"little-wisdom-server/internal/audio"
	"little-wisdom-server/internal/provider"
)

const windowMS = 20

// Options configures the detector.
type Options struct {
	ThresholdDB  float64 `json:"threshold_db"`
	MinLevelDBFS float64 `json:"min_level_dbfs"`
	StartMS      int     `json:"start_ms"`
	SilenceMS    int     `json:"silence_ms"`
}

func init() {
	provider.RegisterVAD("energy", func(cfg provider.Config, _ provider.Deps) (provider.VADFactory, error) {
		var o Options
		if err := cfg.Decode(&o); err != nil {
			return nil, fmt.Errorf("vad energy: %w", err)
		}
		return New(o), nil
	})
}

// Factory creates detectors.
type Factory struct{ opts Options }

// New returns a factory with defaults applied.
func New(o Options) *Factory {
	if o.ThresholdDB <= 0 {
		o.ThresholdDB = 12
	}
	if o.MinLevelDBFS == 0 {
		o.MinLevelDBFS = -50
	}
	if o.StartMS <= 0 {
		o.StartMS = 120
	}
	if o.SilenceMS <= 0 {
		o.SilenceMS = 700
	}
	return &Factory{opts: o}
}

// NewVAD implements provider.VADFactory.
func (f *Factory) NewVAD(sampleRate int) provider.VAD {
	if sampleRate <= 0 {
		sampleRate = 16000
	}
	v := &VAD{
		opts:          f.opts,
		window:        sampleRate * windowMS / 1000,
		startWindows:  max(1, (f.opts.StartMS+windowMS-1)/windowMS),
		silentWindows: max(1, (f.opts.SilenceMS+windowMS-1)/windowMS),
	}
	v.Reset()
	return v
}

// Noise floor limits and adaptation rates (per 20 ms window).
const (
	floorMin = -90.0
	floorMax = -20.0
	// The first warmupWindows (300 ms) only learn the floor. If their
	// levels are steady (spread under steadyDB) they are background noise
	// and become the floor. If they fluctuate, the user is probably already
	// talking (common right after a wake word): the floor then starts at
	// the quietest window, capped at a quiet-room level, so the utterance
	// is still detected. Speech rises and falls with syllables; fans and
	// room noise do not.
	warmupWindows   = 15
	steadyDB        = 6.0
	initialFloorMax = -55.0
	alphaUp         = 0.02  // ~1 s time constant while not speaking
	alphaDown       = 0.2   // drop quickly when it gets quieter
	alphaSpeaking   = 0.002 // ~10 s, so steady noise that began mid-utterance is eventually learned
)

// VAD is a single detector. Not safe for concurrent use.
type VAD struct {
	opts          Options
	window        int
	startWindows  int
	silentWindows int

	buf        []int16
	floor      float64
	haveFloor  bool
	warmup     []float64
	speaking   bool
	speechRun  int
	silenceRun int
}

// Speaking implements provider.VAD.
func (v *VAD) Speaking() bool { return v.speaking }

// Reset implements provider.VAD. The learned noise floor is kept, since the
// room doesn't change between utterances.
func (v *VAD) Reset() {
	v.buf = v.buf[:0]
	v.speaking = false
	v.speechRun = 0
	v.silenceRun = 0
}

// Process implements provider.VAD. If more than one event happens within
// one chunk, the last is returned.
func (v *VAD) Process(pcm []int16) provider.VADEvent {
	ev := provider.VADNone
	v.buf = append(v.buf, pcm...)
	off := 0
	for ; off+v.window <= len(v.buf); off += v.window {
		if e := v.step(v.buf[off : off+v.window]); e != provider.VADNone {
			ev = e
		}
	}
	v.buf = append(v.buf[:0], v.buf[off:]...)
	return ev
}

func (v *VAD) step(win []int16) provider.VADEvent {
	lvl := audio.DBFS(audio.RMS(win))
	if !v.haveFloor {
		v.warmup = append(v.warmup, lvl)
		if len(v.warmup) < warmupWindows {
			return provider.VADNone
		}
		lo, hi := v.warmup[0], v.warmup[0]
		for _, l := range v.warmup {
			lo, hi = math.Min(lo, l), math.Max(hi, l)
		}
		if hi-lo < steadyDB {
			v.floor = clamp(hi, floorMin, floorMax)
		} else {
			v.floor = clamp(lo, floorMin, initialFloorMax)
		}
		v.haveFloor = true
		v.warmup = nil
		return provider.VADNone
	}
	threshold := v.opts.ThresholdDB
	if v.speaking {
		threshold /= 2 // hysteresis: don't chop soft syllables mid-utterance
	}
	speech := lvl > v.floor+threshold && lvl > v.opts.MinLevelDBFS

	// Adapt the noise floor.
	switch {
	case lvl < v.floor:
		v.floor += alphaDown * (lvl - v.floor)
	case v.speaking:
		v.floor += alphaSpeaking * (lvl - v.floor)
	case !speech:
		v.floor += alphaUp * (lvl - v.floor)
	}
	v.floor = clamp(v.floor, floorMin, floorMax)

	if !v.speaking {
		if speech {
			v.speechRun++
			if v.speechRun >= v.startWindows {
				v.speaking = true
				v.silenceRun = 0
				return provider.VADSpeechStart
			}
		} else {
			v.speechRun = 0
		}
		return provider.VADNone
	}
	if speech {
		v.silenceRun = 0
		return provider.VADNone
	}
	v.silenceRun++
	if v.silenceRun >= v.silentWindows {
		v.speaking = false
		v.speechRun = 0
		v.silenceRun = 0
		return provider.VADSpeechEnd
	}
	return provider.VADNone
}

func clamp(x, lo, hi float64) float64 { return math.Max(lo, math.Min(hi, x)) }
