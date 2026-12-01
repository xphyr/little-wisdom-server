package session

import (
	"context"
	"errors"
	"sync"

	"little-wisdom-server/internal/provider"
)

// asyncStream opens an ASR stream in the background and buffers audio
// until it is ready, so the session controller never blocks on a provider
// connecting (which would delay abort handling).
type asyncStream struct {
	mu       sync.Mutex
	stream   provider.ASRStream
	err      error
	pending  [][]int16
	opened   chan struct{}
	endpoint chan struct{} // closed when the provider end-points the utterance
	closed   bool
	cancel   context.CancelFunc
}

const maxPendingChunks = 500 // ~30 s of 60 ms chunks

func openAsync(parent context.Context, asr provider.ASR, opts provider.ASROptions) *asyncStream {
	ctx, cancel := context.WithCancel(parent)
	a := &asyncStream{opened: make(chan struct{}), endpoint: make(chan struct{}), cancel: cancel}
	go func() {
		s, err := asr.NewStream(ctx, opts)
		a.mu.Lock()
		if a.closed && s != nil {
			_ = s.Close()
			s = nil
			err = errors.New("closed")
		}
		a.stream, a.err = s, err
		pending := a.pending
		a.pending = nil
		if s != nil {
			for _, p := range pending {
				_ = s.Write(p)
			}
		}
		a.mu.Unlock()
		close(a.opened)
		if ep, ok := s.(provider.ASREndpointer); ok && s != nil {
			select {
			case <-ep.Endpoint():
				close(a.endpoint)
			case <-ctx.Done():
			}
		}
	}()
	return a
}

// Write buffers or forwards audio. It never blocks on the network.
func (a *asyncStream) Write(pcm []int16) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed || a.err != nil {
		return
	}
	if a.stream == nil {
		if len(a.pending) < maxPendingChunks {
			a.pending = append(a.pending, append([]int16(nil), pcm...))
		}
		return
	}
	_ = a.stream.Write(pcm)
}

// Endpoint is closed if the provider decides the utterance ended.
func (a *asyncStream) Endpoint() <-chan struct{} { return a.endpoint }

// Finish waits for the stream to open, then returns the transcript.
func (a *asyncStream) Finish(ctx context.Context) (string, error) {
	select {
	case <-a.opened:
	case <-ctx.Done():
		return "", ctx.Err()
	}
	a.mu.Lock()
	s, err := a.stream, a.err
	a.mu.Unlock()
	if err != nil {
		return "", err
	}
	return s.Finish(ctx)
}

// Close abandons the stream.
func (a *asyncStream) Close() {
	a.mu.Lock()
	if a.closed {
		a.mu.Unlock()
		return
	}
	a.closed = true
	s := a.stream
	a.pending = nil
	a.mu.Unlock()
	a.cancel()
	if s != nil {
		_ = s.Close()
	}
}
