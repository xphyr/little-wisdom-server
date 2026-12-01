package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"little-wisdom-server/internal/audio"
	"little-wisdom-server/internal/audio/opus"
	"little-wisdom-server/internal/config"
	"little-wisdom-server/internal/protocol"
	"little-wisdom-server/internal/provider"
	"little-wisdom-server/internal/tools"
)

// turnInput is what starts a turn: exactly one field is set.
type turnInput struct {
	userText    string // recognised speech
	instruction string // a device-initiated event for the model
	speakOnly   string // fixed text to say, no model call
}

// turn is one exchange: the model's reply (with any tool calls) spoken
// between a single "tts start" and a single "tts stop".
type turn struct {
	s          *Session
	in         turnInput
	ctx        context.Context
	cancel     context.CancelFunc
	done       chan struct{}
	endSession atomic.Bool
	aborted    atomic.Bool // set when run returns, if the turn was cancelled

	// mu orders this turn's control messages against its end: once
	// finished, nothing more is sent, so "tts stop" is always the last
	// message of the turn and is sent exactly once.
	mu       sync.Mutex
	finished bool
	started  bool
}

// emit sends a control message unless the turn has finished.
func (t *turn) emit(fn func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.finished {
		fn()
	}
}

// finish cancels the turn and sends "tts stop" (if "tts start" was sent).
// It is idempotent and returns without waiting for the turn's goroutines,
// so an abort takes effect immediately; audio already queued for this turn
// is dropped by the writer because its scope is cancelled.
func (t *turn) finish() {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.finished {
		return
	}
	t.finished = true
	t.cancel()
	if t.started {
		t.s.sendTTS(protocol.TTSStop, "")
	}
}

func newTurn(s *Session, in turnInput) *turn {
	ctx, cancel := context.WithCancel(s.ctx)
	return &turn{s: s, in: in, ctx: ctx, cancel: cancel, done: make(chan struct{})}
}

// Frame timing for downlink audio.
const (
	frameDur      = 60 * time.Millisecond
	leadFrames    = 3 // sent ahead of real time to fill the device buffer
	tailAllowance = 150 * time.Millisecond
)

func (t *turn) run() {
	s := t.s
	defer t.finish()
	defer func() { t.aborted.Store(t.ctx.Err() != nil) }()
	t.emit(func() {
		if t.in.userText != "" {
			s.sendJSON(protocol.STT{Type: "stt", SessionID: s.id, Text: TruncateRunes(t.in.userText, 1000)})
		}
		// Exactly one start and one stop per turn (see finish).
		s.sendTTS(protocol.TTSStart, "")
		t.started = true
	})

	sentences := make(chan string, 16)
	played := make(chan struct{})
	go t.speak(sentences, played)

	var spoken string
	if t.in.speakOnly != "" {
		sentences <- t.in.speakOnly
		close(sentences)
		spoken = t.in.speakOnly
	} else {
		t.emit(func() { s.sendEmotion("thinking") })
		spoken = t.converse(sentences)
	}
	<-played

	if t.in.speakOnly == "" {
		user := t.in.userText
		if spoken != "" && t.ctx.Err() != nil {
			spoken += " (interrupted)"
		}
		s.srv.d.History.Add(s.dev.ID, user, spoken)
		if s.srv.d.Config.Log.Transcripts {
			s.log.Info("assistant said", "text", spoken)
		}
	}
}

