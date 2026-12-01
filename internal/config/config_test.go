package config

import (
	"strings"
	"testing"
	"time"
)

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

const minimal = `{
  // comments are allowed
  "server": {"public_url": "http://192.168.1.10:8000"},
  /* block comment */
  "llm": {"type": "openai", "model": "x", "api_key": "${KEY}"},
  "asr": {"type": "openai"},
  "tts": {"type": "openai"},
  "session": {"idle_timeout": "45s"}
}`

func TestParseMinimal(t *testing.T) {
	c, err := Parse([]byte(minimal), env(map[string]string{"KEY": `sk-"quoted"`}))
	if err != nil {
		t.Fatal(err)
	}
	if c.Session.IdleTimeout.Duration != 45*time.Second || c.Server.Listen != ":8000" || c.VAD.Type != "energy" {
		t.Fatalf("defaults not applied: %+v", c.Session)
	}
	// Env values are substituted as data, never as JSON.
	if !strings.Contains(string(c.LLM.Options), `sk-\"quoted\"`) {
		t.Fatalf("api key not substituted safely: %s", c.LLM.Options)
	}
}

func TestParseErrors(t *testing.T) {
	cases := map[string]string{
		"missing env":   minimal,
		"unknown field": strings.Replace(minimal, `"session"`, `"sesion"`, 1),
		"localhost":     strings.Replace(minimal, "192.168.1.10", "localhost", 1),
		"bad path":      strings.Replace(minimal, `"public_url": "http://192.168.1.10:8000"`, `"public_url": "http://192.168.1.10:8000", "ota_path": "../x"`, 1),
		"bad rate":      strings.Replace(minimal, `"45s"`, `"45s", "downlink_sample_rate": 22050`, 1),
		"no llm":        strings.Replace(minimal, `"type": "openai", "model"`, `"model"`, 1),
	}
	for name, in := range cases {
		lookup := env(map[string]string{"KEY": "k"})
		if name == "missing env" {
			lookup = env(nil)
		}
		if _, err := Parse([]byte(in), lookup); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestStripCommentsKeepsStrings(t *testing.T) {
	out, err := StripComments([]byte(`{"url":"http://x//y","s":"/* no */"} // tail`))
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != `{"url":"http://x//y","s":"/* no */"} ` {
		t.Fatalf("%q", out)
	}
}
