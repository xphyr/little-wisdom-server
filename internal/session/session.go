package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"little-wisdom-server/internal/audio"
	"little-wisdom-server/internal/audio/opus"
	"little-wisdom-server/internal/auth"
	"little-wisdom-server/internal/mcp"
	"little-wisdom-server/internal/protocol"
	"little-wisdom-server/internal/provider"
	"little-wisdom-server/internal/store"
)

// Session is one device connection. Goroutines and ownership:
//
//   - run (the HTTP handler goroutine) is the reader: it decodes frames,
//     hands audio and control messages to the controller and MCP responses
//     to the device MCP client. It never blocks on downstream work.
//   - writer is the only goroutine that writes to the socket.
//   - controller owns listening/ASR/turn state and reacts to events.
//   - each turn runs in its own goroutines (LLM, TTS, playback), cancelled
//     through its context on abort.
type Session struct {
	srv     *Server
	conn    *websocket.Conn
	dev     store.Device
	version int // binary protocol version
	remote  string
	log     *slog.Logger
	id      string
	since   time.Time

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}

	out    chan outFrame
	events chan event
	audioC chan []int16

	hello     *protocol.ClientHello
	pcmFormat bool // test client using raw PCM instead of Opus
	mcp       *mcp.DeviceClient

	closeOnce sync.Once
	closeCode websocket.StatusCode
	closeMsg  string

	modeMu sync.Mutex
	mode   string
}

type outFrame struct {
	text  []byte
	bin   []byte
	scope context.Context // audio is dropped if this is cancelled
}

type eventKind int

const (
	evListen eventKind = iota
	evAbort
	evASR
	evTurnDone
)

type event struct {
	kind   eventKind
	listen *protocol.Listen
	gen    int
	text   string
	err    error
	end    bool // evTurnDone: close the session
}

func newSession(srv *Server, conn *websocket.Conn, dev store.Device, version int, remote string) *Session {
	ctx, cancel := context.WithCancel(context.Background())
	id := auth.NewUUID()
	return &Session{
		srv: srv, conn: conn, dev: dev, version: version, remote: remote,
		id: id, since: time.Now(), ctx: ctx, cancel: cancel, done: make(chan struct{}),
		log:    srv.d.Log.With("device", dev.ID, "session", id[:8]),
		out:    make(chan outFrame, 64),
		events: make(chan event, 32),
		audioC: make(chan []int16, 32),
		mode:   protocol.ModeAuto,
	}
}

func (s *Session) info() Info {
	s.modeMu.Lock()
	defer s.modeMu.Unlock()
	return Info{Device: s.dev.ID, SessionID: s.id, Since: s.since, Mode: s.mode, Remote: s.remote}
}

func (s *Session) close(code websocket.StatusCode, reason string) {
	s.closeOnce.Do(func() {
		s.closeCode, s.closeMsg = code, reason
		s.cancel()
	})
}

func (s *Session) wait(d time.Duration) {
	select {
	case <-s.done:
	case <-time.After(d):
	}
}

// guard recovers a panic in a session goroutine: it is logged and ends the
// session, never the process.
func (s *Session) guard(name string) {
	if v := recover(); v != nil {
		s.log.Error("panic in session", "goroutine", name, "panic", v, "stack", string(debug.Stack()))
		s.close(websocket.StatusInternalError, "internal error")
	}
}