// converse runs the model (and tools) and feeds sentences to speech. It
// closes out and returns everything spoken.
func (t *turn) converse(out chan<- string) string {
	defer close(out)
	s := t.s
	cfg := s.srv.d.Config
	log := s.log

	msgs := []provider.Message{{Role: provider.RoleSystem, Content: t.systemPrompt()}}
	msgs = append(msgs, s.srv.d.History.Get(s.dev.ID)...)
	if t.in.userText != "" {
		msgs = append(msgs, provider.Message{Role: provider.RoleUser, Content: t.in.userText})
	} else {
		msgs = append(msgs, provider.Message{Role: provider.RoleUser,
			Content: "[Automatic event from your device, not words from the user] " + t.in.instruction})
	}
	toolset := t.toolSet()

	var spoken strings.Builder
	first := true
	emit := func(sentence string) {
		// A leading emoji sets the face. The prompt asks for one at the
		// start of each reply, including the reply after a tool call.
		if e, rest := LeadingEmoji(sentence); e != "" {
			if em := protocol.EmotionForEmoji(e); em != "" {
				t.emit(func() { s.sendEmotion(em) })
			} else {
				t.emit(func() { s.sendEmotion("happy") })
			}
			sentence = rest
			first = false
		}
		clean := CleanForSpeech(sentence)
		if !Speakable(clean) {
			return
		}
		if first {
			t.emit(func() { s.sendEmotion("neutral") })
			first = false
		}
		if spoken.Len() > 0 {
			spoken.WriteByte(' ')
		}
		spoken.WriteString(clean)
		select {
		case out <- clean:
		case <-t.ctx.Done():
		}
	}

	for round := 0; ; round++ {
		req := provider.ChatRequest{Messages: msgs}
		if round < cfg.Session.MaxToolRounds && !t.endSession.Load() {
			req.Tools = toolset.Defs()
		}
		events, err := s.srv.d.LLM.Stream(t.ctx, req)
		if err != nil {
			if t.ctx.Err() == nil {
				log.Error("LLM request failed", "err", err)
				t.fail(emit)
			}
			return spoken.String()
		}
		split := NewSplitter()
		var text strings.Builder
		var calls []provider.ToolCall
		var streamErr error
		for ev := range events {
			switch {
			case ev.Err != nil:
				streamErr = ev.Err
			case ev.Done:
				calls = ev.ToolCalls
			case ev.Text != "":
				text.WriteString(ev.Text)
				for _, sent := range split.Push(ev.Text) {
					emit(sent)
				}
			}
		}
		if rest := split.Flush(); rest != "" {
			emit(rest)
		}
		if t.ctx.Err() != nil {
			return spoken.String()
		}
		if streamErr != nil {
			log.Error("LLM stream failed", "err", streamErr)
			if spoken.Len() == 0 {
				t.fail(emit)
			}
			return spoken.String()
		}
		if len(calls) == 0 {
			return spoken.String()
		}
		msgs = append(msgs, provider.Message{Role: provider.RoleAssistant, Content: text.String(), ToolCalls: calls})
		for _, c := range calls {
			res, isErr := t.callTool(toolset, c)
			msgs = append(msgs, provider.Message{Role: provider.RoleTool, ToolCallID: c.ID, Content: res, IsError: isErr})
			if t.ctx.Err() != nil {
				return spoken.String()
			}
		}
	}
}

func (t *turn) fail(emit func(string)) {
	t.emit(func() {
		t.s.sendJSON(protocol.Alert{Type: "alert", SessionID: t.s.id, Status: "Error", Message: "The language model is unavailable", Emotion: "sad"})
	})
	emit("😢 Sorry, I can't think straight right now. Please try again in a moment.")
}

func (t *turn) callTool(set *tools.Set, c provider.ToolCall) (string, bool) {
	s := t.s
	tool, ok := set.Lookup(c.Name)
	if !ok {
		s.log.Warn("model called unknown tool", "tool", sanitizeID(c.Name))
		return "Error: there is no tool named " + c.Name, true
	}
	args := c.Arguments
	if len(args) == 0 || string(args) == "null" {
		args = json.RawMessage(`{}`)
	}
	var obj map[string]any
	if json.Unmarshal(args, &obj) != nil {
		return "Error: arguments must be a JSON object", true
	}
	ctx, cancel := context.WithTimeout(t.ctx, s.srv.d.Config.Session.ToolTimeout.Duration)
	defer cancel()
	start := time.Now()
	res, err := tool.Call(ctx, args)
	s.log.Info("tool call", "tool", tool.Name, "source", tool.Source, "ok", err == nil, "ms", time.Since(start).Milliseconds())
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) {
			return "Error: the tool timed out", true
		}
		return "Error: " + tools.Truncate(err.Error()), true
	}
	if res == "" {
		res = "(done)"
	}
	return tools.Truncate(res), false
}

func (t *turn) toolSet() *tools.Set {
	s := t.s
	groups := [][]tools.Tool{builtinTools(t)}
	if *s.srv.d.Config.Session.DeviceTools && s.mcp != nil {
		select {
		case <-s.mcp.Ready():
		case <-time.After(2 * time.Second):
		case <-t.ctx.Done():
		}
		groups = append(groups, s.mcp.Tools(s.srv.d.Config.Session.ToolTimeout.Duration))
	}
	if s.srv.d.External != nil {
		groups = append(groups, s.srv.d.External.Tools())
	}
	return tools.NewSet(groups...)
}

