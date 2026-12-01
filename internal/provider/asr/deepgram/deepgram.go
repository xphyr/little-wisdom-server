// Package deepgram implements streaming speech recognition with Deepgram's
// live transcription WebSocket API. It reports Deepgram's own end-pointing
// through provider.ASREndpointer, so utterances can end as soon as Deepgram
// decides the user has stopped speaking.
//
// Options (type "deepgram"):
//
//	{
//	  "type": "deepgram",
//	  "api_key": "${DEEPGRAM_API_KEY}",     // required
//	  "base_url": "wss://api.deepgram.com", // default
//	  "model": "nova-3",                    // default
//	  "language": "en-US",                  // default; overrides nothing if the session sets one
//	  "endpointing_ms": 500,                // default 500
//	  "timeout_seconds": 10                 // connect and finish timeout, default 10
//	}
package deepgram

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"

	"little-wisdom-server/internal/audio"
	"little-wisdom-server/internal/provider"
)

const sampleRate = 16000

// Options configures the provider.
type Options struct {
	BaseURL        string `json:"base_url"`
	APIKey         string `json:"api_key"`
	Model          string `json:"model"`
	Language       string `json:"language"`
	EndpointingMS  int    `json:"endpointing_ms"`
	TimeoutSeconds int    `json:"timeout_seconds"`
}

func init() {
	provider.RegisterASR("deepgram", func(cfg provider.Config, deps provider.Deps) (provider.ASR, error) {
		var o Options
		if err := cfg.Decode(&o); err != nil {
			return nil, fmt.Errorf("asr deepgram: %w", err)
		}
		return New(o, deps)
	})
}

// ASR is the provider.
type ASR struct {
	opts   Options
	client *http.Client
}

// New builds the provider with defaults applied.
func New(o Options, deps provider.Deps) (*ASR, error) {
	if o.APIKey == "" {
		return nil, errors.New("asr deepgram: api_key is required")
	}
	if o.BaseURL == "" {
		o.BaseURL = "wss://api.deepgram.com"
	}
	if o.Model == "" {
		o.Model = "nova-3"
	}
	if o.Language == "" {
		o.Language = "en-US"
	}
	if o.EndpointingMS <= 0 {
		o.EndpointingMS = 500
	}
	if o.TimeoutSeconds <= 0 {
		o.TimeoutSeconds = 10
	}
	c := deps.HTTPClient
	if c == nil {
		c = provider.DefaultHTTPClient()
	}
	return &ASR{opts: o, client: c}, nil
}

// SampleRate implements provider.ASR.
func (a *ASR) SampleRate() int { return sampleRate }

func (a *ASR) listenURL(lang string) string {
	q := url.Values{}
	q.Set("encoding", "linear16")
	q.Set("sample_rate", strconv.Itoa(sampleRate))
	q.Set("channels", "1")
	q.Set("model", a.opts.Model)
	q.Set("language", lang)
	q.Set("interim_results", "true")
	q.Set("endpointing", strconv.Itoa(a.opts.EndpointingMS))
	q.Set("smart_format", "true")
	return provider.JoinURL(a.opts.BaseURL, "v1/listen") + "?" + q.Encode()
}

// NewStream implements provider.ASR. It dials Deepgram immediately.
func (a *ASR) NewStream(ctx context.Context, opts provider.ASROptions) (provider.ASRStream, error) {
	lang := a.opts.Language
	if opts.Language != "" {
		lang = opts.Language
	}
	dialCtx, cancel := context.WithTimeout(ctx, time.Duration(a.opts.TimeoutSeconds)*time.Second)
	defer cancel()
	h := http.Header{}
	h.Set("Authorization", "Token "+a.opts.APIKey)
	conn, resp, err := websocket.Dial(dialCtx, a.listenURL(lang), &websocket.DialOptions{
		HTTPClient: a.client,
		HTTPHeader: h,
	})
	if err != nil {
		if resp != nil && resp.StatusCode != http.StatusSwitchingProtocols {
			return nil, fmt.Errorf("asr deepgram: connect: HTTP %d", resp.StatusCode)
		}
		return nil, fmt.Errorf("asr deepgram: connect: %w", err)
	}
	conn.SetReadLimit(1 << 20)

	sctx, scancel := context.WithCancel(context.Background())
	s := &stream{
		conn:     conn,
		ctx:      sctx,
		cancel:   scancel,
		audio:    make(chan []int16, 256),
		endpoint: make(chan struct{}),
		done:     make(chan struct{}),
		sendDone: make(chan struct{}),
		timeout:  time.Duration(a.opts.TimeoutSeconds) * time.Second,
	}
	go s.sendLoop()
	go s.readLoop()
	return s, nil
}

