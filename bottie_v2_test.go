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
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// What Bottie needs beyond v1 (harness-bottie-spec.md sections 8-12 and bugs B1-B7).

// Provider errors carry error_code and http_status, so a program needn't parse the message (B6).
func TestErrorCodes(t *testing.T) {
	for _, c := range []struct {
		status int
		body   string
		code   string
	}{
		{401, `{"error":"Invalid API key"}`, "auth"},
		{429, `{"error":"slow down"}`, "rate_limit"},
		{429, `{"error":"You exceeded your current quota"}`, "quota"},
		{413, `{"error":"maximum context length is 8000 tokens"}`, "context_length"},
		{404, `{"error":"model 'nope' not found"}`, "model_not_found"},
		{500, `oops`, "provider"},
		{0, "", "network"}, // the connection drops
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			if c.status == 0 {
				conn, _, _ := w.(http.Hijacker).Hijack()
				conn.Close()
				return
			}
			w.WriteHeader(c.status)
			io.WriteString(w, c.body)
		}))
		h := newHarnessEnv(t, srv.URL)
		h.env = append(h.env, "HARNESS_TEST_FAST_RETRY=1")
		evs, code := runJSONCmd(t, h, "", "-p", "hi")
		d := evs[len(evs)-1]
		want := float64(c.status)
		if code != 1 || d["status"] != "error" || d["error_code"] != c.code || c.status > 0 && d["http_status"] != want ||
			c.status == 0 && d["http_status"] != nil {
			t.Errorf("HTTP %d: exit %d, done %v", c.status, code, d)
		}
		srv.Close()
	}
}

// start, tool events and done carry what events-v2 adds.
func TestEventsV2(t *testing.T) {
	srv, _ := scriptedModel(t, fakeReply{text: "x", bash: "echo hi", cached: 60}, fakeReply{text: "done", cached: 90})
	h := newHarnessEnv(t, srv.URL)
	cmd := h.command("--json", "--session-id", "e1", "-m", "fake", "-p", "go")
	cmd.Stderr = io.Discard
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	evs := parseEvents(t, out)
	st := evs[0]
	if st["pid"] == nil || st["context_limit"] != float64(200000) || st["context_tokens"].(float64) <= 0 ||
		len(st["prefix_hash"].(string)) != 8 || st["model_from"] != "flag" {
		t.Errorf("start: %v", st)
	}
	if tc, tr := firstEvent(evs, "tool_call"), firstEvent(evs, "tool_result"); tc["step"] != float64(1) || tr["step"] != float64(1) {
		t.Errorf("step: %v %v", tc, tr)
	}
	d := evs[len(evs)-1]
	if d["cached_tokens"] != float64(150) || d["cache_write_tokens"] != float64(0) || d["pruned"] != float64(0) ||
		d["context_tokens"].(float64) <= 0 || d["error_code"] != nil {
		t.Errorf("done: %v", d)
	}
	// -s takes the session's model: model_from session (12a).
	evs, _ = runJSONCmd(t, h, "", "-s", "e1", "-p", "more")
	if evs[0]["model_from"] != "session" || evs[0]["model"] != "fake" {
		t.Errorf("resumed start: %v", evs[0])
	}
}

