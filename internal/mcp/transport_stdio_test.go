package mcp

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

func stdioFakeConfig(t *testing.T) StdioConfig {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return StdioConfig{Command: exe, Env: map[string]string{fakeEnvVar: "1", "CUSTOM_VAR": "custom"}}
}

func TestStdioTransportEnvIsolation(t *testing.T) {
	t.Setenv("LW_SECRET_SENTINEL", "do-not-leak")
	tr, err := NewStdioTransport(stdioFakeConfig(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(tr, nil)
	defer c.Close()
	ctx := ctxT(t)
	if _, err := c.Initialize(ctx, ClientInfo{Name: "t", Version: "0"}); err != nil {
		t.Fatal(err)
	}
	get := func(name string) string {
		r, err := c.CallTool(ctx, "env", json.RawMessage(`{"name":"`+name+`"}`))
		if err != nil {
			t.Fatal(err)
		}
		return r.Text()
	}
	if v := get("LW_SECRET_SENTINEL"); v != "" {
		t.Fatalf("child saw parent secret %q", v)
	}
	if v := get("CUSTOM_VAR"); v != "custom" {
		t.Fatalf("configured env not passed: %q", v)
	}
	if os.Getenv("PATH") != "" && get("PATH") != os.Getenv("PATH") {
		t.Fatal("PATH not passed through")
	}
}

func TestMinimalEnv(t *testing.T) {
	t.Setenv("PATH", "/bin")
	t.Setenv("LW_SECRET_SENTINEL", "x")
	env := MinimalEnv(map[string]string{"PATH": "/override", "A": "b"})
	if !slices.Contains(env, "PATH=/override") || !slices.Contains(env, "A=b") {
		t.Fatalf("env %v", env)
	}
	for _, e := range env {
		if strings.HasPrefix(e, "LW_SECRET_SENTINEL=") {
			t.Fatal("secret leaked")
		}
		k, _, _ := strings.Cut(e, "=")
		if k != "PATH" && k != "HOME" && k != "LANG" && k != "TZ" && k != "A" {
			t.Fatalf("unexpected var %s", k)
		}
	}
}

func TestStdioTransportCloseKillsProcess(t *testing.T) {
	tr, err := NewStdioTransport(stdioFakeConfig(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(tr, nil)
	pid := tr.Pid()
	if err := c.Close(); err != nil {
		t.Fatal(err)
	}
	// Signal 0 checks existence; the process must be gone (and reaped).
	deadline := time.Now().Add(3 * time.Second)
	for syscall.Kill(pid, 0) == nil {
		if time.Now().After(deadline) {
			t.Fatal("process still alive after Close")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestStdioTransportProcessExit(t *testing.T) {
	tr, err := NewStdioTransport(stdioFakeConfig(t), nil)
	if err != nil {
		t.Fatal(err)
	}
	c := NewClient(tr, nil)
	defer c.Close()
	go c.CallTool(ctxT(t), "exit", nil)
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("client not done after server exit")
	}
}

func TestStdioTransportBadCommand(t *testing.T) {
	if _, err := NewStdioTransport(StdioConfig{Command: "/nonexistent/mcp-server"}, nil); err == nil {
		t.Fatal("expected error")
	}
	if _, err := NewStdioTransport(StdioConfig{}, nil); err == nil {
		t.Fatal("expected error for empty command")
	}
}
