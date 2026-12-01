package sse

import (
	"errors"
	"io"
	"strings"
	"testing"
)

func TestReader(t *testing.T) {
	in := ": keep-alive\r\n" +
		"event: message_start\r\ndata: {\"a\":1}\r\n\r\n" +
		"data: line1\ndata: line2\n\n" +
		"data:nospace\rid: 7\r\r" +
		"event: tail\ndata: last"
	r := NewReader(strings.NewReader(in))
	want := []Event{
		{Type: "message_start", Data: `{"a":1}`},
		{Data: "line1\nline2"},
		{Data: "nospace", ID: "7"},
		{Type: "tail", Data: "last"},
	}
	for i, w := range want {
		got, err := r.Next()
		if err != nil {
			t.Fatalf("event %d: %v", i, err)
		}
		if got != w {
			t.Fatalf("event %d: got %+v want %+v", i, got, w)
		}
	}
	if _, err := r.Next(); err != io.EOF {
		t.Fatalf("want EOF, got %v", err)
	}
}

func TestEmptyAndTooLong(t *testing.T) {
	if _, err := NewReader(strings.NewReader("\n\n: x\n")).Next(); err != io.EOF {
		t.Fatalf("want EOF, got %v", err)
	}
	long := "data: " + strings.Repeat("x", MaxLineLen+10) + "\n\n"
	if _, err := NewReader(strings.NewReader(long)).Next(); !errors.Is(err, ErrLineTooLong) {
		t.Fatalf("want ErrLineTooLong, got %v", err)
	}
}
