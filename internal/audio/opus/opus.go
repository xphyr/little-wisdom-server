// Package opus wraps the pure-Go Opus codec (github.com/tphakala/go-opus) in
// the small API the server needs: decode device packets to PCM and encode
// PCM into fixed-duration packets for the device. Keeping it behind this
// package means the codec can be swapped without touching the session code.
package opus

import (
	"fmt"

	goopus "github.com/tphakala/go-opus/opus"
)

// MaxPacket is the largest Opus packet we accept or produce. A 60 ms
// multiframe packet can be up to 6 sub-frames of 1276 bytes.
const MaxPacket = 6 * 1276

// Decoder decodes Opus packets to mono or interleaved PCM. Not safe for
// concurrent use.
type Decoder struct {
	dec      *goopus.Decoder
	channels int
	buf      []int16
}

// NewDecoder returns a decoder producing PCM at sampleRate.
func NewDecoder(sampleRate, channels int) (*Decoder, error) {
	d, err := goopus.NewDecoder(sampleRate, channels)
	if err != nil {
		return nil, fmt.Errorf("opus decoder: %w", err)
	}
	// 120 ms is the longest Opus packet.
	return &Decoder{dec: d, channels: channels, buf: make([]int16, sampleRate*120/1000*channels)}, nil
}

// Decode decodes one packet. The returned slice is reused by the next call.
func (d *Decoder) Decode(pkt []byte) ([]int16, error) {
	if len(pkt) == 0 || len(pkt) > MaxPacket {
		return nil, fmt.Errorf("opus: bad packet size %d", len(pkt))
	}
	n, err := d.dec.Decode(pkt, d.buf)
	if err != nil {
		return nil, err
	}
	return d.buf[:n*d.channels], nil
}

// Encoder encodes mono PCM into packets of a fixed frame duration.
type Encoder struct {
	enc       *goopus.Encoder
	frameSize int
	buf       []byte
}

// NewEncoder returns a mono encoder. frameMS must be a legal Opus duration
// (the device uses 60). bitrate is in bits per second; 0 picks a default
// suitable for speech.
func NewEncoder(sampleRate, frameMS, bitrate int) (*Encoder, error) {
	if bitrate <= 0 {
		bitrate = 32000
	}
	e, err := goopus.NewEncoder(goopus.EncoderConfig{
		SampleRate: sampleRate,
		Channels:   1,
		Bitrate:    bitrate,
		Complexity: 5,
	})
	if err != nil {
		return nil, fmt.Errorf("opus encoder: %w", err)
	}
	return &Encoder{enc: e, frameSize: sampleRate * frameMS / 1000, buf: make([]byte, MaxPacket)}, nil
}

// FrameSize is the number of samples per packet.
func (e *Encoder) FrameSize() int { return e.frameSize }

// EncodeAll splits pcm into frames (zero-padding the last one) and encodes
// each. The returned packets are independent copies.
func (e *Encoder) EncodeAll(pcm []int16) ([][]byte, error) {
	var out [][]byte
	frame := make([]int16, e.frameSize)
	for off := 0; off < len(pcm); off += e.frameSize {
		end := min(off+e.frameSize, len(pcm))
		n := copy(frame, pcm[off:end])
		clear(frame[n:])
		sz, err := e.enc.Encode(frame, e.buf)
		if err != nil {
			return out, err
		}
		out = append(out, append([]byte(nil), e.buf[:sz]...))
	}
	return out, nil
}

// Reset clears encoder state, e.g. between unrelated utterances.
func (e *Encoder) Reset() { e.enc.Reset() }