func (s *Session) run(reqCtx context.Context) {
	defer close(s.done)
	defer s.guard("reader")
	cfg := s.srv.d.Config
	s.log.Info("session connected", "remote", s.remote, "protocol", s.version)

	var wg sync.WaitGroup
	defer func() {
		s.close(websocket.StatusNormalClosure, "")
		if s.mcp != nil {
			s.mcp.Close()
		}
		wg.Wait()
		code, msg := s.closeCode, s.closeMsg
		if code == 0 {
			code = websocket.StatusNormalClosure
		}
		_ = s.conn.Close(code, msg)
		s.log.Info("session closed", "reason", msg, "duration", time.Since(s.since).Round(time.Second))
	}()

	wg.Add(1)
	go func() { defer wg.Done(); s.writer() }()

	// Handshake: the device must say hello first, within HelloTimeout.
	hctx, hcancel := context.WithTimeout(s.ctx, cfg.Session.HelloTimeout.Duration)
	typ, data, err := s.conn.Read(hctx)
	hcancel()
	if err != nil {
		s.close(websocket.StatusPolicyViolation, "no hello")
		return
	}
	if typ != websocket.MessageText {
		s.close(websocket.StatusPolicyViolation, "expected hello")
		return
	}
	hello, err := protocol.ParseClientHello(data)
	if err != nil {
		s.log.Warn("bad hello", "err", err)
		s.close(websocket.StatusPolicyViolation, "bad hello")
		return
	}
	s.hello = hello
	s.pcmFormat = hello.AudioParams.Format == "pcm"
	downFormat := "opus"
	if s.pcmFormat {
		downFormat = "pcm"
	}
	s.sendJSON(protocol.ServerHello{
		Type: "hello", Version: 1, Transport: "websocket", SessionID: s.id,
		AudioParams: protocol.AudioParams{Format: downFormat, SampleRate: cfg.Session.DownlinkSampleRate, Channels: 1, FrameDuration: 60},
	})

	// Device tools (MCP), only after our hello.
	s.mcp = mcp.NewDeviceClient(func(p []byte) error {
		return s.sendRaw(fmt.Appendf(nil, `{"session_id":%q,"type":"mcp","payload":%s}`, s.id, p))
	})
	if hello.Features["mcp"] {
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer s.guard("mcp-init")
			var vision *mcp.VisionConfig
			if s.srv.d.VisionEnabled {
				vision = &mcp.VisionConfig{
					URL:   strings.TrimRight(cfg.Server.PublicURL, "/") + cfg.Server.VisionPath,
					Token: s.srv.d.Registry.VisionToken(s.dev, cfg.Devices.VisionTokenTTL.Duration),
				}
			}
			if err := s.mcp.Start(s.ctx, s.srv.clientInfo(), vision); err != nil {
				s.log.Warn("device MCP setup failed", "err", err)
				return
			}
			s.log.Info("device tools ready", "count", len(s.mcp.Tools(time.Second)))
		}()
	}

	// Uplink decoder.
	var dec *opus.Decoder
	if !s.pcmFormat {
		dec, err = opus.NewDecoder(hello.AudioParams.SampleRate, hello.AudioParams.Channels)
		if err != nil {
			s.log.Error("opus decoder", "err", err)
			return
		}
	}

	wg.Add(2)
	go func() { defer wg.Done(); s.controller() }()
	go func() { defer wg.Done(); s.keepalive() }()

	var badAudio int
	for {
		typ, data, err := s.conn.Read(s.ctx)
		if err != nil {
			if s.ctx.Err() == nil {
				s.close(websocket.StatusNormalClosure, closeReason(err))
			}
			return
		}
		switch typ {
		case websocket.MessageBinary:
			if len(data) > protocol.MaxAudioFrame {
				s.close(websocket.StatusMessageTooBig, "audio frame too large")
				return
			}
			payload, ftype, _, err := protocol.DecodeBinary(s.version, data)
			if err != nil || ftype != protocol.FrameAudio || len(payload) == 0 {
				continue
			}
			var pcm []int16
			if s.pcmFormat {
				pcm = audio.BytesToPCM(payload)
			} else {
				p, err := dec.Decode(payload)
				if err != nil {
					// Undecodable packets are dropped, never forwarded.
					if badAudio++; badAudio == 1 || badAudio%100 == 0 {
						s.log.Debug("dropping undecodable audio", "count", badAudio, "err", err)
					}
					continue
				}
				pcm = append([]int16(nil), p...)
			}
			pcm = audio.Mono(pcm, hello.AudioParams.Channels)
			select {
			case s.audioC <- pcm:
			default: // controller is behind; drop rather than block the reader
			}
		case websocket.MessageText:
			s.handleText(data)
		}
	}
}

