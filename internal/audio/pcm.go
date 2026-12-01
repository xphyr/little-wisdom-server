// Package audio holds pure-Go audio helpers: PCM conversion, WAV encoding
// and decoding, and resampling. Opus lives in the opus subpackage because it
// needs cgo.
package audio

import (
	"encoding/binary"
	"math"
)

// BytesToPCM converts little-endian signed 16-bit samples to []int16.
// A trailing odd byte is ignored.
func BytesToPCM(b []byte) []int16 {
	n := len(b) / 2
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		out[i] = int16(binary.LittleEndian.Uint16(b[2*i:]))
	}
	return out
}

// PCMToBytes converts samples to little-endian signed 16-bit bytes.
func PCMToBytes(pcm []int16) []byte {
	out := make([]byte, len(pcm)*2)
	for i, s := range pcm {
		binary.LittleEndian.PutUint16(out[2*i:], uint16(s))
	}
	return out
}

// RMS returns the root-mean-square level of the samples, in the range 0..1.
func RMS(pcm []int16) float64 {
	if len(pcm) == 0 {
		return 0
	}
	var sum float64
	for _, s := range pcm {
		f := float64(s) / 32768
		sum += f * f
	}
	return math.Sqrt(sum / float64(len(pcm)))
}

// DBFS converts a 0..1 level to decibels relative to full scale. Silence
// returns -120.
func DBFS(level float64) float64 {
	if level <= 1e-6 {
		return -120
	}
	return 20 * math.Log10(level)
}

// Mono mixes interleaved multi-channel samples down to one channel.
func Mono(pcm []int16, channels int) []int16 {
	if channels <= 1 {
		return pcm
	}
	n := len(pcm) / channels
	out := make([]int16, n)
	for i := 0; i < n; i++ {
		var sum int
		for c := 0; c < channels; c++ {
			sum += int(pcm[i*channels+c])
		}
		out[i] = int16(sum / channels)
	}
	return out
}

func clamp16(v float64) int16 {
	if v > 32767 {
		return 32767
	}
	if v < -32768 {
		return -32768
	}
	return int16(math.Round(v))
}