// inputModel answers "slow" with a long tool call, "tool" with a short one, anything else with
// text; it keeps the last message of every request.
func inputModel(t *testing.T) (*httptest.Server, func() []Message) {
	var mu sync.Mutex
	var lasts []Message
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" {
			w.WriteHeader(404)
			return
		}
		var req struct{ Messages []Message }
		json.NewDecoder(r.Body).Decode(&req)
		last := req.Messages[len(req.Messages)-1]
		mu.Lock()
		lasts = append(lasts, last)
		mu.Unlock()
		w.Header().Set("Content-Type", "text/event-stream")
		send := func(v any) {
			b, _ := json.Marshal(v)
			fmt.Fprintf(w, "data: %s\n\n", b)
		}
		delta := func(d map[string]any) { send(map[string]any{"choices": []any{map[string]any{"delta": d}}}) }
		cmd := map[string]string{"slow": "sleep 30", "tool": "sleep 1"}[last.Content]
		switch {
		case strings.HasPrefix(req.Messages[0].Content, "You compact"):
			delta(map[string]any{"content": "SUMMARY"})
		case last.Role == "user" && cmd != "":
			args, _ := json.Marshal(map[string]string{"command": cmd})
			delta(map[string]any{"tool_calls": []any{map[string]any{"index": 0, "id": "c1",
				"function": map[string]any{"name": "bash", "arguments": string(args)}}}})
		default:
			delta(map[string]any{"content": "re: " + last.Content})
		}
		send(map[string]any{"choices": []any{}, "usage": map[string]any{"prompt_tokens": 50, "completion_tokens": 5}})
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	t.Cleanup(srv.Close)
	return srv, func() []Message { mu.Lock(); defer mu.Unlock(); return slices.Clone(lasts) }
}

// startInput runs harness --json --input jsonl; send writes a line, next reads up to an event.
func startInput(t *testing.T, h *harnessEnv, args ...string) (cmd *exec.Cmd, send func(string), closeIn func(), next func(string) event) {
	cmd = h.command(append([]string{"--json", "--input", "jsonl"}, args...)...)
	stdin, _ := cmd.StdinPipe()
	stdout, _ := cmd.StdoutPipe()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cmd.Process.Kill(); cmd.Wait() })
	return cmd, func(s string) { io.WriteString(stdin, s+"\n") }, func() { stdin.Close() }, readEvents(t, stdout)
}

func TestInputJSONL(t *testing.T) {
	srv, lasts := inputModel(t)
	h := newHarnessEnv(t, srv.URL)
	cmd, send, closeIn, next := startInput(t, h, "--session-id", "j1")
	if st := next("start"); st["session_id"] != "j1" {
		t.Fatalf("start: %v", st)
	}
	for _, s := range []string{"a", "b", "c"} { // three turns in one process
		send(`{"type":"user","text":"` + s + `"}`)
		if d := next("turn_done"); d["status"] != "completed" || d["prompt_tokens"] != float64(50) {
			t.Fatalf("turn %s: %v", s, d)
		}
	}
	// cancel mid-tool: the turn ends, the process stays.
	send(`{"type":"user","text":"slow"}`)
	next("tool_call")
	t0 := time.Now()
	send(`{"type":"cancel"}`)
	if d := next("turn_done"); d["status"] != "cancelled" || time.Since(t0) > 5*time.Second {
		t.Fatalf("cancel: %v after %v", d, time.Since(t0))
	}
	// steer mid-turn: the text goes in after the tool call.
	send(`{"type":"user","text":"tool"}`)
	next("tool_call")
	send(`{"type":"user","text":"also this","mode":"steer"}`)
	if d := next("turn_done"); d["status"] != "completed" {
		t.Fatalf("steered turn: %v", d)
	}
	l := lasts()
	if m := l[len(l)-1]; m.Role != "user" || m.Content != "also this" {
		t.Errorf("steer didn't reach the model: last message %+v", m)
	}
	// compact
	send(`{"type":"compact"}`)
	next("compact")
	if d := next("turn_done"); d["status"] != "completed" {
		t.Fatalf("compact: %v", d)
	}
	// stdin closed mid-turn: cancelled, then done.
	send(`{"type":"user","text":"slow"}`)
	next("tool_call")
	closeIn()
	if d := next("turn_done"); d["status"] != "cancelled" {
		t.Fatalf("turn after stdin closed: %v", d)
	}
	if d := next("done"); d["status"] != "cancelled" || d["steps"].(float64) < 2 {
		t.Fatalf("done: %v", d)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("exit: %v", err)
	}
	// The session is whole and free.
	if _, h, err := loadSession(&Config{DataDir: filepath.Join(h.home, "data/harness")}, "j1"); err != nil || len(h) < 3 {
		t.Fatalf("session: %v, %d messages", err, len(h))
	}
}

