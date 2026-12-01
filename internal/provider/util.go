package provider

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"strings"
	"unicode/utf8"
)

func bytesReader(b []byte) io.Reader { return bytes.NewReader(b) }

// HTTPError builds an error from a non-2xx response, including a short,
// sanitised excerpt of the body. It never includes request headers, so API
// keys cannot leak into logs through it.
func HTTPError(resp *http.Response) error {
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
	msg := strings.TrimSpace(string(body))
	if !utf8.ValidString(msg) {
		msg = "(non-text body)"
	}
	msg = strings.Map(func(r rune) rune {
		if r < 0x20 && r != ' ' {
			return ' '
		}
		return r
	}, msg)
	return fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
}

// JoinURL joins a base URL and a path with exactly one slash between them.
func JoinURL(base, path string) string {
	return strings.TrimRight(base, "/") + "/" + strings.TrimLeft(path, "/")
}