func closeReason(err error) string {
	var ce websocket.CloseError
	if errors.As(err, &ce) {
		return "device closed: " + ce.Code.String()
	}
	return "connection lost"
}

func (s *Session) handleText(data []byte) {
	var env protocol.Envelope
	if err := json.Unmarshal(data, &env); err != nil {
		s.log.Debug("ignoring malformed message")
		return
	}
	switch env.Type {
	case "listen":
		l, err := protocol.ParseListen(data)
		if err != nil {
			s.log.Debug("ignoring bad listen", "err", err)
			return
		}
		s.post(event{kind: evListen, listen: l})
	case "abort":
		s.post(event{kind: evAbort})
	case "mcp":
		var m protocol.MCPMessage
		if json.Unmarshal(data, &m) == nil && len(m.Payload) > 0 && m.Payload[0] == '{' {
			s.mcp.Handle(m.Payload)
		}
	case "hello":
		s.log.Warn("duplicate hello")
		s.close(websocket.StatusPolicyViolation, "duplicate hello")
	case "iot":
		// Legacy IoT descriptors: superseded by MCP, ignored.
	default:
		s.log.Debug("ignoring message", "type", sanitizeID(env.Type))
	}
}

func (s *Session) post(e event) {
	select {
	case s.events <- e:
	case <-s.ctx.Done():
	}
}

// ---------------------------------------------------------------- writing

func (s *Session) writer() {
	defer s.guard("writer")
	for {
		select {
		case <-s.ctx.Done():
			return
		case f := <-s.out:
			if f.scope != nil && f.scope.Err() != nil {
				continue // audio from a cancelled turn
			}
			wctx, cancel := context.WithTimeout(s.ctx, 10*time.Second)
			var err error
			if f.text != nil {
				err = s.conn.Write(wctx, websocket.MessageText, f.text)
			} else {
				err = s.conn.Write(wctx, websocket.MessageBinary, f.bin)
			}
			cancel()
			if err != nil {
				s.close(websocket.StatusGoingAway, "write failed")
				return
			}
		}
	}
}

func (s *Session) sendRaw(b []byte) error {
	select {
	case s.out <- outFrame{text: b}:
		return nil
	case <-s.ctx.Done():
		return errSessionClosed
	}
}

func (s *Session) sendJSON(v any) {
	b, err := json.Marshal(v)
	if err != nil {
		s.log.Error("marshal", "err", err)
		return
	}
	_ = s.sendRaw(b)
}

// sendAudio queues one encoded frame, scoped to a turn.
func (s *Session) sendAudio(scope context.Context, payload []byte) error {
	select {
	case s.out <- outFrame{bin: protocol.EncodeAudio(s.version, payload, 0), scope: scope}:
		return nil
	case <-scope.Done():
		return scope.Err()
	case <-s.ctx.Done():
		return errSessionClosed
	}
}

func (s *Session) sendTTS(state, text string) {
	s.sendJSON(protocol.TTS{Type: "tts", SessionID: s.id, State: state, Text: text})
}

func (s *Session) sendEmotion(emotion string) {
	name, emoji := protocol.EmojiFor(emotion)
	s.sendJSON(protocol.Emotion{Type: "llm", SessionID: s.id, Emotion: name, Text: emoji})
}

func (s *Session) keepalive() {
	defer s.guard("keepalive")
	t := time.NewTicker(30 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case <-t.C:
			ctx, cancel := context.WithTimeout(s.ctx, 15*time.Second)
			err := s.conn.Ping(ctx)
			cancel()
			if err != nil && s.ctx.Err() == nil {
				s.close(websocket.StatusGoingAway, "ping timeout")
				return
			}
		}
	}
}

// ---------------------------------------------------------------- controller

// listenState is owned by the controller goroutine.
type listenState struct {
	listening bool
	mode      string
	vad       provider.VAD
	up        *audio.Resampler // device rate -> ASR rate
	preroll   [][]int16
	stream    *asyncStream
	streamAt  time.Time
	gen       int // increments per utterance; stale ASR results are ignored
	finishing bool

	turn       *turn
	turnGen    int
	lastActive time.Time
}