func TestInputJSONLIdleExit(t *testing.T) {
	srv, _ := inputModel(t)
	h := newHarnessEnv(t, srv.URL)
	t0 := time.Now()
	cmd, send, _, next := startInput(t, h, "--idle-exit", "300ms")
	send(`{"type":"user","text":"hi"}`)
	next("turn_done")
	if d := next("done"); d["status"] != "completed" || time.Since(t0) > 5*time.Second {
		t.Fatalf("done %v after %v", d, time.Since(t0))
	}
	cmd.Wait()
}

// Memory stays flat across turns in one process. The runtime takes about 100 turns to settle
// (pages it touched once stay counted until scavenged), so turn 50 is compared with turn 300.
func TestInputJSONLMemory(t *testing.T) {
	if raceEnabled {
		t.Skip("the race detector's memory isn't the program's")
	}
	srv, _ := inputModel(t)
	h := newHarnessEnv(t, srv.URL)
	cmd, send, closeIn, next := startInput(t, h)
	anon := func() int { // RssAnon: the process's own memory, not the binary's pages
		b, _ := os.ReadFile(fmt.Sprintf("/proc/%d/status", cmd.Process.Pid))
		for _, l := range strings.Split(string(b), "\n") {
			if f := strings.Fields(l); len(f) > 1 && f[0] == "RssAnon:" {
				n, _ := strconv.Atoi(f[1])
				return n
			}
		}
		return 0
	}
	var at50 int
	for i := 1; i <= 300; i++ {
		send(fmt.Sprintf(`{"type":"user","text":"message %d %s"}`, i, strings.Repeat("x", 100)))
		next("turn_done")
		if i == 50 {
			at50 = anon()
		}
	}
	at300 := anon()
	closeIn()
	next("done")
	if at50 == 0 || at300 > at50+768 {
		t.Errorf("RssAnon after 50 turns %d KB, after 300 %d KB", at50, at300)
	}
}

func TestSessionsListV2(t *testing.T) {
	srv, _ := inputModel(t)
	h := newHarnessEnv(t, srv.URL)
	if _, code := runJSONCmd(t, h, "", "--session-id", "s1", "--title", "My  project", "-p", "hello there"); code != 0 {
		t.Fatal("run failed")
	}
	list := func() map[string]listedSession {
		out, err := h.command("sessions", "--json").Output()
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]listedSession{}
		for _, l := range bytes.Split(bytes.TrimSpace(out), []byte("\n")) {
			var s listedSession
			json.Unmarshal(l, &s)
			m[s.ID] = s
		}
		return m
	}
	s := list()["s1"]
	if s.Messages != 2 || s.LastUser != "hello there" || s.LastStatus != "completed" || s.ContextTokens <= 0 ||
		s.Title != "My project" || !s.TitleSet || s.InUse || s.PID != 0 {
		t.Errorf("listed: %+v", s)
	}
	if _, err := time.Parse(tsFormat, s.Created); err != nil || !strings.HasSuffix(s.Created, "Z") {
		t.Errorf("created %q isn't like ts", s.Created)
	}
	if err := h.command("sessions", "rename", "s1", "Renamed").Run(); err != nil {
		t.Fatal(err)
	}
	if s := list()["s1"]; s.Title != "Renamed" || !s.TitleSet {
		t.Errorf("after rename: %+v", s)
	}
	// In use: the holder's pid.
	_, send, _, next := startInput(t, h, "--session-id", "s2")
	send(`{"type":"user","text":"x"}`)
	next("turn_done")
	if s := list()["s2"]; !s.InUse || s.PID == 0 || s.Messages != 2 {
		t.Errorf("in use: %+v", s)
	}
}

// writeTestSession writes records straight to a session file.
func writeTestSession(t *testing.T, dir, id string, recs ...sessionRecord) {
	os.MkdirAll(dir, 0o700)
	var b bytes.Buffer
	for _, r := range recs {
		j, _ := json.Marshal(r)
		b.Write(append(j, '\n'))
	}
	os.WriteFile(filepath.Join(dir, id+".jsonl"), b.Bytes(), 0o600)
}

