package session

import (
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Splitter turns streamed model output into sentences for speech, so the
// first sentence can be synthesised while the model is still writing.
type Splitter struct {
	buf []rune
	// MaxRunes forces a split (at a comma or space) in a long run-on
	// sentence, so speech starts quickly.
	MaxRunes int
}

// NewSplitter returns a splitter with default limits.
func NewSplitter() *Splitter { return &Splitter{MaxRunes: 150} }

var abbreviations = map[string]bool{
	"mr": true, "mrs": true, "ms": true, "dr": true, "st": true, "jr": true, "sr": true,
	"vs": true, "etc": true, "e.g": true, "i.e": true, "prof": true, "inc": true, "no": true,
	"approx": true, "dept": true, "est": true, "mt": true, "ft": true, "a.m": true, "p.m": true,
}

func isTerminal(r rune) bool {
	switch r {
	case '.', '!', '?', '…', '\n':
		return true
	}
	return false
}

func isFullWidthTerminal(r rune) bool {
	switch r {
	case '。', '！', '？', '；':
		return true
	}
	return false
}

// Push adds streamed text and returns any complete sentences.
func (s *Splitter) Push(delta string) []string {
	s.buf = append(s.buf, []rune(delta)...)
	var out []string
	for {
		cut := s.findBoundary()
		if cut < 0 {
			break
		}
		if sent := strings.TrimSpace(string(s.buf[:cut])); sent != "" {
			out = append(out, sent)
		}
		s.buf = s.buf[cut:]
	}
	if s.MaxRunes > 0 && len(s.buf) > s.MaxRunes {
		if cut := s.softBoundary(); cut > 0 {
			if sent := strings.TrimSpace(string(s.buf[:cut])); sent != "" {
				out = append(out, sent)
			}
			s.buf = s.buf[cut:]
		}
	}
	return out
}

// Flush returns whatever text remains.
func (s *Splitter) Flush() string {
	out := strings.TrimSpace(string(s.buf))
	s.buf = s.buf[:0]
	return out
}

// findBoundary returns the index just after a sentence end, or -1. A
// terminal punctuation mark only counts once the following character is
// known, so "3." in "3.14" or "Dr." before a name isn't split.
func (s *Splitter) findBoundary() int {
	b := s.buf
	for i, r := range b {
		if isFullWidthTerminal(r) {
			j := i + 1
			for j < len(b) && isCloser(b[j]) {
				j++
			}
			return j
		}
		if !isTerminal(r) {
			continue
		}
		if r == '\n' {
			return i + 1
		}
		// Swallow runs like "?!" or "..." and closing quotes/brackets.
		j := i + 1
		for j < len(b) && (isTerminal(b[j]) && b[j] != '\n' || isCloser(b[j])) {
			j++
		}
		if j >= len(b) {
			return -1 // need the next character to decide
		}
		if !unicode.IsSpace(b[j]) {
			continue // "3.14", "example.com", "e.g."
		}
		if r == '.' && j == i+1 && s.isAbbreviation(i) {
			continue
		}
		return j
	}
	return -1
}

func isCloser(r rune) bool {
	switch r {
	case '"', '\'', ')', ']', '”', '’', '」', '』', '）':
		return true
	}
	return false
}

func (s *Splitter) isAbbreviation(dot int) bool {
	start := dot
	for start > 0 && (unicode.IsLetter(s.buf[start-1]) || s.buf[start-1] == '.') {
		start--
	}
	word := strings.ToLower(string(s.buf[start:dot]))
	if abbreviations[word] {
		return true
	}
	// Single capital initial, like "J. Smith".
	return dot-start == 1 && unicode.IsUpper(s.buf[start])
}

// softBoundary picks a comma, semicolon or space to break a long sentence.
func (s *Splitter) softBoundary() int {
	limit := min(len(s.buf), s.MaxRunes)
	for i := limit - 1; i > limit/3; i-- {
		switch s.buf[i] {
		case ',', ';', ':', '，', '、':
			return i + 1
		}
	}
	for i := limit - 1; i > limit/3; i-- {
		if unicode.IsSpace(s.buf[i]) {
			return i + 1
		}
	}
	return limit
}

// ---------------------------------------------------------------- cleaning

var (
	mdBold      = regexp.MustCompile(`\*\*([^*\n]+)\*\*|__([^_\n]+)__`)
	mdLink      = regexp.MustCompile(`\[([^\]]*)\]\([^)]*\)`)
	urlRe       = regexp.MustCompile(`https?://\S+`)
	stageDir    = regexp.MustCompile(`\*[^*\n]{1,40}\*|\((?i:laughs?|sighs?|giggles?|chuckles?|smiles?|grins?|winks?|nods?|pauses?|whispers?)[^)]{0,30}\)`)
	mdSymbols   = regexp.MustCompile("[*_`#>~|]+")
	listMarker  = regexp.MustCompile(`(?m)^\s*(?:[-+•]|\d+[.)])\s+`)
	spaceRe     = regexp.MustCompile(`\s+`)
	thinkBlocks = regexp.MustCompile(`(?s)<think>.*?</think>`)
)

// CleanForSpeech removes things that shouldn't be read aloud: Markdown,
// URLs, emoji, and stage directions such as "(laughs)".
func CleanForSpeech(s string) string {
	s = thinkBlocks.ReplaceAllString(s, " ")
	s = mdBold.ReplaceAllString(s, "$1$2")
	s = mdLink.ReplaceAllString(s, "$1")
	s = urlRe.ReplaceAllString(s, "")
	s = stageDir.ReplaceAllString(s, " ")
	s = listMarker.ReplaceAllString(s, "")
	s = mdSymbols.ReplaceAllString(s, " ")
	s = strings.Map(func(r rune) rune {
		if isEmojiRune(r) {
			return -1
		}
		return r
	}, s)
	s = spaceRe.ReplaceAllString(s, " ")
	return strings.TrimSpace(s)
}

// Speakable reports whether s has anything worth synthesising.
func Speakable(s string) bool {
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func isEmojiRune(r rune) bool {
	switch {
	case r >= 0x1F000 && r <= 0x1FAFF, // pictographs, emoticons, transport, supplemental
		r >= 0x2600 && r <= 0x27BF, // misc symbols, dingbats
		r >= 0x2B00 && r <= 0x2BFF, // arrows, stars
		r == 0x200D, r == 0xFE0F, r == 0x20E3,
		r >= 0xE0020 && r <= 0xE007F: // tags
		return true
	}
	return false
}

// LeadingEmoji splits a leading emoji (with its modifiers) off s.
func LeadingEmoji(s string) (emoji, rest string) {
	t := strings.TrimLeftFunc(s, unicode.IsSpace)
	i := 0
	for i < len(t) {
		r, size := utf8.DecodeRuneInString(t[i:])
		if !isEmojiRune(r) && !(r >= 0x1F3FB && r <= 0x1F3FF) {
			break
		}
		i += size
	}
	if i == 0 {
		return "", s
	}
	return t[:i], strings.TrimLeftFunc(t[i:], unicode.IsSpace)
}

// TruncateRunes shortens s to at most n bytes without splitting a rune.
func TruncateRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}
