package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// recordingModel answers deterministically from the request alone, so the same conversation gets
// the same replies in any process: a user message gets a read of big<N>.txt (N = user messages so
// far), a tool result gets "ok N", a summary request gets a summary. prompt_tokens is a quarter
// of the body's bytes, so the learned ratio is 0.25. Every chat request body is kept.
type recordingModel struct {
	mu     sync.Mutex
	bodies [][]byte
}

func (rm *recordingModel) take() [][]byte {
	rm.mu.Lock()
	defer rm.mu.Unlock()
	b := rm.bodies
	rm.bodies = nil
	return b
}

func (rm *recordingModel) server(t *testing.T) *httptest.Server {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(404)
			return
		}
		body, _ := io.ReadAll(r.Body)
		rm.mu.Lock()
		rm.bodies = append(rm.bodies, body)
		rm.mu.Unlock()
		var req struct {
			Messages []Message `json:"messages"`
		}
		json.Unmarshal(body, &req)
		users := 0
		for _, m := range req.Messages {
			if m.Role == "user" {
				users++
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(v any) {
			b, _ := json.Marshal(v)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		delta := func(d map[string]any) { send(map[string]any{"choices": []any{map[string]any{"delta": d}}}) }
		last := req.Messages[len(req.Messages)-1]
		switch {
		case strings.HasPrefix(req.Messages[0].Content, "You compact a long conversation"):
			delta(map[string]any{"content": "SUMMARY of the work so far"})
		case last.Role == "user" && !strings.HasPrefix(last.Content, compactHead):
			args, _ := json.Marshal(map[string]string{"path": fmt.Sprintf("big%d.txt", users%12)})
			delta(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("call_%d", users),
				"function": map[string]any{"name": "read", "arguments": string(args)}}}})
		default:
			delta(map[string]any{"content": fmt.Sprintf("ok %d", users)})
		}
		send(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": len(body) / 4, "completion_tokens": 5}})
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv
}

// cacheEnv is a harness home with a 100k context limit (pruning starts at 240 KB of tool output
// with the 0.25 ratio) and twelve 30 KB files to read.
func cacheEnv(t *testing.T, url string) *harnessEnv {
	h := newHarnessEnv(t, url)
	h.env = append(h.env, "HARNESS_TEST_NOW=2026-11-25T10:00:00-07:00")
	os.MkdirAll(filepath.Join(h.home, "config/harness"), 0o755)
	os.WriteFile(filepath.Join(h.home, "config/harness/config.json"), []byte(`{"context_limit":100000}`), 0o644)
	for i := range 12 {
		line := fmt.Sprintf("file %d: %s\n", i, strings.Repeat("abcdefghij", 6))
		os.WriteFile(filepath.Join(h.dir, fmt.Sprintf("big%d.txt", i)), []byte(strings.Repeat(line, 30<<10/len(line))), 0o644)
	}
	return h
}

// The same turns, once in one process (--input jsonl) and once in a new process per turn (-s),
// with pruning and a compaction along the way: every request must be byte-identical, so a
// provider's prompt cache works the same for Bottie's one-process-per-turn runs.
func TestCacheAcrossProcesses(t *testing.T) {
	var rm recordingModel
	srv := rm.server(t)
	const turns, compactAfter = 12, 9

	// One process.
	h1 := cacheEnv(t, srv.URL)
	cmd := h1.command("--json", "--input", "jsonl", "--session-id", "one", "--tools", "read")
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	next := readEvents(t, stdout)
	for i := 1; i <= turns; i++ { // queued: they run one after another
		fmt.Fprintf(stdin, `{"type":"user","text":"turn %d"}`+"\n", i)
		if i == compactAfter {
			io.WriteString(stdin, `{"type":"compact"}`+"\n")
		}
	}
	for range turns + 1 {
		if e := next("turn_done"); e["status"] != "completed" {
			t.Fatalf("turn: %v", e)
		}
	}
	stdin.Close()
	if e := next("done"); e["status"] != "completed" {
		t.Fatalf("done: %v", e)
	}
	cmd.Wait()
	single := rm.take()

	// A process per turn.
	h2 := h1 // the same folder: it is in the system prompt
	for i := 1; i <= turns; i++ {
		args := []string{"--json", "--tools", "read", "-p", fmt.Sprintf("turn %d", i)}
		if i == 1 {
			args = append(args, "--session-id", "two")
		} else {
			args = append(args, "-s", "two")
		}
		if out, err := h2.command(args...).Output(); err != nil {
			t.Fatalf("turn %d: %v\n%s", i, err, out)
		}
		if i == compactAfter {
			if out, err := h2.command("compact", "-s", "two", "--json").Output(); err != nil {
				t.Fatalf("compact: %v\n%s", err, out)
			}
		}
	}
	multi := rm.take()

	if len(single) != len(multi) {
		t.Fatalf("%d requests in one process, %d across processes", len(single), len(multi))
	}
	pruned, summarized := false, false
	for i := range single {
		if !bytes.Equal(single[i], multi[i]) {
			a, b := single[i], multi[i]
			j := 0
			for j < len(a) && j < len(b) && a[j] == b[j] {
				j++
			}
			t.Fatalf("request %d differs at byte %d:\n one process: %.200s\n per turn:    %.200s", i, j, a[j:], b[j:])
		}
		pruned = pruned || bytes.Contains(single[i], []byte(prunedStub))
		summarized = summarized || bytes.Contains(single[i], []byte("SUMMARY of the work"))
	}
	if !pruned || !summarized {
		t.Fatalf("the test didn't reach pruning (%v) and compaction (%v)", pruned, summarized)
	}
	// Between turns nothing before the new message changes: each turn's first request starts with
	// the previous turn's last request (minus its closing "]}"), except where pruning or the
	// compaction rewrote history.
	hits := 0
	for i := 1; i < len(multi); i++ {
		prev := multi[i-1]
		if bytes.HasPrefix(multi[i], prev[:len(prev)-2]) {
			hits++
		}
	}
	if hits < len(multi)*2/3 {
		t.Errorf("only %d of %d requests extend the one before", hits, len(multi)-1)
	}
}

