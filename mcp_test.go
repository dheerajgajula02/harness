package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// The test binary doubles as a fake MCP server when HARNESS_FAKE_MCP is set.
func TestMain(m *testing.M) {
	if os.Getenv("HARNESS_FAKE_MCP") != "" {
		fakeMCPServer()
		return
	}
	if os.Getenv("HARNESS_RUN_MAIN") != "" { // the test binary runs as harness itself (events_test.go)
		if v := os.Getenv("HARNESS_TEST_NOW"); v != "" { // a fake clock (RFC 3339), running from there
			at, _ := time.Parse(time.RFC3339, v)
			t0 := time.Now()
			timeNow = func() time.Time { return at.Add(time.Since(t0)) }
		}
		if os.Getenv("HARNESS_TEST_FAST_RETRY") != "" {
			retryBase = time.Millisecond
		}
		main()
		return
	}
	os.Exit(m.Run())
}

func fakeMCPServer() {
	if f := os.Getenv("FAKE_MCP_STARTS"); f != "" { // count process starts
		fh, _ := os.OpenFile(f, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
		fmt.Fprintln(fh, os.Getpid())
		fh.Close()
	}
	in := bufio.NewScanner(os.Stdin)
	in.Buffer(make([]byte, 1<<20), 1<<20)
	out := bufio.NewWriter(os.Stdout)
	send := func(v any) {
		b, _ := json.Marshal(v)
		out.Write(append(b, '\n'))
		out.Flush()
	}
	for in.Scan() {
		var req struct {
			ID     *int            `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		if json.Unmarshal(in.Bytes(), &req) != nil || req.ID == nil {
			continue
		}
		reply := func(result any) { send(map[string]any{"jsonrpc": "2.0", "id": *req.ID, "result": result}) }
		switch req.Method {
		case "initialize":
			reply(map[string]any{"protocolVersion": mcpProtocol, "capabilities": map[string]any{"tools": map[string]any{}},
				"serverInfo": map[string]string{"name": "fake", "version": "1"}})
		case "tools/list":
			reply(map[string]any{"tools": []map[string]any{
				{"name": "echo", "description": "echo text", "inputSchema": map[string]any{"type": "object",
					"properties": map[string]any{"text": map[string]string{"type": "string"}}}},
				{"name": "fail", "description": "always errors"},
				{"name": "crash", "description": "exits"},
				{"name": "hang", "description": "never answers"},
				{"name": "ask", "description": "sends a request to the client first"},
				{"name": "huge", "description": "oversized message then a normal answer"},
			}})
		case "tools/call":
			var p struct {
				Name      string `json:"name"`
				Arguments struct {
					Text string `json:"text"`
				} `json:"arguments"`
			}
			json.Unmarshal(req.Params, &p)
			text := func(s string, isErr bool) map[string]any {
				return map[string]any{"content": []map[string]string{{"type": "text", "text": s}}, "isError": isErr}
			}
			switch p.Name {
			case "echo":
				reply(text("echo: "+p.Arguments.Text, false))
			case "fail":
				reply(text("bad input", true))
			case "crash":
				fmt.Fprintln(os.Stderr, "fake server panic: boom")
				os.Exit(3)
			case "hang":
			case "ask":
				send(map[string]any{"jsonrpc": "2.0", "id": 99, "method": "roots/list"})
				in.Scan() // the client's error reply
				reply(text("asked", false))
			case "huge":
				send(map[string]any{"jsonrpc": "2.0", "method": "notifications/message", "params": strings.Repeat("x", 9<<20)})
				reply(text("after huge", false))
			}
		}
	}
}

func mcpTestCfg(t *testing.T, idle int) (*Config, string) {
	t.Helper()
	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	starts := filepath.Join(dir, "starts")
	exe, _ := os.Executable()
	cfg := &Config{ConfigDir: filepath.Join(dir, "conf")}
	f := mcpFile{MCPServers: map[string]mcpServerConf{"fake": {Command: exe, TimeoutSecs: 2, IdleSecs: idle,
		Env: map[string]string{"HARNESS_FAKE_MCP": "1", "FAKE_MCP_STARTS": starts}}}}
	if err := writeMCPFile(cfg, f); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(stopAllMCP)
	return cfg, starts
}

func startCount(path string) int {
	b, _ := os.ReadFile(path)
	return strings.Count(string(b), "\n")
}

func quietUI() *UI { return &UI{} }

func TestMCPDiscoveryIsCached(t *testing.T) {
	cfg, starts := mcpTestCfg(t, 60)
	loadMCP(cfg, quietUI(), "")
	if len(mcpTools) != 6 || mcpTools[0].exposed != "mcp__fake__echo" {
		t.Fatalf("discovered %d tools: %+v", len(mcpTools), mcpTools)
	}
	if startCount(starts) != 1 || mcpServers[0].running() {
		t.Fatalf("discovery should start once and stop: starts=%d running=%v", startCount(starts), mcpServers[0].running())
	}
	fresh := map[string]string{}
	for _, tr := range mcpTools {
		fresh[tr.exposed] = string(tr.schema)
	}
	loadMCP(cfg, quietUI(), "")
	if startCount(starts) != 1 || len(mcpTools) != 6 {
		t.Fatalf("second load should use the cache without starting the server (starts=%d)", startCount(starts))
	}
	for _, tr := range mcpTools {
		if string(tr.schema) != fresh[tr.exposed] || !json.Valid(tr.schema) {
			t.Fatalf("cached schema of %s differs:\n%s\n%s", tr.exposed, tr.schema, fresh[tr.exposed])
		}
	}
	if mcpServers[0].tools[0].Description != "echo text" || mcpServers[0].tools[0].InputSchema != nil {
		t.Fatalf("tools kept for /tools: %+v", mcpServers[0].tools[0])
	}

	// An older cache (full tool list in the .json, no .schemas) is converted without starting the server.
	base := filepath.Join(mcpCacheDir(), "fake")
	f, _ := readMCPFile(cfg)
	old, _ := json.Marshal(map[string]any{"hash": confHash(f.MCPServers["fake"]), "tools": []map[string]any{
		{"name": "echo", "description": "echo text", "inputSchema": json.RawMessage("{\n  \"type\": \"object\"\n}")}}})
	os.WriteFile(base+".json", old, 0o644)
	os.Remove(base + ".schemas")
	loadMCP(cfg, quietUI(), "")
	if startCount(starts) != 1 || len(mcpTools) != 1 || !strings.Contains(string(mcpTools[0].schema), `"parameters":{"type":"object"}}}`) {
		t.Fatalf("old cache: starts=%d tools=%d %s", startCount(starts), len(mcpTools), mcpTools[0].schema)
	}
	if b, _ := os.ReadFile(base + ".schemas"); string(b) != string(mcpTools[0].schema) {
		t.Fatalf("old cache wasn't converted: %q", b)
	}
	// A damaged schemas file is never sent: the server is asked again.
	os.WriteFile(base+".schemas", []byte(strings.Replace(string(mcpTools[0].schema), "{", "[", 1)), 0o644)
	loadMCP(cfg, quietUI(), "")
	if startCount(starts) != 2 || len(mcpTools) != 6 {
		t.Fatalf("damaged cache should re-discover: starts=%d tools=%d", startCount(starts), len(mcpTools))
	}
	f, _ = readMCPFile(cfg) // changing the config invalidates the cache
	c := f.MCPServers["fake"]
	c.Args = []string{"-test.run=none"}
	f.MCPServers["fake"] = c
	writeMCPFile(cfg, f)
	loadMCP(cfg, quietUI(), "")
	if startCount(starts) != 3 {
		t.Fatalf("config change should re-discover (starts=%d)", startCount(starts))
	}
}

func TestMCPLazyStartAndIdleStop(t *testing.T) {
	cfg, starts := mcpTestCfg(t, 1)
	loadMCP(cfg, quietUI(), "")
	s := mcpServers[0]
	ctx := context.Background()
	for i := 0; i < 3; i++ {
		out, err := dispatchTool(ctx, "mcp__fake__echo", json.RawMessage(`{"text":"hi"}`))
		if err != nil || out != "echo: hi" {
			t.Fatalf("call %d: %q %v", i, out, err)
		}
	}
	if startCount(starts) != 2 || !s.running() { // 1 discovery + 1 for the calls
		t.Fatalf("calls should reuse one running server: starts=%d running=%v", startCount(starts), s.running())
	}
	pid := s.pid()
	time.Sleep(1500 * time.Millisecond)
	if s.running() || syscall.Kill(pid, 0) == nil {
		t.Fatal("server still running after idle timeout")
	}
	if out, err := dispatchTool(ctx, "mcp__fake__echo", json.RawMessage(`{"text":"again"}`)); err != nil || out != "echo: again" {
		t.Fatalf("restart after idle: %q %v", out, err)
	}
	if startCount(starts) != 3 {
		t.Fatalf("expected a restart, starts=%d", startCount(starts))
	}
}

func TestMCPFailures(t *testing.T) {
	cfg, _ := mcpTestCfg(t, 60)
	loadMCP(cfg, quietUI(), "")
	ctx := context.Background()
	if out, err := dispatchTool(ctx, "mcp__fake__fail", nil); err == nil || out != "bad input" {
		t.Errorf("isError result: %q %v", out, err)
	}
	if _, err := dispatchTool(ctx, "mcp__fake__crash", nil); err == nil || !strings.Contains(err.Error(), "boom") {
		t.Errorf("crash should report stderr: %v", err)
	}
	if out, err := dispatchTool(ctx, "mcp__fake__echo", json.RawMessage(`{"text":"back"}`)); err != nil || out != "echo: back" {
		t.Errorf("server should restart after a crash: %q %v", out, err)
	}
	start := time.Now()
	if _, err := dispatchTool(ctx, "mcp__fake__hang", nil); err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Errorf("hang should time out: %v", err)
	}
	if time.Since(start) > 4*time.Second || mcpServers[0].running() {
		t.Errorf("timeout took %s; running=%v", time.Since(start), mcpServers[0].running())
	}
	cctx, cancel := context.WithCancel(ctx)
	time.AfterFunc(200*time.Millisecond, cancel)
	if _, err := dispatchTool(cctx, "mcp__fake__hang", nil); err != context.Canceled || mcpServers[0].running() {
		t.Errorf("cancel: %v, running=%v", err, mcpServers[0].running())
	}
	if out, err := dispatchTool(ctx, "mcp__fake__ask", nil); err != nil || out != "asked" {
		t.Errorf("server-to-client request: %q %v", out, err)
	}
	if out, err := dispatchTool(ctx, "mcp__fake__huge", nil); err != nil || out != "after huge" {
		t.Errorf("oversized message should be skipped: %q %v", out, err)
	}
	pid := mcpServers[0].pid()
	stopAllMCP()
	time.Sleep(100 * time.Millisecond)
	if syscall.Kill(pid, 0) == nil {
		t.Error("stopAllMCP left the server running")
	}
	if _, err := dispatchTool(ctx, "mcp__nope__x", nil); err == nil {
		t.Error("unknown tool accepted")
	}
}

func TestSkillHeaderAndBody(t *testing.T) {
	dir := t.TempDir()
	cfg := &Config{ConfigDir: dir}
	write := func(name, content string) {
		os.MkdirAll(filepath.Join(dir, "skills", name), 0o755)
		os.WriteFile(filepath.Join(dir, "skills", name, "SKILL.md"), []byte(content), 0o644)
	}
	write("plain", "---\nname: plain\ndescription: Plain one-line description.\n---\n# Body\nDo the thing.\n")
	write("folded", "---\nname: folded\ndescription: >\n  First line\n  second line.\nother: x\n---\nBody")
	write("noheader", "Just text, no header.")
	os.WriteFile(filepath.Join(dir, "skills", "plain", "helper.sh"), []byte("echo hi"), 0o755)
	loadSkills(cfg)
	got := map[string]string{}
	for _, s := range skills {
		got[s.Name] = s.Desc
	}
	if got["plain"] != "Plain one-line description." || got["folded"] != "First line second line." {
		t.Fatalf("headers parsed wrong: %#v", got)
	}
	if _, ok := got["noheader"]; !ok {
		t.Fatalf("skill without a header should use its folder name: %#v", got)
	}
	body, err := runSkillTool(json.RawMessage(`{"name":"plain"}`))
	if err != nil || !strings.Contains(body, "Do the thing.") || strings.Contains(body, "description:") ||
		!strings.Contains(body, "helper.sh") {
		t.Fatalf("skill body: %q %v", body, err)
	}
	if _, err := runSkillTool(json.RawMessage(`{"name":"missing"}`)); err == nil || !strings.Contains(err.Error(), "plain") {
		t.Fatalf("missing skill should list available ones: %v", err)
	}
	if !strings.Contains(skillPromptSection(), "- folded: First line second line.") {
		t.Fatalf("prompt section: %q", skillPromptSection())
	}
	skills = nil
}

func TestMCPAddToFreshConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	cfg := &Config{ConfigDir: filepath.Join(dir, "conf")}
	t.Cleanup(stopAllMCP)
	exe, _ := os.Executable()
	os.Setenv("HARNESS_FAKE_MCP", "1")
	defer os.Unsetenv("HARNESS_FAKE_MCP")
	stdout := os.Stdout
	os.Stdout, _ = os.Open(os.DevNull)
	code := runMCPCommand(cfg, []string{"add", "fake", "--", exe})
	os.Stdout = stdout
	if code != 0 {
		t.Fatalf("add on a fresh install returned %d", code)
	}
	f, err := readMCPFile(cfg)
	if err != nil || f.MCPServers["fake"].Command != exe {
		t.Fatalf("not saved: %+v %v", f, err)
	}
}
