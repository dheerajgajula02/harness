package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// peakHeap runs f with harness's GC settings and returns how far the Go heap in use rose above
// where it started.
func peakHeap(f func()) uint64 {
	tuneMemory()
	runtime.GC()
	var ms0 runtime.MemStats
	runtime.ReadMemStats(&ms0)
	var peak atomic.Uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var ms runtime.MemStats
		for {
			runtime.ReadMemStats(&ms)
			if ms.HeapInuse > peak.Load() {
				peak.Store(ms.HeapInuse)
			}
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
			}
		}
	}()
	f()
	close(stop)
	<-done
	return peak.Load() - min(peak.Load(), ms0.HeapInuse)
}

func runCmd(t *testing.T, h *harnessEnv, args ...string) ([]map[string]any, *os.ProcessState) {
	t.Helper()
	cmd := h.command(args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %s", err, stderr.String())
	}
	var lines []map[string]any
	for _, l := range bytes.Split(bytes.TrimSpace(out), []byte("\n")) {
		if len(l) == 0 {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal(l, &m); err != nil {
			t.Fatalf("not JSON: %s", l)
		}
		lines = append(lines, m)
	}
	return lines, cmd.ProcessState
}

func TestSessionsShow(t *testing.T) {
	h := newHarnessEnv(t, "http://unused")
	cfg := &Config{DataDir: filepath.Join(h.home, "data/harness"), Model: "fake"}
	s := newSession(cfg, "show1")
	call := Message{Role: "assistant", Content: "let me look"}
	call.ToolCalls = []ToolCall{{ID: "c1", Type: "function"}}
	call.ToolCalls[0].Function.Name, call.ToolCalls[0].Function.Arguments = "bash", `{"command": "ls"}`
	for _, m := range []Message{{Role: "user", Content: "first question"}, call,
		{Role: "tool", ToolCallID: "c1", Content: strings.Repeat("y", 40<<10)}, {Role: "assistant", Content: "first answer"}} {
		s.Append(m)
	}
	s.Compact([]Message{{Role: "user", Content: compactHead + "SUMMARY" + compactFoot}, {Role: "assistant", Content: "first answer"}})
	s.Append(Message{Role: "user", Content: "second question"})
	s.Close()

	now, _ := runCmd(t, h, "sessions", "show", "show1", "--json")
	var roles []string
	for _, m := range now {
		roles = append(roles, m["role"].(string))
	}
	if strings.Join(roles, ",") != "user,assistant,user" || now[0]["compact_summary"] != true || now[0]["text"] != "SUMMARY" ||
		now[2]["text"] != "second question" || now[2]["ts"] == nil {
		t.Fatalf("default view: %v", now)
	}

	all, _ := runCmd(t, h, "sessions", "show", "--json", "--all", "show1")
	texts := []string{}
	for _, m := range all {
		texts = append(texts, fmt.Sprint(m["role"], ":", len(m["text"].(string))))
	}
	// user, assistant (tool call), tool (capped), assistant, summary, user: the kept answer once.
	if len(all) != 6 || all[4]["compact_summary"] != true || all[5]["text"] != "second question" {
		t.Fatalf("--all: %v", texts)
	}
	if tc := all[1]["tool_calls"].([]any)[0].(map[string]any); tc["name"] != "bash" || tc["input"].(map[string]any)["command"] != "ls" {
		t.Errorf("tool call: %v", tc)
	}
	if tool := all[2]; len(tool["text"].(string)) > eventOutputMax || tool["truncated"] != true || tool["tool_call_id"] != "c1" {
		t.Errorf("tool output not capped: %d bytes", len(tool["text"].(string)))
	}
}

func TestSessionsList(t *testing.T) {
	h := newHarnessEnv(t, "http://unused")
	cfg := &Config{DataDir: filepath.Join(h.home, "data/harness"), Model: "fake"}
	a := newSession(cfg, "a-old")
	a.Meta.Cwd = "/p1"
	a.Append(Message{Role: "user", Content: "old one"})
	a.Close()
	os.Chtimes(a.path, time.Now().Add(-time.Hour), time.Now().Add(-time.Hour))
	b := newSession(cfg, "b-new")
	b.Meta.Cwd = "/p2"
	b.Append(Message{Role: "user", Content: "new one"})
	b.Close()
	if err := b.Lock(); err != nil { // held by this process: in use for the child
		t.Fatal(err)
	}
	defer b.Release()

	list, _ := runCmd(t, h, "sessions", "--json")
	if len(list) != 2 || list[0]["id"] != "b-new" || list[1]["id"] != "a-old" {
		t.Fatalf("order: %v", list)
	}
	n := list[0]
	if n["cwd"] != "/p2" || n["title"] != "new one" || n["in_use"] != true || n["bytes"].(float64) <= 0 || n["model"] != "fake" {
		t.Errorf("entry: %v", n)
	}
	if ts, err := time.Parse(tsFormat, n["updated"].(string)); err != nil || time.Since(ts) > time.Minute {
		t.Errorf("updated %v", n["updated"])
	}
	if list[1]["in_use"] != false {
		t.Errorf("a-old in use")
	}
	if only, _ := runCmd(t, h, "sessions", "--json", "--cwd", "/p1"); len(only) != 1 || only[0]["id"] != "a-old" {
		t.Errorf("--cwd: %v", only)
	}
	if one, _ := runCmd(t, h, "sessions", "--json", "--limit", "1"); len(one) != 1 {
		t.Errorf("--limit: %v", one)
	}
}

// 2000 sessions: listing them all stays fast, and the Go heap stays small (measured in-process;
// the subprocess's RSS is logged, but the test binary is several MB bigger than harness, whose
// whole process peaks at ~8.5 MB on this listing).
func TestSessionsListMany(t *testing.T) {
	h := newHarnessEnv(t, "http://unused")
	dir := filepath.Join(h.home, "data/harness/sessions")
	os.MkdirAll(dir, 0o700)
	body := bytes.Repeat([]byte(`{"msg":{"role":"tool","content":"`+strings.Repeat("z", 2000)+`"},"ts":"2026-11-25T10:00:00.000Z"}`+"\n"), 20)
	for i := range 2000 {
		id := fmt.Sprintf("20261125-%06d-abc", i)
		head := fmt.Sprintf(`{"meta":{"id":%q,"cwd":"/proj/%d","model":"m","created":"2026-11-25T10:00:00Z","title":"session %d"},"ts":"2026-11-25T10:00:00.000Z"}`+"\n", id, i%7, i)
		os.WriteFile(filepath.Join(dir, id+".jsonl"), append([]byte(head), body...), 0o600)
	}
	start := time.Now()
	list, st := runCmd(t, h, "sessions", "--json")
	took := time.Since(start)
	rss := st.SysUsage().(*syscall.Rusage).Maxrss // KB
	t.Logf("2000 sessions (%d MB on disk): %v, test binary peak rss %.1f MB", 2000*len(body)>>20, took, float64(rss)/1024)
	if len(list) != 2000 {
		t.Fatalf("%d sessions listed", len(list))
	}
	if took > 3*time.Second {
		t.Errorf("too slow: %v", took)
	}
	peak := peakHeap(func() {
		stdout := os.Stdout
		os.Stdout, _ = os.Open(os.DevNull)
		defer func() { os.Stdout = stdout }()
		runSessionsCommand(&Config{DataDir: filepath.Join(h.home, "data/harness")}, []string{"--json"})
	})
	t.Logf("go heap rose by %.1f MB", float64(peak)/(1<<20))
	if peak > 3<<20 {
		t.Errorf("peak heap %.1f MB listing 2000 sessions", float64(peak)/(1<<20))
	}
}
