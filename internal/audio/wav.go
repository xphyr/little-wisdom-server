package audio

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// EncodeWAV returns a canonical 16-bit PCM WAV file for mono samples.
func EncodeWAV(pcm []int16, sampleRate int) []byte {
	var buf bytes.Buffer
	dataLen := uint32(len(pcm) * 2)
	buf.Grow(44 + int(dataLen))
	w := func(v any) { _ = binary.Write(&buf, binary.LittleEndian, v) }
	buf.WriteString("RIFF")
	w(uint32(36 + dataLen))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	w(uint32(16))
	w(uint16(1)) // PCM
	w(uint16(1)) // mono
	w(uint32(sampleRate))
	w(uint32(sampleRate * 2)) // byte rate
	w(uint16(2))              // block align
	w(uint16(16))             // bits per sample
	buf.WriteString("data")
	w(dataLen)
	buf.Write(PCMToBytes(pcm))
	return buf.Bytes()
}

// ErrNotWAV is returned by DecodeWAV for input that isn't a RIFF/WAVE file.
var ErrNotWAV = errors.New("not a WAV file")

// DecodeWAV parses a WAV file containing 16-bit integer PCM (or 32-bit
// float, which is converted) and returns mono samples and the sample rate.
// Multi-channel audio is mixed down. Streaming WAVs that declare a data size
// of 0 or 0xFFFFFFFF are read to the end of the input.
func DecodeWAV(b []byte) ([]int16, int, error) {
	if len(b) < 12 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return nil, 0, ErrNotWAV
	}
	r := bytes.NewReader(b[12:])
	var (
		format, channels, bits uint16
		rate                   uint32
		haveFmt                bool
	)
	for {
		var id [4]byte
		var size uint32
		if _, err := io.ReadFull(r, id[:]); err != nil {
			return nil, 0, fmt.Errorf("wav: no data chunk")
		}
		if err := binary.Read(r, binary.LittleEndian, &size); err != nil {
			return nil, 0, fmt.Errorf("wav: truncated chunk header")
		}
		switch string(id[:]) {
		case "fmt ":
			if size < 16 {
				return nil, 0, fmt.Errorf("wav: short fmt chunk")
			}
			chunk := make([]byte, size)
			if _, err := io.ReadFull(r, chunk); err != nil {
				return nil, 0, fmt.Errorf("wav: truncated fmt chunk")
			}
			format = binary.LittleEndian.Uint16(chunk[0:])
			channels = binary.LittleEndian.Uint16(chunk[2:])
			rate = binary.LittleEndian.Uint32(chunk[4:])
			bits = binary.LittleEndian.Uint16(chunk[14:])
			if format == 0xFFFE && size >= 26 { // WAVE_FORMAT_EXTENSIBLE
				format = binary.LittleEndian.Uint16(chunk[24:])
			}
			if size%2 == 1 {
				_, _ = r.ReadByte()
			}
			haveFmt = true
		case "data":
			if !haveFmt {
				return nil, 0, fmt.Errorf("wav: data before fmt")
			}
			if channels == 0 || rate == 0 || rate > 384000 {
				return nil, 0, fmt.Errorf("wav: bad format (channels=%d rate=%d)", channels, rate)
			}
			rest := b[len(b)-r.Len():]
			if size != 0 && size != 0xFFFFFFFF && int(size) <= len(rest) {
				rest = rest[:size]
			}
			var pcm []int16
			switch {
			case format == 1 && bits == 16:
				pcm = BytesToPCM(rest)
			case format == 3 && bits == 32:
				n := len(rest) / 4
				pcm = make([]int16, n)
				for i := 0; i < n; i++ {
					f := float32frombits(binary.LittleEndian.Uint32(rest[4*i:]))
					pcm[i] = clamp16(float64(f) * 32767)
				}
			default:
				return nil, 0, fmt.Errorf("wav: unsupported encoding (format=%d bits=%d)", format, bits)
			}
			return Mono(pcm, int(channels)), int(rate), nil
		default:
			skip := int64(size) + int64(size%2)
			if _, err := r.Seek(skip, io.SeekCurrent); err != nil {
				return nil, 0, fmt.Errorf("wav: truncated chunk")
			}
		}
	}
}