const prerollChunks = 6 // ~360 ms of 60 ms chunks before VAD fires

func (s *Session) controller() {
	defer s.guard("controller")
	cfg := s.srv.d.Config
	asrRate := s.srv.d.ASR.SampleRate()
	st := &listenState{
		mode:       protocol.ModeAuto,
		vad:        s.srv.d.VAD.NewVAD(asrRate),
		up:         audio.NewResampler(s.hello.AudioParams.SampleRate, asrRate),
		lastActive: time.Now(),
	}
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	defer func() {
		if st.stream != nil {
			st.stream.Close()
		}
		if st.turn != nil {
			st.turn.finish()
			<-st.turn.done
		}
	}()

	for {
		var endpoint <-chan struct{}
		if st.stream != nil {
			endpoint = st.stream.Endpoint()
		}
		select {
		case <-s.ctx.Done():
			return
		case e := <-s.events:
			s.handleEvent(st, e)
		case pcm := <-s.audioC:
			s.handleAudio(st, pcm)
		case <-endpoint:
			s.finishUtterance(st, "asr endpoint")
		case <-tick.C:
			now := time.Now()
			if st.stream != nil && now.Sub(st.streamAt) > cfg.Session.MaxUtterance.Duration {
				s.finishUtterance(st, "max utterance")
			}
			busy := st.turn != nil || st.finishing || (st.stream != nil && st.vad.Speaking())
			if !busy && now.Sub(st.lastActive) > cfg.Session.IdleTimeout.Duration {
				s.log.Info("closing idle session")
				s.close(websocket.StatusNormalClosure, "idle")
				return
			}
		}
	}
}

func (s *Session) setMode(m string) {
	s.modeMu.Lock()
	s.mode = m
	s.modeMu.Unlock()
}

func (s *Session) handleEvent(st *listenState, e event) {
	cfg := s.srv.d.Config
	switch e.kind {
	case evListen:
		st.lastActive = time.Now()
		l := e.listen
		switch l.State {
		case "start":
			st.mode = l.Mode
			s.setMode(l.Mode)
			s.resetListening(st)
			st.listening = true
			if st.mode == protocol.ModeManual {
				s.openStream(st)
			}
		case "stop":
			if st.stream != nil {
				s.finishUtterance(st, "listen stop")
			}
			st.listening = false
		case "detect":
			s.handleDetect(st, strings.TrimSpace(l.Text))
		}
	case evAbort:
		st.lastActive = time.Now()
		if st.turn != nil {
			s.log.Info("turn aborted by device")
			s.stopTurn(st)
		}
	case evASR:
		if e.gen != st.gen {
			return // stale
		}
		st.finishing = false
		st.lastActive = time.Now()
		text := strings.TrimSpace(e.text)
		if e.err != nil {
			s.log.Warn("speech recognition failed", "err", e.err)
		}
		if text == "" || !Speakable(text) {
			// Nothing heard: keep listening in hands-free modes.
			if st.mode != protocol.ModeManual {
				st.listening = true
				st.vad.Reset()
			}
			return
		}
		if cfg.Log.Transcripts {
			s.log.Info("user said", "text", text)
		} else {
			s.log.Info("user utterance", "chars", len(text))
		}
		s.startTurn(st, turnInput{userText: text})
	case evTurnDone:
		if st.turn != nil && e.gen == st.turnGen {
			st.turn = nil
		}
		st.lastActive = time.Now()
		if e.end {
			s.close(websocket.StatusNormalClosure, "conversation ended")
		}
	}
}

func (s *Session) handleDetect(st *listenState, text string) {
	cfg := s.srv.d.Config
	if st.turn != nil {
		s.stopTurn(st)
	}
	lower := strings.ToLower(text)
	for _, w := range cfg.Session.WakeWords {
		if strings.EqualFold(w, lower) {
			s.log.Info("wake word", "word", sanitizeID(text))
			if cfg.Session.WakeReply != "" {
				s.startTurn(st, turnInput{speakOnly: cfg.Session.WakeReply})
			}
			return
		}
	}
	if text == "" {
		return
	}
	// Not a wake word: the device is starting a conversation itself (Coglet
	// sends a cue when a reminder fires or a dance ends).
	instr, ok := cfg.Session.Cues[text]
	if !ok {
		instr = "Your device reported this event: " + text + ". Respond to it briefly."
	}
	s.log.Info("device-initiated turn", "cue", sanitizeID(text))
	s.startTurn(st, turnInput{instruction: instr})
}

