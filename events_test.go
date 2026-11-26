package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// fakeReply is one scripted model response: an HTTP error, or a stream of reasoning, text and
// one optional bash tool call.
type fakeReply struct {
	status    int // non-200: send body as the error
	body      string
	reasoning string
	text      string
	bash      string // command for a bash tool call
	cached    int
}

// scriptedModel serves replies in order; past the end it answers "done".
func scriptedModel(t *testing.T, replies ...fakeReply) (*httptest.Server, *atomic.Int32) {
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		i := int(n.Add(1)) - 1
		rep := fakeReply{text: "done"}
		if i < len(replies) {
			rep = replies[i]
		}
		if rep.status != 0 {
			w.WriteHeader(rep.status)
			io.WriteString(w, rep.body)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(v any) {
			b, _ := json.Marshal(v)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		delta := func(d map[string]any) { send(map[string]any{"choices": []any{map[string]any{"delta": d}}}) }
		if rep.reasoning != "" {
			delta(map[string]any{"reasoning_content": rep.reasoning})
		}
		for _, part := range strings.SplitAfter(rep.text, " ") { // streamed in pieces
			if part != "" {
				delta(map[string]any{"content": part})
			}
		}
		if rep.bash != "" {
			args, _ := json.Marshal(map[string]string{"command": rep.bash})
			delta(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": fmt.Sprintf("call_%d", i),
				"function": map[string]any{"name": "bash", "arguments": string(args)}}}})
		}
		send(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 100 + i, "completion_tokens": 10,
			"prompt_tokens_details": map[string]any{"cached_tokens": rep.cached}}})
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

// harnessEnv is a private config/data home pointing at the fake model.
type harnessEnv struct {
	home, dir string // XDG base and the working directory
	env       []string
}

func newHarnessEnv(t *testing.T, srvURL string) *harnessEnv {
	home := t.TempDir()
	dir := filepath.Join(home, "work")
	os.MkdirAll(dir, 0o755)
	return &harnessEnv{home: home, dir: dir, env: append(os.Environ(),
		"HARNESS_RUN_MAIN=1", "XDG_DATA_HOME="+home+"/data", "XDG_CONFIG_HOME="+home+"/config", "XDG_CACHE_HOME="+home+"/cache",
		"HARNESS_BASE_URL="+srvURL, "HARNESS_API_KEY=x", "HARNESS_MODEL=fake", "HARNESS_SEARXNG_URL=")}
}

// command runs the test binary as harness with args.
func (h *harnessEnv) command(args ...string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], args...)
	cmd.Env, cmd.Dir = h.env, h.dir
	return cmd
}

type event map[string]any

// parseEvents checks that every line is one JSON event with type, increasing seq and a ts.
func parseEvents(t *testing.T, out []byte) []event {
	t.Helper()
	var evs []event
	for i, line := range bytes.Split(bytes.TrimRight(out, "\n"), []byte("\n")) {
		var e event
		if err := json.Unmarshal(line, &e); err != nil {
			t.Fatalf("line %d is not JSON: %v: %s", i+1, err, line)
		}
		if seq, _ := e["seq"].(float64); int(seq) != i+1 {
			t.Fatalf("line %d: seq %v, want %d", i+1, e["seq"], i+1)
		}
		ts, _ := e["ts"].(string)
		if _, err := time.Parse("2006-01-02T15:04:05.000Z07:00", ts); err != nil {
			t.Fatalf("line %d: bad ts %q", i+1, ts)
		}
		if e["type"] == nil {
			t.Fatalf("line %d: no type", i+1)
		}
		evs = append(evs, e)
	}
	if len(evs) < 2 || evs[0]["type"] != "start" || evs[len(evs)-1]["type"] != "done" {
		t.Fatalf("want start first and done last, got:\n%s", out)
	}
	return evs
}

func firstEvent(evs []event, typ string) event {
	for _, e := range evs {
		if e["type"] == typ {
			return e
		}
	}
	return nil
}

func TestJSONEvents(t *testing.T) {
	srv, _ := scriptedModel(t,
		fakeReply{reasoning: "hmm", text: "Looking at it", bash: "echo hi; echo oops >&2", cached: 7},
		fakeReply{text: "All done."},
	)
	h := newHarnessEnv(t, srv.URL)
	var stderr bytes.Buffer
	cmd := h.command("--json", "--json-reasoning", "-p", "go")
	cmd.Env = append(cmd.Env, "HARNESS_SEARXNG_URL=ftp://bad") // -> a warning event
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v\nstderr: %s\nstdout: %s", err, stderr.String(), out)
	}
	evs := parseEvents(t, out)
	for _, typ := range []string{"start", "warning", "reasoning", "text", "assistant", "tool_call", "tool_result", "usage", "done"} {
		if firstEvent(evs, typ) == nil {
			t.Errorf("no %s event", typ)
		}
	}
	st := evs[0]
	if st["session_id"] == "" || st["resumed"] != false || st["model"] != "fake" || st["cwd"] != h.dir {
		t.Errorf("start: %v", st)
	}
	tc := firstEvent(evs, "tool_call")
	if in, _ := tc["input"].(map[string]any); in["command"] != "echo hi; echo oops >&2" || tc["name"] != "bash" {
		t.Errorf("tool_call: %v", tc)
	}
	tr := firstEvent(evs, "tool_result")
	if tr["id"] != tc["id"] || !strings.Contains(tr["output"].(string), "hi") || tr["is_error"] != false || tr["truncated"] != false {
		t.Errorf("tool_result: %v", tr)
	}
	var text strings.Builder
	var assistants []string
	usages := 0
	for _, e := range evs {
		switch e["type"] {
		case "text":
			text.WriteString(e["delta"].(string))
		case "assistant":
			assistants = append(assistants, e["text"].(string))
		case "usage":
			usages++
		}
	}
	if text.String() != "Looking at itAll done." || strings.Join(assistants, "|") != "Looking at it|All done." {
		t.Errorf("text %q, assistants %q", text.String(), assistants)
	}
	if usages != 2 {
		t.Errorf("%d usage events", usages)
	}
	if u := firstEvent(evs, "usage"); u["cached_tokens"] != 7.0 {
		t.Errorf("usage: %v", u)
	}
	d := evs[len(evs)-1]
	if d["status"] != "completed" || d["session_id"] != st["session_id"] || d["steps"] != 1.0 || d["completion_tokens"] != 20.0 {
		t.Errorf("done: %v", d)
	}
}