func TestSessionsShowTailAfter(t *testing.T) {
	h := newHarnessEnv(t, "http://unused")
	msg := func(role, text string) sessionRecord { return sessionRecord{Msg: &Message{Role: role, Content: text}} }
	recs := []sessionRecord{{Meta: &SessionMeta{ID: "t1", Cwd: "/x"}}}
	for i := range 5 {
		recs = append(recs, msg([]string{"user", "assistant"}[i%2], fmt.Sprint("m", i)))
	}
	recs = append(recs, sessionRecord{Compact: true, Kept: 2, Msg: &Message{Role: "user", Content: compactHead + "S" + compactFoot}},
		msg("user", "m3"), msg("assistant", "m4"), // kept: written again (indexes 6, 7)
		sessionRecord{Stat: &sessionStat{Messages: 8}}, msg("user", "m8"), msg("assistant", "m9"))
	writeTestSession(t, filepath.Join(h.home, "data/harness/sessions"), "t1", recs...)
	show := func(args ...string) string {
		out, err := h.command(append([]string{"sessions", "show", "t1", "--json"}, args...)...).Output()
		if err != nil {
			t.Fatal(err)
		}
		var idx []string
		for _, l := range bytes.Split(bytes.TrimSpace(out), []byte("\n")) {
			if len(l) > 0 {
				var m sessionMessage
				json.Unmarshal(l, &m)
				idx = append(idx, fmt.Sprint(m.Index))
			}
		}
		return strings.Join(idx, ",")
	}
	for _, c := range []struct {
		args []string
		want string
	}{
		{nil, "5,6,7,8,9"},
		{[]string{"--all"}, "0,1,2,3,4,5,8,9"},
		{[]string{"--tail", "2"}, "8,9"},
		{[]string{"--tail", "10"}, "5,6,7,8,9"},
		{[]string{"--all", "--tail", "3"}, "5,8,9"},
		{[]string{"--after", "6"}, "8,9"},
		{[]string{"--after", "4"}, "5,8,9"},
		{[]string{"--after", "1", "--tail", "2"}, "8,9"},
		{[]string{"--after", "9"}, ""},
	} {
		if got := show(c.args...); got != c.want {
			t.Errorf("show %v: %s, want %s", c.args, got, c.want)
		}
	}
}

// Following a session that another process writes: no torn lines, no repeats, nothing missed.
func TestSessionsShowFollow(t *testing.T) {
	h := newHarnessEnv(t, "http://unused")
	dir := filepath.Join(h.home, "data/harness/sessions")
	writeTestSession(t, dir, "f1", sessionRecord{Meta: &SessionMeta{ID: "f1", Cwd: "/x"}})
	const n = 200
	go func() {
		f, _ := os.OpenFile(filepath.Join(dir, "f1.jsonl"), os.O_APPEND|os.O_WRONLY, 0)
		defer f.Close()
		for i := range n {
			j, _ := json.Marshal(sessionRecord{Msg: &Message{Role: "user", Content: fmt.Sprintf("msg %d %s", i, strings.Repeat("y", 3000))}})
			f.Write(j[:len(j)/2]) // a reader may see half a line
			time.Sleep(200 * time.Microsecond)
			f.Write(append(j[len(j)/2:], '\n'))
		}
	}()
	last := -1
	deadline := time.Now().Add(20 * time.Second)
	for last < n-1 && time.Now().Before(deadline) {
		out, err := h.command("sessions", "show", "f1", "--json", "--after", fmt.Sprint(last)).Output()
		if err != nil {
			t.Fatal(err)
		}
		sc := bufio.NewScanner(bytes.NewReader(out))
		sc.Buffer(nil, 1<<20)
		for sc.Scan() {
			var m sessionMessage
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil {
				t.Fatalf("torn line: %v", err)
			}
			if m.Index != last+1 || !strings.HasPrefix(m.Text, fmt.Sprintf("msg %d ", m.Index)) {
				t.Fatalf("after %d got index %d (%.20s)", last, m.Index, m.Text)
			}
			last = m.Index
		}
	}
	if last != n-1 {
		t.Fatalf("saw up to %d of %d", last, n-1)
	}
}