// A session continued after midnight keeps its system prompt (the date in it is the session's);
// the model learns the new date from a note in the new message.
func TestCacheAcrossMidnight(t *testing.T) {
	var rm recordingModel
	srv := rm.server(t)
	h := cacheEnv(t, srv.URL)
	run := func(now string, args ...string) {
		cmd := h.command(append([]string{"--json", "--tools", "read"}, args...)...)
		cmd.Env = append(cmd.Env, "HARNESS_TEST_NOW="+now)
		if out, err := cmd.Output(); err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
	}
	run("2026-11-25T23:59:00-07:00", "--session-id", "night", "-p", "before midnight")
	day1 := rm.take()
	run("2026-11-26T00:01:00-07:00", "-s", "night", "-p", "after midnight")
	day2 := rm.take()
	last := day1[len(day1)-1]
	if !bytes.HasPrefix(day2[0], last[:len(last)-2]) {
		t.Fatalf("the request after midnight doesn't extend the one before:\n%.300s\n%.300s", last, day2[0])
	}
	var req struct{ Messages []Message }
	json.Unmarshal(day2[0], &req)
	if sys := req.Messages[0].Content; !strings.Contains(sys, "Date: Wed Nov 25 2026") {
		t.Errorf("system prompt date changed: %q", sys[strings.Index(sys, "Date:"):][:30])
	}
	if u := req.Messages[len(req.Messages)-1].Content; u != "[Today is Thu Nov 26 2026]\n\nafter midnight" {
		t.Errorf("new message: %q", u)
	}
	// Shown without the note.
	out, _ := h.command("sessions", "show", "night", "--json").Output()
	if bytes.Contains(out, []byte("Today is")) || !bytes.Contains(out, []byte(`"text":"after midnight"`)) {
		t.Errorf("sessions show: %s", out)
	}
	// A later turn the same day gets no second note.
	run("2026-11-26T09:00:00-07:00", "-s", "night", "-p", "morning")
	json.Unmarshal(rm.take()[0], &req)
	if u := req.Messages[len(req.Messages)-1].Content; u != "morning" {
		t.Errorf("second message that day: %q", u)
	}
}

// Changing what precedes the conversation (here AGENTS.md) is reported when a session goes on.
func TestPrefixChangedWarning(t *testing.T) {
	var rm recordingModel
	srv := rm.server(t)
	h := cacheEnv(t, srv.URL)
	evs, code := runJSONCmd(t, h, "", "--tools", "read", "--session-id", "p1", "-p", "one")
	if code != 0 || evs[0]["prefix_hash"] == "" {
		t.Fatalf("exit %d, start %v", code, evs[0])
	}
	evs, _ = runJSONCmd(t, h, "", "--tools", "read", "-s", "p1", "-p", "two")
	if firstEvent(evs, "warning") != nil {
		t.Fatalf("warning without a change: %v", firstEvent(evs, "warning"))
	}
	os.WriteFile(filepath.Join(h.dir, "AGENTS.md"), []byte("new rule"), 0o644)
	evs, _ = runJSONCmd(t, h, "", "--tools", "read,grep", "-s", "p1", "-p", "three")
	w := firstEvent(evs, "warning")
	if w == nil || w["code"] != "prefix_changed" || fmt.Sprint(w["what"]) != "[system agents_md tools]" {
		t.Fatalf("warning: %v", w)
	}
}

func countType(evs []event, typ string) int {
	n := 0
	for _, e := range evs {
		if e["type"] == typ {
			n++
		}
	}
	return n
}

// readEvents returns a function that reads the next event of a type from a running harness.
func readEvents(t *testing.T, r io.Reader) func(typ string) event {
	sc := bufio.NewScanner(r)
	sc.Buffer(nil, 1<<20)
	return func(typ string) event {
		t.Helper()
		for sc.Scan() {
			var e event
			if json.Unmarshal(sc.Bytes(), &e) != nil {
				t.Fatalf("not JSON: %s", sc.Bytes())
			}
			if e["type"] == typ {
				return e
			}
		}
		t.Fatalf("no %s event (end of output)", typ)
		return nil
	}
}
