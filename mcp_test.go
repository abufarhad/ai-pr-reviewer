package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestParseTarget(t *testing.T) {
	cases := []struct {
		repo, pr, owner, name string
		n                     int
	}{
		{"", `"https://github.com/acme/ms-order/pull/42"`, "acme", "ms-order", 42},
		{"", `"acme/ms-order#7"`, "acme", "ms-order", 7},
		{"acme/api", `"#12"`, "acme", "api", 12},
		{"acme/api", `12`, "acme", "api", 12},
	}
	for _, c := range cases {
		o, r, n, err := parseTarget(c.repo, json.RawMessage(c.pr))
		if err != nil || o != c.owner || r != c.name || n != c.n {
			t.Errorf("parseTarget(%q,%s) = %s %s %d %v", c.repo, c.pr, o, r, n, err)
		}
	}
	if _, _, _, err := parseTarget("", json.RawMessage(`"12"`)); err == nil {
		t.Error("expected error without repo")
	}
}

func TestStdioHandshake(t *testing.T) {
	in := strings.Join([]string{
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"t","version":"1"}}}`,
		`{"jsonrpc":"2.0","method":"notifications/initialized"}`,
		`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`,
		`{"jsonrpc":"2.0","id":3,"method":"tools/call","params":{"name":"review_pr","arguments":{"pr":"not a pr"}}}`,
		`{"jsonrpc":"2.0","id":4,"method":"nope"}`,
	}, "\n") + "\n"
	var out bytes.Buffer
	s := &mcpServer{cfg: Config{}, gh: NewGitHub("http://127.0.0.1:1", "")}
	if err := s.serveStdio(strings.NewReader(in), &out); err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(out.String()), "\n")
	if len(lines) != 4 {
		t.Fatalf("want 4 responses (notification has none), got %d:\n%s", len(lines), out.String())
	}
	byID := map[string]map[string]any{}
	for _, l := range lines {
		var m map[string]any
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			t.Fatal(err)
		}
		byID[string(mustJSON(m["id"]))] = m
	}
	if v := byID["1"]["result"].(map[string]any)["protocolVersion"]; v != "2025-06-18" {
		t.Errorf("protocolVersion = %v", v)
	}
	if tools := byID["2"]["result"].(map[string]any)["tools"].([]any); len(tools) != 3 {
		t.Errorf("tools = %d", len(tools))
	}
	if !byID["3"]["result"].(map[string]any)["isError"].(bool) {
		t.Error("bad pr should be a tool error")
	}
	if byID["4"]["error"] == nil {
		t.Error("unknown method should be an rpc error")
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }
