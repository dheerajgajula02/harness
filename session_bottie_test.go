package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestSessionIDsUnique(t *testing.T) {
	seen := map[string]bool{}
	for range 20 {
		id := newSessionID()
		if seen[id] || !validSessionID(id) {
			t.Fatalf("id %q repeated or invalid", id)
		}
		seen[id] = true
	}
	for _, bad := range []string{"", "../x", "a/b", ".hidden", "-x", "a b"} {
		if validSessionID(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

// runJSONCmd runs harness --json with args and returns its events and exit code.
func runJSONCmd(t *testing.T, h *harnessEnv, dir string, args ...string) ([]event, int) {
	t.Helper()
	cmd := h.command(append([]string{"--json"}, args...)...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	code := 0
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	return parseEvents(t, out), code
}

func TestSessionIDAndCwd(t *testing.T) {
	srv, _ := scriptedModel(t, fakeReply{bash: "pwd"}, fakeReply{text: "first"}, fakeReply{bash: "pwd"}, fakeReply{text: "second"})
	h := newHarnessEnv(t, srv.URL)
	proj := filepath.Join(h.home, "proj")
	os.MkdirAll(proj, 0o755)

	evs, code := runJSONCmd(t, h, "", "--session-id", "bottie-1", "--cwd", proj, "-p", "hello")
	if code != 0 || evs[0]["session_id"] != "bottie-1" || evs[0]["cwd"] != proj {
		t.Fatalf("exit %d, start %v", code, evs[0])
	}
	if out := firstEvent(evs, "tool_result")["output"].(string); !strings.Contains(out, proj) {
		t.Errorf("tool ran in %q, want %s", out, proj)
	}
	// The same id again is refused.
	if evs, code := runJSONCmd(t, h, "", "--session-id", "bottie-1", "-p", "x"); code != 1 || !strings.Contains(evs[len(evs)-1]["error"].(string), "exists") {
		t.Errorf("reused id: exit %d, %v", code, evs[len(evs)-1])
	}
	// -s from another directory runs in the session's folder.
	evs, code = runJSONCmd(t, h, h.home, "-s", "bottie-1", "-p", "again")
	if code != 0 || evs[0]["cwd"] != proj || evs[0]["resumed"] != true {
		t.Fatalf("exit %d, start %v", code, evs[0])
	}
	if out := firstEvent(evs, "tool_result")["output"].(string); !strings.Contains(out, proj) {
		t.Errorf("resumed tool ran in %q, want %s", out, proj)
	}
	// Every record has a timestamp; the lock file is gone after a clean exit.
	f, _ := os.Open(filepath.Join(h.home, "data/harness/sessions/bottie-1.jsonl"))
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		var r sessionRecord
		if json.Unmarshal(sc.Bytes(), &r) != nil || r.TS == "" {
			t.Errorf("record without ts: %s", sc.Bytes())
		}
	}
	if _, err := os.Stat(filepath.Join(h.home, "data/harness/sessions/bottie-1.lock")); err == nil {
		t.Error("lock file left after a clean exit")
	}
}

func TestSessionLoadsWithoutTimestamps(t *testing.T) {
	cfg := Config{DataDir: t.TempDir()}
	os.MkdirAll(sessionsDir(&cfg), 0o700)
	os.WriteFile(sessionPath(&cfg, "old"), []byte(`{"meta":{"id":"old","cwd":"/","model":"m","created":"2026-01-01T00:00:00Z"}}
{"msg":{"role":"user","content":"hi"}}
{"msg":{"role":"assistant","content":"hello"}}
`), 0o600)
	s, h, err := loadSession(&cfg, "old")
	if err != nil || len(h) != 2 || s.Meta.ID != "old" {
		t.Fatalf("%v %v", err, h)
	}
}

// blockingModel answers its first request only after release is closed (later ones at once).
func blockingModel(t *testing.T) (*httptest.Server, chan struct{}, chan struct{}) {
	release, started := make(chan struct{}), make(chan struct{}, 10)
	var asked atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if asked.CompareAndSwap(false, true) {
			started <- struct{}{}
			select {
			case <-release:
			case <-r.Context().Done():
				return
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	t.Cleanup(func() { close(release); srv.Close() })
	// A send on release lets the first request go on; closing it (at cleanup) too.
	return srv, release, started
}

func TestSessionLock(t *testing.T) {
	srv, _, started := blockingModel(t)
	h := newHarnessEnv(t, srv.URL)
	sdir := filepath.Join(h.home, "data/harness/sessions")
	os.MkdirAll(sdir, 0o700)
	os.WriteFile(filepath.Join(sdir, "s1.jsonl"), []byte(`{"meta":{"id":"s1","cwd":"`+h.dir+`","model":"fake","created":"2026-01-01T00:00:00Z"}}`+"\n"), 0o600)

	first := h.command("--json", "-s", "s1", "-p", "one")
	first.Stdout = io.Discard
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	defer first.Process.Kill()
	select {
	case <-started: // it holds the lock and waits for the model
	case <-time.After(10 * time.Second):
		t.Fatal("first run never asked the model")
	}
	evs, code := runJSONCmd(t, h, "", "-s", "s1", "-p", "two")
	d := evs[len(evs)-1]
	if code != 3 || d["error"] != "session in use" || d["pid"] != float64(first.Process.Pid) {
		t.Fatalf("second run: exit %d, done %v (first pid %d)", code, d, first.Process.Pid)
	}
	if in, pid := sessionInUse(&Config{DataDir: filepath.Join(h.home, "data/harness")}, "s1"); !in || pid != first.Process.Pid {
		t.Errorf("sessionInUse = %v %d", in, pid)
	}
	first.Process.Signal(syscall.SIGKILL)
	first.Wait()
	evs, code = runJSONCmd(t, h, "", "-s", "s1", "-p", "three")
	if code != 0 || evs[len(evs)-1]["status"] != "completed" {
		t.Fatalf("after kill -9: exit %d, done %v", code, evs[len(evs)-1])
	}
}

func TestFork(t *testing.T) {
	var lastReq atomic_string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		lastReq.set(string(b))
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"reply\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	h := newHarnessEnv(t, srv.URL)
	if _, code := runJSONCmd(t, h, "", "--session-id", "orig", "-p", "remember the word pineapple"); code != 0 {
		t.Fatal("first run failed")
	}
	evs, code := runJSONCmd(t, h, "", "--fork", "orig", "-p", "what was the word?")
	st := evs[0]
	if code != 0 || st["forked_from"] != "orig" || st["session_id"] == "orig" || st["session_id"] == "" {
		t.Fatalf("exit %d, start %v", code, st)
	}
	if !strings.Contains(lastReq.get(), "pineapple") {
		t.Error("the fork didn't carry the conversation")
	}
	// A fork into another folder runs there and remembers it.
	other := filepath.Join(h.home, "other")
	os.MkdirAll(other, 0o755)
	evs, code = runJSONCmd(t, h, "", "--fork", "orig", "--session-id", "moved", "--cwd", other, "-p", "x")
	if code != 0 || evs[0]["cwd"] != other {
		t.Fatalf("fork --cwd: exit %d, start %v", code, evs[0])
	}
	if evs, _ := runJSONCmd(t, h, h.home, "-s", "moved", "-p", "y"); evs[0]["cwd"] != other {
		t.Errorf("the fork forgot its folder: %v", evs[0])
	}
	// The original is unchanged: 1 meta + 2 messages + the turn's stat.
	b, _ := os.ReadFile(filepath.Join(h.home, "data/harness/sessions/orig.jsonl"))
	if n := bytes.Count(b, []byte("\n")); n != 4 {
		t.Errorf("original has %d lines", n)
	}
}

type atomic_string struct {
	mu sync.Mutex
	s  string
}

func (a *atomic_string) set(s string) { a.mu.Lock(); a.s = s; a.mu.Unlock() }
func (a *atomic_string) get() string  { a.mu.Lock(); defer a.mu.Unlock(); return a.s }
