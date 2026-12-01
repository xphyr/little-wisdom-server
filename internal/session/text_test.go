package session

import (
	"reflect"
	"strings"
	"testing"
)

func splitAll(chunks ...string) []string {
	s := NewSplitter()
	var out []string
	for _, c := range chunks {
		out = append(out, s.Push(c)...)
	}
	if rest := s.Flush(); rest != "" {
		out = append(out, rest)
	}
	return out
}

func TestSplitter(t *testing.T) {
	cases := []struct {
		in   []string
		want []string
	}{
		{[]string{"Hello there. How are", " you? Fine!"}, []string{"Hello there.", "How are you?", "Fine!"}},
		{[]string{"Pi is 3.", "14 roughly. Yes."}, []string{"Pi is 3.14 roughly.", "Yes."}},
		{[]string{"Ask Dr. Smith about it. OK"}, []string{"Ask Dr. Smith about it.", "OK"}},
		{[]string{"Visit example.com today. Bye"}, []string{"Visit example.com today.", "Bye"}},
		{[]string{"Wait... what?! Really."}, []string{"Wait...", "what?!", "Really."}},
		{[]string{"你好。今天怎么样？很好"}, []string{"你好。", "今天怎么样？", "很好"}},
		{[]string{`He said "hi." Then left.`}, []string{`He said "hi."`, "Then left."}},
		{[]string{"Line one\nLine two"}, []string{"Line one", "Line two"}},
	}
	for _, c := range cases {
		if got := splitAll(c.in...); !reflect.DeepEqual(got, c.want) {
			t.Errorf("split(%q) = %q, want %q", c.in, got, c.want)
		}
	}
}

func TestSplitterForcesLongSentences(t *testing.T) {
	long := strings.Repeat("word ", 30) + "and then, " + strings.Repeat("more words ", 20)
	s := NewSplitter()
	out := s.Push(long)
	if len(out) == 0 {
		t.Fatal("expected a forced split")
	}
	for _, o := range out {
		if len([]rune(o)) > 150 {
			t.Fatalf("piece too long: %d", len([]rune(o)))
		}
	}
}

func TestCleanForSpeech(t *testing.T) {
	cases := map[string]string{
		"**Bold** and _it_":              "Bold and it",
		"See [the docs](http://x.y/z) 😊": "See the docs",
		"Sure! *waves* Hi (laughs)":      "Sure! Hi",
		"- one\n- two":                   "one two",
		"<think>hmm</think>Answer":       "Answer",
		"Go to https://example.com now":  "Go to now",
	}
	for in, want := range cases {
		if got := CleanForSpeech(in); got != want {
			t.Errorf("Clean(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestLeadingEmoji(t *testing.T) {
	e, rest := LeadingEmoji(" 😊 Hello!")
	if e != "😊" || rest != "Hello!" {
		t.Fatalf("%q %q", e, rest)
	}
	e, rest = LeadingEmoji("❤️ Love it")
	if e != "❤️" || rest != "Love it" {
		t.Fatalf("%q %q", e, rest)
	}
	e, rest = LeadingEmoji("No emoji")
	if e != "" || rest != "No emoji" {
		t.Fatalf("%q %q", e, rest)
	}
}

func TestTruncateRunes(t *testing.T) {
	if got := TruncateRunes("héllo", 2); got != "h" {
		t.Fatalf("%q", got)
	}
}
