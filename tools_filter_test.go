package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
)

// toolRecorder is a model that records the tool names of each request and calls tool (with
// args) until it has done so calls times, then answers "done".
type toolRecorder struct {
	mu    sync.Mutex
	tools [][]string
	sys   []string
}

func newToolRecorder(t *testing.T, tool, args string, calls int) (*httptest.Server, *toolRecorder) {
	rec := &toolRecorder{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Tools []struct {
				Function struct{ Name string } `json:"function"`
			} `json:"tools"`
			Messages []Message `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		var names []string
		for _, t := range req.Tools {
			names = append(names, t.Function.Name)
		}
		rec.mu.Lock()
		rec.tools = append(rec.tools, names)
		rec.sys = append(rec.sys, req.Messages[0].Content)
		n := len(rec.tools)
		rec.mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		if n <= calls {
			a, _ := json.Marshal(args)
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c%d\",\"function\":{\"name\":%q,\"arguments\":%s}}]}}]}\n\n", n, tool, a)
		} else {
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\n")
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv, rec
}

func TestReadonlyTools(t *testing.T) {
	srv, rec := newToolRecorder(t, "bash", `{"command":"touch /tmp/should-not-exist"}`, 1)
	h := newHarnessEnv(t, srv.URL)
	evs, code := runJSONCmd(t, h, "", "--readonly", "-p", "look around")
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := rec.tools[0]; !slices.Equal(got, []string{"read", "grep", "glob"}) {
		t.Errorf("tools offered: %v", got)
	}
	if !strings.Contains(rec.sys[0], "read-only") {
		t.Error("the system prompt doesn't say the run is read-only")
	}
	tr := firstEvent(evs, "tool_result")
	if tr["is_error"] != true || !strings.Contains(tr["output"].(string), "not available") {
		t.Errorf("bash in a read-only run: %v", tr)
	}
}

func TestToolsFlag(t *testing.T) {
	srv, rec := newToolRecorder(t, "", "", 0)
	h := newHarnessEnv(t, srv.URL)
	if _, code := runJSONCmd(t, h, "", "--tools", "bash,read", "-p", "x"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	if got := rec.tools[0]; !slices.Equal(got, []string{"bash", "read"}) {
		t.Errorf("tools offered: %v", got)
	}
	if evs, code := runJSONCmd(t, h, "", "--tools", "bash,teleport", "-p", "x"); code != 1 || !strings.Contains(evs[len(evs)-1]["error"].(string), "teleport") {
		t.Errorf("unknown tool: exit %d", code)
	}
}

func TestMaxSteps(t *testing.T) {
	srv, rec := newToolRecorder(t, "bash", `{"command":"echo hi"}`, 100)
	h := newHarnessEnv(t, srv.URL)
	evs, code := runJSONCmd(t, h, "", "--max-steps", "3", "-p", "loop")
	d := evs[len(evs)-1]
	if code != 0 || d["status"] != "step_limit" || d["steps"] != 3.0 || len(rec.tools) != 3 {
		t.Errorf("exit %d, done %v, %d requests", code, d, len(rec.tools))
	}
}

func TestNoMCPNoSkills(t *testing.T) {
	srv, rec := newToolRecorder(t, "", "", 0)
	h := newHarnessEnv(t, srv.URL)
	cfgDir := filepath.Join(h.home, "config/harness")
	os.MkdirAll(filepath.Join(cfgDir, "skills/demo"), 0o755)
	os.WriteFile(filepath.Join(cfgDir, "skills/demo/SKILL.md"), []byte("---\nname: demo\ndescription: a demo skill\n---\nbody\n"), 0o644)
	conf, _ := json.Marshal(map[string]any{"mcpServers": map[string]any{"fake": map[string]any{
		"command": os.Args[0], "env": map[string]string{"HARNESS_FAKE_MCP": "1"}}}})
	os.WriteFile(filepath.Join(cfgDir, "mcp.json"), conf, 0o644)

	if _, code := runJSONCmd(t, h, "", "-p", "x"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	rec.mu.Lock()
	all := rec.tools[0]
	rec.mu.Unlock()
	if !slices.Contains(all, "skill") || !slices.ContainsFunc(all, func(n string) bool { return strings.Contains(n, "echo") }) {
		t.Fatalf("with skills and MCP configured: %v", all)
	}
	if _, code := runJSONCmd(t, h, "", "--no-mcp", "--no-skills", "-p", "x"); code != 0 {
		t.Fatalf("exit %d", code)
	}
	rec.mu.Lock()
	got := rec.tools[1]
	rec.mu.Unlock()
	if !slices.Equal(got, []string{"bash", "read", "write", "edit", "grep", "glob"}) {
		t.Errorf("--no-mcp --no-skills: %v", got)
	}
}
