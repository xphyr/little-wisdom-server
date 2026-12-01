// Package sse reads Server-Sent Events streams (the text/event-stream format
// used by streaming LLM APIs).
package sse

import (
	"bufio"
	"bytes"
	"errors"
	"io"
	"strings"
)

// MaxLineLen is the longest line accepted. Longer lines fail with
// ErrLineTooLong rather than growing memory without bound.
const MaxLineLen = 1 << 20

// ErrLineTooLong is returned when a line exceeds MaxLineLen.
var ErrLineTooLong = errors.New("sse: line too long")

// Event is one dispatched event.
type Event struct {
	Type string // the "event:" field; "" means the default "message"
	Data string // "data:" lines joined with "\n"
	ID   string
}

// Reader parses events from a stream.
type Reader struct {
	sc *bufio.Scanner
}

// NewReader returns a Reader over r.
func NewReader(r io.Reader) *Reader {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), MaxLineLen)
	sc.Split(scanLines)
	return &Reader{sc: sc}
}

// Next returns the next event. At the end of the stream it returns io.EOF;
// a partial event left unterminated at EOF is still dispatched first.
func (r *Reader) Next() (Event, error) {
	var (
		ev      Event
		data    strings.Builder
		hasData bool
		hasAny  bool
	)
	for r.sc.Scan() {
		line := r.sc.Text()
		if line == "" {
			if hasData || ev.Type != "" {
				ev.Data = data.String()
				return ev, nil
			}
			continue
		}
		if line[0] == ':' { // comment / keep-alive
			continue
		}
		field, value, _ := strings.Cut(line, ":")
		value = strings.TrimPrefix(value, " ")
		hasAny = true
		switch field {
		case "event":
			ev.Type = value
		case "data":
			if hasData {
				data.WriteByte('\n')
			}
			data.WriteString(value)
			hasData = true
		case "id":
			ev.ID = value
		}
	}
	if err := r.sc.Err(); err != nil {
		if errors.Is(err, bufio.ErrTooLong) {
			return Event{}, ErrLineTooLong
		}
		return Event{}, err
	}
	if hasAny && (hasData || ev.Type != "") {
		ev.Data = data.String()
		return ev, nil
	}
	return Event{}, io.EOF
}

// scanLines splits on \n, \r\n or a lone \r.
func scanLines(data []byte, atEOF bool) (int, []byte, error) {
	if atEOF && len(data) == 0 {
		return 0, nil, nil
	}
	if i := bytes.IndexAny(data, "\r\n"); i >= 0 {
		if data[i] == '\r' {
			if i+1 < len(data) {
				if data[i+1] == '\n' {
					return i + 2, data[:i], nil
				}
				return i + 1, data[:i], nil
			}
			if !atEOF {
				return 0, nil, nil // need more data to know if \n follows
			}
		}
		return i + 1, data[:i], nil
	}
	if atEOF {
		return len(data), data, nil
	}
	return 0, nil, nil
}