func (t *turn) systemPrompt() string {
	cfg := t.s.srv.d.Config
	p := cfg.Agent.SystemPrompt
	if p == "" {
		p = config.DefaultSystemPrompt
	}
	p = strings.ReplaceAll(p, "{name}", cfg.Agent.Name)
	now := time.Now().In(t.s.srv.d.Location)
	return fmt.Sprintf("%s\n\nCurrent local date and time: %s (%s).\nReply in the language %s unless the user speaks a different one.",
		p, now.Format("Monday, January 2, 2006, 3:04 PM"), now.Location(), cfg.Agent.Language)
}

// ---------------------------------------------------------------- speech output

type clip struct {
	text   string
	frames [][]byte
}

// speak synthesises sentences (one ahead of playback) and plays them with
// real-time pacing. It closes played when the last audio has been heard.
func (t *turn) speak(sentences <-chan string, played chan<- struct{}) {
	defer close(played)
	s := t.s
	cfg := s.srv.d.Config
	rate := cfg.Session.DownlinkSampleRate
	clips := make(chan clip, 2)

	go func() {
		defer close(clips)
		defer s.guard("tts")
		var enc *opus.Encoder
		if !s.pcmFormat {
			var err error
			if enc, err = opus.NewEncoder(rate, 60, cfg.Session.OpusBitrate); err != nil {
				s.log.Error("opus encoder", "err", err)
				for range sentences {
				}
				return
			}
		}
		opts := provider.TTSOptions{Voice: cfg.Agent.Voice, Language: cfg.Agent.Language}
		for text := range sentences {
			if t.ctx.Err() != nil {
				continue // drain
			}
			a, err := s.srv.d.TTS.Synthesize(t.ctx, text, opts)
			if err != nil {
				if t.ctx.Err() == nil {
					s.log.Error("speech synthesis failed", "err", err)
				}
				continue
			}
			pcm := audio.Resample(a.PCM, a.SampleRate, rate)
			var frames [][]byte
			if enc != nil {
				if frames, err = enc.EncodeAll(pcm); err != nil {
					s.log.Error("opus encode", "err", err)
					continue
				}
			} else {
				frames = pcmFrames(pcm, rate*60/1000)
			}
			select {
			case clips <- clip{text: text, frames: frames}:
			case <-t.ctx.Done():
			}
		}
	}()

	var (
		start time.Time // device playback start of the current run
		sent  int       // frames sent in the current run
	)
	for c := range clips {
		if t.ctx.Err() != nil {
			continue // drain so the synthesiser can finish
		}
		t.emit(func() { s.sendTTS(protocol.TTSSentenceStart, TruncateRunes(c.text, 500)) })
		for _, f := range c.frames {
			now := time.Now()
			// If playback has caught up with us (synthesis was slower than
			// speech), the device buffer is empty: start a new run, which
			// pre-fills leadFrames again.
			if start.IsZero() || now.After(start.Add(time.Duration(sent)*frameDur)) {
				start, sent = now, 0
			}
			due := start.Add(time.Duration(sent-leadFrames) * frameDur)
			if d := time.Until(due); d > 0 {
				if !sleepCtx(t.ctx, d) {
					break
				}
			}
			if s.sendAudio(t.ctx, f) != nil {
				break
			}
			sent++
		}
		t.emit(func() { s.sendTTS(protocol.TTSSentenceEnd, TruncateRunes(c.text, 500)) })
	}
	if t.ctx.Err() == nil && !start.IsZero() {
		// Don't say "stop" until the device has played the last frame;
		// otherwise it starts listening to its own voice.
		sleepCtx(t.ctx, time.Until(start.Add(time.Duration(sent)*frameDur+tailAllowance)))
	}
}

func pcmFrames(pcm []int16, size int) [][]byte {
	var out [][]byte
	for off := 0; off < len(pcm); off += size {
		frame := make([]int16, size)
		copy(frame, pcm[off:min(off+size, len(pcm))])
		out = append(out, audio.PCMToBytes(frame))
	}
	return out
}

func sleepCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	tm := time.NewTimer(d)
	defer tm.Stop()
	select {
	case <-tm.C:
		return true
	case <-ctx.Done():
		return false
	}
}
