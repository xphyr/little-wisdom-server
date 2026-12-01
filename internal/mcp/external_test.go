package mcp

import (
	"context"
	"encoding/json"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"little-wisdom-server/internal/tools"
)

func TestServerConfigValidate(t *testing.T) {
	good := []ServerConfig{
		{Name: "files", Transport: "stdio", Command: "mcp-files"},
		{Name: "web_1", Transport: "http", URL: "https://example.com/mcp", Headers: map[string]string{"Authorization": "x"}},
	}
	for _, c := range good {
		if err := c.Validate(); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	bad := []ServerConfig{
		{Name: "", Transport: "stdio", Command: "x"},
		{Name: "has space", Transport: "stdio", Command: "x"},
		{Name: strings.Repeat("a", 33), Transport: "stdio", Command: "x"},
		{Name: "a", Transport: "stdio"},
		{Name: "a", Transport: "http", URL: "ftp://x"},
		{Name: "a", Transport: "http", URL: "/relative"},
		{Name: "a", Transport: "http", URL: "http://x", Command: "y"},
		{Name: "a", Transport: "stdio", Command: "x", URL: "http://x"},
		{Name: "a", Transport: "ws", URL: "http://x"},
		{Name: "a", Transport: "stdio", Command: "x", TimeoutSeconds: -1},
	}
	for _, c := range bad {
		if err := c.Validate(); err == nil {
			t.Errorf("%+v: expected error", c)
		}
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func findTool(list []tools.Tool, name string) (tools.Tool, bool) {
	i := slices.IndexFunc(list, func(t tools.Tool) bool { return t.Name == name })
	if i < 0 {
		return tools.Tool{}, false
	}
	return list[i], true
}

func TestManagerStdio(t *testing.T) {
	exe, _ := os.Executable()
	cfgs := []ServerConfig{
		{Name: "fake", Transport: "stdio", Command: exe, Env: map[string]string{fakeEnvVar: "1"},
			AllowedTools: []string{"echo", "fail", "exit"}},
		{Name: "off", Transport: "stdio", Command: exe, Disabled: true},
		{Name: "fake", Transport: "stdio", Command: exe}, // duplicate: skipped
		{Name: "bad name", Transport: "stdio", Command: exe},
	}
	m := NewManager(cfgs, ClientInfo{Name: "t", Version: "0"}, nil)
	m.minBackoff = 20 * time.Millisecond
	m.Start(context.Background())
	defer m.Close()

	waitFor(t, "connect", func() bool { return len(m.Tools()) == 3 })
	list := m.Tools()
	echo, ok := findTool(list, "fake__echo")
	if !ok || echo.Source != "fake" {
		t.Fatalf("tools %+v", list)
	}
	if _, ok := findTool(list, "fake__env"); ok {
		t.Fatal("allowed_tools filter not applied")
	}
	if !json.Valid(echo.Schema) || !strings.Contains(string(echo.Schema), `"properties"`) {
		t.Fatalf("schema not normalized: %s", echo.Schema)
	}

	ctx := ctxT(t)
	out, err := echo.Call(ctx, json.RawMessage(`{"x":"y"}`))
	if err != nil || out != `{"x":"y"}` {
		t.Fatalf("echo: %q %v", out, err)
	}
	fail, _ := findTool(list, "fake__fail")
	if _, err := fail.Call(ctx, nil); err == nil || err.Error() != "boom" {
		t.Fatalf("fail: want boom error, got %v", err)
	}

	st := m.Status()
	if len(st) != 2 || st[0].Name != "fake" || !st[0].Connected || st[0].Tools != 3 || !st[1].Disabled || st[1].Connected {
		t.Fatalf("status %+v", st)
	}

	// Kill the server: it must be marked disconnected, then reconnect.
	exitTool, _ := findTool(list, "fake__exit")
	go exitTool.Call(ctx, nil)
	waitFor(t, "disconnect", func() bool { return !m.Status()[0].Connected })
	waitFor(t, "reconnect", func() bool { return m.Status()[0].Connected })
	out, err = echo.Call(ctx, json.RawMessage(`{}`)) // old closure, new client
	if err != nil || out != `{}` {
		t.Fatalf("echo after reconnect: %q %v", out, err)
	}
}

func TestManagerHTTPAndRetry(t *testing.T) {
	fake := &httpFake{}
	srv := httptest.NewServer(fake)
	defer srv.Close()
	cfgs := []ServerConfig{
		{Name: "remote", Transport: "http", URL: srv.URL},
		{Name: "down", Transport: "http", URL: "http://127.0.0.1:1/mcp"},
	}
	m := NewManager(cfgs, ClientInfo{}, nil)
	m.minBackoff = 10 * time.Millisecond
	m.maxBackoff = 20 * time.Millisecond
	m.Start(context.Background())
	defer m.Close()

	waitFor(t, "remote tools", func() bool { return len(m.Tools()) == 2 })
	if _, ok := findTool(m.Tools(), "remote__a"); !ok {
		t.Fatal("missing remote__a")
	}
	waitFor(t, "down error", func() bool { return m.Status()[1].LastError != "" })
	if m.Status()[1].Connected {
		t.Fatal("down server reported connected")
	}
}

func TestManagerCloseWithoutStart(t *testing.T) {
	m := NewManager(nil, ClientInfo{}, nil)
	if err := m.Close(); err != nil {
		t.Fatal(err)
	}
	if len(m.Tools()) != 0 || len(m.Status()) != 0 {
		t.Fatal("expected empty manager")
	}
}