func (s *Session) resetListening(st *listenState) {
	if st.stream != nil {
		st.stream.Close()
		st.stream = nil
	}
	st.gen++
	st.finishing = false
	st.vad.Reset()
	st.preroll = st.preroll[:0]
	st.up = audio.NewResampler(s.hello.AudioParams.SampleRate, s.srv.d.ASR.SampleRate())
}

func (s *Session) openStream(st *listenState) {
	st.gen++
	st.stream = openAsync(s.ctx, s.srv.d.ASR, provider.ASROptions{Language: s.srv.d.Config.Agent.Language})
	st.streamAt = time.Now()
}

func (s *Session) handleAudio(st *listenState, pcm []int16) {
	if !st.listening {
		return // includes wake-word audio sent before listen start
	}
	if st.turn != nil && st.mode != protocol.ModeRealtime {
		return
	}
	pcm = st.up.Process(pcm)
	if len(pcm) == 0 {
		return
	}
	if st.mode == protocol.ModeManual {
		if st.stream != nil {
			st.stream.Write(pcm)
		}
		return
	}
	ev := st.vad.Process(pcm)
	if st.stream == nil {
		st.preroll = append(st.preroll, pcm)
		if len(st.preroll) > prerollChunks {
			st.preroll = st.preroll[1:]
		}
		if ev != provider.VADSpeechStart && !(ev == provider.VADNone && st.vad.Speaking()) {
			return
		}
		// Speech began.
		st.lastActive = time.Now()
		if st.turn != nil {
			// Realtime mode: the user talked over the reply.
			s.log.Info("barge-in")
			s.stopTurn(st)
		}
		s.openStream(st)
		for _, p := range st.preroll {
			st.stream.Write(p)
		}
		st.preroll = st.preroll[:0]
		return
	}
	st.stream.Write(pcm)
	if st.vad.Speaking() {
		st.lastActive = time.Now()
	}
	if ev == provider.VADSpeechEnd {
		s.finishUtterance(st, "vad")
	}
}

// finishUtterance ends the current ASR stream and collects the transcript
// in the background.
func (s *Session) finishUtterance(st *listenState, why string) {
	stream := st.stream
	if stream == nil {
		return
	}
	st.stream = nil
	st.finishing = true
	if st.mode != protocol.ModeRealtime {
		st.listening = false // wait for the result before hearing more
	}
	st.vad.Reset()
	gen := st.gen
	s.log.Debug("utterance ended", "why", why)
	go func() {
		defer s.guard("asr-finish")
		ctx, cancel := context.WithTimeout(s.ctx, 20*time.Second)
		text, err := stream.Finish(ctx)
		cancel()
		stream.Close()
		s.post(event{kind: evASR, gen: gen, text: text, err: err})
	}()
}

// stopTurn ends the current turn at once: "tts stop" is queued before
// this returns, so a following turn's "tts start" comes after it. The old
// turn's goroutines wind down in the background and send nothing more.
func (s *Session) stopTurn(st *listenState) {
	if st.turn == nil {
		return
	}
	st.turn.finish()
	st.turn = nil
}

func (s *Session) startTurn(st *listenState, in turnInput) {
	if st.turn != nil {
		s.stopTurn(st)
	}
	st.turnGen++
	gen := st.turnGen
	t := newTurn(s, in)
	st.turn = t
	st.lastActive = time.Now()
	go func() {
		defer close(t.done)
		defer s.guard("turn")
		t.run()
		// Report back without blocking: the controller may be waiting on
		// t.done while shutting down.
		go s.post(event{kind: evTurnDone, gen: gen, end: t.endSession.Load() && !t.aborted.Load()})
	}()
}
