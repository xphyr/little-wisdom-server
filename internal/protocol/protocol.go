// Package protocol defines the WebSocket messages exchanged with devices and
// the binary audio framing (protocol versions 1, 2 and 3).
package protocol

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
)

// Limits on incoming frames.
const (
	MaxTextFrame  = 64 << 10
	MaxAudioFrame = 8 << 10
)

// Envelope is decoded first to dispatch on Type.
type Envelope struct {
	Type      string `json:"type"`
	SessionID string `json:"session_id,omitempty"`
}

// AudioParams describes an audio stream.
type AudioParams struct {
	Format        string `json:"format"` // "opus" or "pcm" (test clients)
	SampleRate    int    `json:"sample_rate"`
	Channels      int    `json:"channels"`
	FrameDuration int    `json:"frame_duration"` // ms
}

// ClientHello is the device's first message.
type ClientHello struct {
	Type        string          `json:"type"`
	Version     int             `json:"version"`
	Transport   string          `json:"transport"`
	Features    map[string]bool `json:"-"`
	RawFeatures json.RawMessage `json:"features,omitempty"`
	AudioParams *AudioParams    `json:"audio_params,omitempty"`
}

// ParseClientHello decodes and validates a client hello, filling defaults.
func ParseClientHello(b []byte) (*ClientHello, error) {
	var h ClientHello
	if err := json.Unmarshal(b, &h); err != nil {
		return nil, fmt.Errorf("bad hello: %w", err)
	}
	if h.Type != "hello" {
		return nil, errors.New("first message must be hello")
	}
	if h.Transport != "" && h.Transport != "websocket" {
		return nil, fmt.Errorf("unsupported transport %q", h.Transport)
	}
	// Features: keep only boolean values; ignore anything else.
	h.Features = map[string]bool{}
	if len(h.RawFeatures) > 0 {
		var m map[string]json.RawMessage
		if json.Unmarshal(h.RawFeatures, &m) == nil {
			for k, v := range m {
				var bv bool
				if json.Unmarshal(v, &bv) == nil {
					h.Features[k] = bv
				}
			}
		}
	}
	ap := AudioParams{Format: "opus", SampleRate: 16000, Channels: 1, FrameDuration: 60}
	if h.AudioParams != nil {
		if h.AudioParams.Format != "" {
			ap.Format = h.AudioParams.Format
		}
		if h.AudioParams.SampleRate != 0 {
			ap.SampleRate = h.AudioParams.SampleRate
		}
		if h.AudioParams.Channels != 0 {
			ap.Channels = h.AudioParams.Channels
		}
		if h.AudioParams.FrameDuration != 0 {
			ap.FrameDuration = h.AudioParams.FrameDuration
		}
	}
	switch ap.Format {
	case "opus", "pcm":
	default:
		return nil, fmt.Errorf("unsupported audio format %q", ap.Format)
	}
	switch ap.SampleRate {
	case 8000, 12000, 16000, 24000, 48000:
	default:
		return nil, fmt.Errorf("unsupported sample rate %d", ap.SampleRate)
	}
	if ap.Channels < 1 || ap.Channels > 2 {
		return nil, fmt.Errorf("unsupported channel count %d", ap.Channels)
	}
	if ap.FrameDuration < 10 || ap.FrameDuration > 120 {
		ap.FrameDuration = 60
	}
	h.AudioParams = &ap
	return &h, nil
}

// ServerHello is the reply to the client hello.
type ServerHello struct {
	Type        string      `json:"type"`
	Version     int         `json:"version"`
	Transport   string      `json:"transport"`
	SessionID   string      `json:"session_id"`
	AudioParams AudioParams `json:"audio_params"`
}

// Listen is the device's listen message.
type Listen struct {
	State string `json:"state"` // start | stop | detect
	Mode  string `json:"mode"`  // auto | manual | realtime
	Text  string `json:"text"`
}

// Listen modes.
const (
	ModeAuto     = "auto"
	ModeManual   = "manual"
	ModeRealtime = "realtime"
)

// ParseListen decodes a listen message. Mode defaults to auto.
func ParseListen(b []byte) (*Listen, error) {
	var l Listen
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, err
	}
	switch l.State {
	case "start", "stop", "detect":
	default:
		return nil, fmt.Errorf("bad listen state %q", l.State)
	}
	switch l.Mode {
	case ModeAuto, ModeManual, ModeRealtime:
	default:
		l.Mode = ModeAuto
	}
	if len(l.Text) > 512 {
		l.Text = l.Text[:512]
	}
	return &l, nil
}

// MCPMessage wraps a JSON-RPC payload.
type MCPMessage struct {
	Type      string          `json:"type"`
	SessionID string          `json:"session_id,omitempty"`
	Payload   json.RawMessage `json:"payload"`
}

// ---------------------------------------------------------------- server → device

// STT reports recognised user speech.
type STT struct {
	Type      string `json:"type"` // "stt"
	SessionID string `json:"session_id"`
	Text      string `json:"text"`
}

// Emotion sets the device's expression.
type Emotion struct {
	Type      string `json:"type"` // "llm"
	SessionID string `json:"session_id"`
	Emotion   string `json:"emotion"`
	Text      string `json:"text"`
}

// TTS states.
const (
	TTSStart         = "start"
	TTSSentenceStart = "sentence_start"
	TTSSentenceEnd   = "sentence_end"
	TTSStop          = "stop"
)