// The compact event, in-process: the agent with a --json UI writing to a buffer.
func TestJSONCompactEvent(t *testing.T) {
	srv, _ := scriptedModel(t, fakeReply{text: "the summary"})
	var buf bytes.Buffer
	cfg := Config{APIKey: "x", BaseURL: srv.URL, Model: "fake", MaxTokens: 100, DataDir: t.TempDir(), ConfigDir: t.TempDir()}
	ev := newEvents(&buf)
	a := &Agent{cfg: &cfg, client: NewClient(&cfg), ui: &UI{ev: ev}, session: newSession(&cfg, ""),
		system:  Message{Role: "system", Content: "test"},
		history: []Message{{Role: "user", Content: strings.Repeat("question ", 500)}, {Role: "assistant", Content: "answer"}}}
	defer a.session.Close()
	stderr := os.Stderr
	os.Stderr, _ = os.Open(os.DevNull)
	err := a.compactNow(context.Background())
	os.Stderr = stderr
	if err != nil {
		t.Fatal(err)
	}
	ev.start(startInfo{sessionID: "x"}) // seq order doesn't matter here
	c := firstEvent(parseLines(t, buf.Bytes()), "compact")
	if c == nil || c["tokens_before"].(float64) <= c["tokens_after"].(float64) {
		t.Fatalf("compact event: %v\n%s", c, buf.String())
	}
}

func parseLines(t *testing.T, out []byte) []event {
	var evs []event
	for _, line := range bytes.Split(bytes.TrimRight(out, "\n"), []byte("\n")) {
		var e event
		if err := json.Unmarshal(line, &e); err != nil {
			t.Fatalf("not JSON: %s", line)
		}
		evs = append(evs, e)
	}
	return evs
}

func TestJSONToolResultCapped(t *testing.T) {
	srv, _ := scriptedModel(t, fakeReply{bash: "head -c 100000 /dev/zero | tr '\\0' x"})
	h := newHarnessEnv(t, srv.URL)
	out, err := h.command("--json", "-p", "go").Output()
	if err != nil {
		t.Fatal(err)
	}
	tr := firstEvent(parseEvents(t, out), "tool_result")
	if len(tr["output"].(string)) > eventOutputMax || tr["truncated"] != true {
		t.Errorf("output %d bytes, truncated %v", len(tr["output"].(string)), tr["truncated"])
	}
}

func TestJSONErrors(t *testing.T) {
	srv, _ := scriptedModel(t, fakeReply{status: 401, body: "bad key"})
	h := newHarnessEnv(t, srv.URL)
	out, err := h.command("--json", "-p", "go").Output()
	var ee *exec.ExitError
	if !errors.As(err, &ee) || ee.ExitCode() != 1 {
		t.Fatalf("exit: %v", err)
	}
	if d := parseEvents(t, out); d[len(d)-1]["status"] != "error" || !strings.Contains(d[len(d)-1]["error"].(string), "bad key") {
		t.Errorf("done: %v", d[len(d)-1])
	}

	// No provider: start + done, exit 2.
	cmd := h.command("--json", "-p", "go")
	cmd.Env = append(cmd.Env, "HARNESS_BASE_URL=", "HARNESS_API_KEY=")
	out, err = cmd.Output()
	if !errors.As(err, &ee) || ee.ExitCode() != 2 {
		t.Fatalf("exit: %v", err)
	}
	if d := parseEvents(t, out); d[len(d)-1]["status"] != "error" {
		t.Errorf("done: %v", d[len(d)-1])
	}
}

func TestPromptFromStdin(t *testing.T) {
	var got atomic.Value
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Messages []Message `json:"messages"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if len(req.Messages) == 0 { // GET /models
			w.WriteHeader(404)
			return
		}
		got.Store(req.Messages[len(req.Messages)-1].Content)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	h := newHarnessEnv(t, srv.URL)
	prompt := "line one with 'quotes' and \"double\" $(not run)\n\nline three ünïcode " + strings.Repeat("x", 300<<10) + "\n"
	cmd := h.command("--json", "-p", "-")
	cmd.Stdin = strings.NewReader(prompt)
	out, err := cmd.Output()
	if err != nil {
		t.Fatal(err)
	}
	parseEvents(t, out)
	if got.Load() != prompt {
		t.Fatalf("prompt changed on the way: got %d bytes, want %d", len(got.Load().(string)), len(prompt))
	}
}

func TestVersionJSON(t *testing.T) {
	h := newHarnessEnv(t, "http://unused")
	out, err := h.command("version", "--json").Output()
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Version  string   `json:"version"`
		Features []string `json:"features"`
	}
	if err := json.Unmarshal(out, &v); err != nil || v.Version != version {
		t.Fatalf("%v: %s", err, out)
	}
	for _, f := range []string{"json", "stdin-prompt", "session-id", "cwd", "lock", "fork", "tools", "readonly", "max-steps", "sessions-json"} {
		if !slices.Contains(v.Features, f) {
			t.Errorf("feature %s missing", f)
		}
	}
}