type stream struct {
	conn    *websocket.Conn
	ctx     context.Context
	cancel  context.CancelFunc
	timeout time.Duration

	audio    chan []int16
	endpoint chan struct{}
	epOnce   sync.Once
	done     chan struct{} // closed when the read loop exits
	sendDone chan struct{} // closed when the send loop exits

	mu       sync.Mutex
	finished bool
	finals   []string
	readErr  error
}

var (
	errFinished = errors.New("asr stream finished")
	errFull     = errors.New("asr deepgram: send buffer full, audio dropped")
)

// Endpoint implements provider.ASREndpointer.
func (s *stream) Endpoint() <-chan struct{} { return s.endpoint }

func (s *stream) Write(pcm []int16) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.finished {
		return errFinished
	}
	select {
	case s.audio <- append([]int16(nil), pcm...):
		return nil
	default:
		return errFull
	}
}

func (s *stream) sendLoop() {
	defer close(s.sendDone)
	keepalive := time.NewTicker(5 * time.Second)
	defer keepalive.Stop()
	for {
		select {
		case <-s.ctx.Done():
			return
		case pcm, ok := <-s.audio:
			if !ok {
				// Input finished: ask Deepgram to flush and close.
				_ = s.conn.Write(s.ctx, websocket.MessageText, []byte(`{"type":"Finalize"}`))
				_ = s.conn.Write(s.ctx, websocket.MessageText, []byte(`{"type":"CloseStream"}`))
				return
			}
			if err := s.conn.Write(s.ctx, websocket.MessageBinary, audio.PCMToBytes(pcm)); err != nil {
				return
			}
		case <-keepalive.C:
			if err := s.conn.Write(s.ctx, websocket.MessageText, []byte(`{"type":"KeepAlive"}`)); err != nil {
				return
			}
		}
	}
}

type message struct {
	Type    string `json:"type"`
	IsFinal bool   `json:"is_final"`
	Speech  bool   `json:"speech_final"`
	Channel struct {
		Alternatives []struct {
			Transcript string `json:"transcript"`
		} `json:"alternatives"`
	} `json:"channel"`
}

func (s *stream) readLoop() {
	defer close(s.done)
	for {
		_, data, err := s.conn.Read(s.ctx)
		if err != nil {
			if websocket.CloseStatus(err) != websocket.StatusNormalClosure && s.ctx.Err() == nil {
				s.mu.Lock()
				s.readErr = err
				s.mu.Unlock()
			}
			return
		}
		var m message
		if json.Unmarshal(data, &m) != nil {
			continue
		}
		switch m.Type {
		case "Results":
			if m.IsFinal && len(m.Channel.Alternatives) > 0 {
				if t := strings.TrimSpace(m.Channel.Alternatives[0].Transcript); t != "" {
					s.mu.Lock()
					s.finals = append(s.finals, t)
					s.mu.Unlock()
				}
			}
			if m.Speech {
				s.signalEndpoint()
			}
		case "UtteranceEnd":
			s.signalEndpoint()
		}
	}
}

func (s *stream) signalEndpoint() { s.epOnce.Do(func() { close(s.endpoint) }) }

func (s *stream) Finish(ctx context.Context) (string, error) {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return "", errFinished
	}
	s.finished = true
	close(s.audio)
	s.mu.Unlock()

	timer := time.NewTimer(s.timeout)
	defer timer.Stop()
	var waitErr error
	select {
	case <-s.done:
	case <-ctx.Done():
		waitErr = ctx.Err()
	case <-timer.C:
		waitErr = errors.New("asr deepgram: timed out waiting for final transcript")
	}
	s.shutdown()

	s.mu.Lock()
	text := strings.Join(s.finals, " ")
	readErr := s.readErr
	s.mu.Unlock()
	if text != "" {
		// A late close or timeout still leaves a usable transcript.
		return text, nil
	}
	if waitErr != nil {
		return "", waitErr
	}
	if readErr != nil {
		return "", fmt.Errorf("asr deepgram: %w", readErr)
	}
	return "", nil
}

func (s *stream) shutdown() {
	s.cancel()
	_ = s.conn.Close(websocket.StatusNormalClosure, "")
	<-s.done
	<-s.sendDone
}

func (s *stream) Close() error {
	s.mu.Lock()
	if !s.finished {
		s.finished = true
		close(s.audio)
	}
	s.mu.Unlock()
	s.shutdown()
	return nil
}