// TTS reports playback state. State is always set: the firmware reads it
// without a null check.
type TTS struct {
	Type      string `json:"type"` // "tts"
	SessionID string `json:"session_id"`
	State     string `json:"state"`
	Text      string `json:"text,omitempty"`
}

// Alert shows a notification. The firmware requires all three strings.
type Alert struct {
	Type      string `json:"type"` // "alert"
	SessionID string `json:"session_id"`
	Status    string `json:"status"`
	Message   string `json:"message"`
	Emotion   string `json:"emotion"`
}

// System sends a system command (only "reboot" is defined).
type System struct {
	Type      string `json:"type"` // "system"
	SessionID string `json:"session_id"`
	Command   string `json:"command"`
}

// ---------------------------------------------------------------- binary framing

// Binary frame types for protocol v2/v3.
const (
	FrameAudio = 0
	FrameJSON  = 1
)

// DecodeBinary extracts the payload of a device binary frame according to
// the negotiated protocol version. All header fields are big-endian.
//
//	v1: payload only
//	v2: version u16 | type u16 | reserved u32 | timestamp u32 | size u32 | payload
//	v3: type u8 | reserved u8 | size u16 | payload
func DecodeBinary(version int, b []byte) (payload []byte, typ int, ts uint32, err error) {
	switch version {
	case 1:
		return b, FrameAudio, 0, nil
	case 2:
		if len(b) < 16 {
			return nil, 0, 0, errors.New("v2 frame too short")
		}
		typ = int(binary.BigEndian.Uint16(b[2:4]))
		ts = binary.BigEndian.Uint32(b[8:12])
		n := binary.BigEndian.Uint32(b[12:16])
		if uint64(n) > uint64(len(b)-16) {
			return nil, 0, 0, errors.New("v2 frame size exceeds data")
		}
		return b[16 : 16+n], typ, ts, nil
	case 3:
		if len(b) < 4 {
			return nil, 0, 0, errors.New("v3 frame too short")
		}
		typ = int(b[0])
		n := int(binary.BigEndian.Uint16(b[2:4]))
		if n > len(b)-4 {
			return nil, 0, 0, errors.New("v3 frame size exceeds data")
		}
		return b[4 : 4+n], typ, 0, nil
	}
	return nil, 0, 0, fmt.Errorf("unsupported protocol version %d", version)
}

// EncodeAudio frames an outgoing audio payload for the protocol version.
func EncodeAudio(version int, payload []byte, ts uint32) []byte {
	switch version {
	case 2:
		b := make([]byte, 16+len(payload))
		binary.BigEndian.PutUint16(b[0:], 2)
		binary.BigEndian.PutUint16(b[2:], FrameAudio)
		binary.BigEndian.PutUint32(b[8:], ts)
		binary.BigEndian.PutUint32(b[12:], uint32(len(payload)))
		copy(b[16:], payload)
		return b
	case 3:
		b := make([]byte, 4+len(payload))
		b[0] = FrameAudio
		binary.BigEndian.PutUint16(b[2:], uint16(len(payload)))
		copy(b[4:], payload)
		return b
	}
	return payload
}

// ---------------------------------------------------------------- emotions

// Emotions maps emotion names (the contract with the firmware) to emoji.
var Emotions = map[string]string{
	"neutral": "😐", "happy": "😊", "laughing": "😂", "funny": "🤡", "sad": "😢",
	"angry": "😠", "crying": "😭", "loving": "🥰", "embarrassed": "😳",
	"surprised": "😮", "shocked": "😱", "thinking": "🤔", "winking": "😉",
	"cool": "😎", "relaxed": "😌", "delicious": "😋", "kissy": "😘",
	"confident": "😏", "sleepy": "😴", "silly": "🤪", "confused": "😕",
}

// emojiToEmotion is the reverse map plus common near-synonyms the model
// tends to use.
var emojiToEmotion = func() map[string]string {
	m := map[string]string{}
	for k, v := range Emotions {
		m[v] = k
	}
	extra := map[string]string{
		"🙂": "happy", "😀": "happy", "😃": "happy", "😄": "happy", "😁": "happy", "😆": "laughing",
		"🤣": "laughing", "😅": "embarrassed", "☺️": "relaxed", "☺": "relaxed", "😇": "happy",
		"😍": "loving", "❤️": "loving", "🤗": "happy", "😢": "sad", "🥲": "sad", "😞": "sad",
		"😔": "sad", "😟": "confused", "🙁": "sad", "☹️": "sad", "😡": "angry", "😤": "angry",
		"😲": "surprised", "😯": "surprised", "🤯": "shocked", "😨": "shocked", "🧐": "thinking",
		"🤓": "confident", "😜": "silly", "😝": "silly", "😛": "silly", "🤩": "happy",
		"🥳": "happy", "😪": "sleepy", "🥱": "sleepy", "🤔": "thinking", "👋": "happy",
		"🎉": "happy", "🤖": "neutral", "😶": "neutral", "🫡": "confident",
	}
	for k, v := range extra {
		m[k] = v
	}
	return m
}()

// EmotionForEmoji maps an emoji to an emotion name ("" if unknown).
func EmotionForEmoji(e string) string { return emojiToEmotion[e] }

// EmojiFor returns the emoji for an emotion, defaulting to neutral.
func EmojiFor(emotion string) (string, string) {
	if e, ok := Emotions[emotion]; ok {
		return emotion, e
	}
	return "neutral", Emotions["neutral"]
}
