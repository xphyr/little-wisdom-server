package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"strings"
	"sync"
	"time"
)

// MaxHTTPResponse bounds the body of one HTTP response (JSON or SSE stream).
const MaxHTTPResponse = 8 << 20

// HTTPConfig describes a remote MCP server using the Streamable HTTP
// transport.
type HTTPConfig struct {
	URL     string
	Headers map[string]string // static headers, e.g. Authorization
	Client  *http.Client      // nil = a default client
}

// HTTPTransport implements the Streamable HTTP transport: each message is
// POSTed; replies come back as a JSON body or an SSE stream. Server-initiated
// streams (GET) are not used.
type HTTPTransport struct {
	cfg    HTTPConfig
	client *http.Client

	mu        sync.Mutex
	sessionID string

	recv      chan []byte
	stopped   chan struct{}
	closeOnce sync.Once

	// closeMu orders sendWG.Add against Close, so Wait never races Add.
	closeMu sync.Mutex
	closed  bool
	sendWG  sync.WaitGroup
}

// NewHTTPTransport returns a transport for cfg. No request is made until
// the first Send.
func NewHTTPTransport(cfg HTTPConfig) *HTTPTransport {
	c := cfg.Client
	if c == nil {
		tr := http.DefaultTransport.(*http.Transport).Clone()
		tr.ResponseHeaderTimeout = 60 * time.Second
		c = &http.Client{Transport: tr}
	}
	return &HTTPTransport{
		cfg:     cfg,
		client:  c,
		recv:    make(chan []byte, 16),
		stopped: make(chan struct{}),
	}
}

// SessionID returns the Mcp-Session-Id assigned by the server, if any.
func (t *HTTPTransport) SessionID() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.sessionID
}

func (t *HTTPTransport) Recv() <-chan []byte { return t.recv }

func (t *HTTPTransport) Send(ctx context.Context, msg []byte) error {
	t.closeMu.Lock()
	if t.closed {
		t.closeMu.Unlock()
		return ErrClosed
	}
	t.sendWG.Add(1)
	t.closeMu.Unlock()
	defer t.sendWG.Done()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.cfg.URL, bytes.NewReader(msg))
	if err != nil {
		return err
	}
	t.setHeaders(req)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")

	resp, err := t.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	if sid := resp.Header.Get("Mcp-Session-Id"); sid != "" {
		t.mu.Lock()
		t.sessionID = sid
		t.mu.Unlock()
	}
	switch {
	case resp.StatusCode == http.StatusAccepted || resp.StatusCode == http.StatusNoContent:
		return nil
	case resp.StatusCode == http.StatusNotFound && t.SessionID() != "":
		// The server dropped our session; the client must reconnect.
		go t.Close()
		return errors.New("mcp http: session expired")
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		return fmt.Errorf("mcp http: HTTP %d: %s", resp.StatusCode, strings.TrimSpace(sanitize(string(snippet))))
	}

	body := &capReader{r: resp.Body, left: MaxHTTPResponse}
	ct, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	switch ct {
	case "text/event-stream":
		return readSSE(body, func(data []byte) bool { return t.deliver(data) })
	case "application/json", "":
		b, err := io.ReadAll(body)
		if err != nil {
			return err
		}
		b = bytes.TrimSpace(b)
		if len(b) == 0 {
			return nil
		}
		if b[0] == '[' { // JSON-RPC batch
			var batch []json.RawMessage
			if err := json.Unmarshal(b, &batch); err != nil {
				return fmt.Errorf("mcp http: bad batch: %w", err)
			}
			for _, m := range batch {
				if !t.deliver(m) {
					break
				}
			}
			return nil
		}
		t.deliver(b)
		return nil
	default:
		return fmt.Errorf("mcp http: unexpected content type %q", ct)
	}
}

func (t *HTTPTransport) setHeaders(req *http.Request) {
	for k, v := range t.cfg.Headers {
		req.Header.Set(k, v)
	}
	if sid := t.SessionID(); sid != "" {
		req.Header.Set("Mcp-Session-Id", sid)
	}
	req.Header.Set("Mcp-Protocol-Version", ProtocolVersion)
}

// deliver hands a message to the reader; false if the transport stopped.
func (t *HTTPTransport) deliver(b []byte) bool {
	select {
	case t.recv <- append([]byte(nil), b...):
		return true
	case <-t.stopped:
		return false
	}
}

// Close ends the session (best-effort DELETE) and stops the transport.
func (t *HTTPTransport) Close() error {
	t.closeOnce.Do(func() {
		t.closeMu.Lock()
		t.closed = true
		t.closeMu.Unlock()
		close(t.stopped)
		if sid := t.SessionID(); sid != "" {
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			req, err := http.NewRequestWithContext(ctx, http.MethodDelete, t.cfg.URL, nil)
			if err == nil {
				t.setHeaders(req)
				if resp, err := t.client.Do(req); err == nil {
					resp.Body.Close()
				}
			}
			cancel()
		}
		go func() {
			t.sendWG.Wait()
			close(t.recv)
		}()
	})
	return nil
}

// capReader fails once more than left bytes have been read.
type capReader struct {
	r    io.Reader
	left int64
}

var errTooLarge = errors.New("mcp http: response too large")

func (c *capReader) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, errTooLarge
	}
	if int64(len(p)) > c.left {
		p = p[:c.left]
	}
	n, err := c.r.Read(p)
	c.left -= int64(n)
	return n, err
}

// readSSE parses a Server-Sent Events stream and calls emit with the data of
// each "message" event. It returns when the stream ends or emit returns false.
func readSSE(r io.Reader, emit func(data []byte) bool) error {
	br := bufio.NewReaderSize(r, 64<<10)
	var (
		data  bytes.Buffer
		event string
	)
	dispatch := func() bool {
		defer func() { data.Reset(); event = "" }()
		if data.Len() == 0 || (event != "" && event != "message") {
			return true
		}
		return emit(bytes.TrimSuffix(data.Bytes(), []byte("\n")))
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil && line == "" {
			if errors.Is(err, io.EOF) {
				dispatch()
				return nil
			}
			return err
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "":
			if !dispatch() {
				return nil
			}
		case strings.HasPrefix(line, ":"):
			// comment
		default:
			field, value, _ := strings.Cut(line, ":")
			value = strings.TrimPrefix(value, " ")
			switch field {
			case "data":
				data.WriteString(value)
				data.WriteByte('\n')
			case "event":
				event = value
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				dispatch()
				return nil
			}
			return err
		}
	}
}

func sanitize(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 {
			return ' '
		}
		return r
	}, s)
}