func TestCompactCommand(t *testing.T) {
	srv, _ := inputModel(t)
	h := newHarnessEnv(t, srv.URL)
	runJSONCmd(t, h, "", "--session-id", "c1", "-p", "one")
	out, err := h.command("compact", "-s", "c1", "--json").Output()
	evs := parseEvents(t, out)
	if err != nil || firstEvent(evs, "compact") == nil || evs[len(evs)-1]["status"] != "completed" {
		t.Fatalf("%v: %v", err, evs)
	}
	out, _ = h.command("sessions", "show", "c1", "--json").Output()
	if !bytes.Contains(out, []byte(`"compact_summary":true`)) {
		t.Errorf("no summary: %s", out)
	}
}

func TestEffortFlag(t *testing.T) {
	var body atomic_string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body.set(string(b))
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	h := newHarnessEnv(t, srv.URL)
	runJSONCmd(t, h, "", "--effort", "high", "-p", "x")
	if !strings.Contains(body.get(), `"reasoning_effort":"high"`) {
		t.Errorf("request: %.200s", body.get())
	}
}

func TestAuthAddListModels(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		io.WriteString(w, `{"error":"Invalid API key"}`)
	}))
	defer srv.Close()
	h := newHarnessEnv(t, "http://unused")
	cmd := h.command("auth", "add", "prov", "--base-url", srv.URL+"/", "--model", "m1", "--key-stdin", "--default")
	cmd.Stdin = strings.NewReader("sk-very-secret\n")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	out, _ := h.command("auth", "list", "--json").Output()
	if !bytes.Contains(out, []byte(`"provider":"prov"`)) || !bytes.Contains(out, []byte(`"default":true`)) ||
		bytes.Contains(out, []byte("secret")) {
		t.Errorf("auth list --json: %s", out)
	}
	out, _ = h.command("models", "--json").Output()
	if !bytes.Contains(out, []byte(`{"provider":"prov","ok":false,"error_code":"auth","http_status":401`)) {
		t.Errorf("models --json: %s", out)
	}
}

func TestVersionPath(t *testing.T) {
	out, _ := newHarnessEnv(t, "http://unused").command("version", "--json").Output()
	var v struct {
		Path     string
		Features []string
	}
	json.Unmarshal(out, &v)
	self, _ := os.Executable()
	if v.Path != self {
		t.Errorf("path %q, want %q", v.Path, self)
	}
	for _, f := range []string{"cache-stable", "input-jsonl", "events-v2", "sessions-v2", "auth-json"} {
		if !slices.Contains(v.Features, f) {
			t.Errorf("feature %s missing", f)
		}
	}
}

func TestCacheMarkers(t *testing.T) {
	var b bytes.Buffer
	writeRequest(&b, &chatRequest{Model: "m", CacheMarkers: true, Messages: []Message{
		{Role: "system", Content: "sys"}, {Role: "user", Content: "u1"}, {Role: "assistant", Content: "a1"},
		{Role: "assistant", ToolCalls: []ToolCall{{ID: "c", Type: "function"}}}, {Role: "tool", Content: "t1", ToolCallID: "c"}}})
	var req struct{ Messages []json.RawMessage }
	if err := json.Unmarshal(b.Bytes(), &req); err != nil {
		t.Fatal(err)
	}
	marked := ""
	for i, m := range req.Messages {
		if bytes.Contains(m, []byte(`"cache_control":{"type":"ephemeral"}`)) {
			marked += fmt.Sprint(i)
		}
	}
	if marked != "024" {
		t.Errorf("marked messages %q, want 024: %s", marked, b.Bytes())
	}
}

// Text copied off the screen from an earlier prompt loses the input bar (B7).
func TestPasteDropsBar(t *testing.T) {
	e := &editor{in: bufio.NewReader(strings.NewReader("▌ dont cha\n▌ nge it\nkeep ▌ this\x1b[201~"))}
	e.readPaste()
	if got := string(e.pbuf); got != "dont cha\nnge it\nkeep ▌ this" {
		t.Errorf("pasted %q", got)
	}
}
