package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"harness/internal/slash"
)

func resetLive() {
	live.ed, live.col, live.esc, live.nutf, live.width = nil, 0, 0, 0, 80
	live.running, live.cancel, live.steer, live.queue, live.leftover = false, nil, nil, nil, ""
}

func TestTrackOutput(t *testing.T) {
	defer resetLive()
	cases := []struct {
		in   []string
		want int
	}{
		{[]string{"hello"}, 5},
		{[]string{"a\nbc"}, 2},
		{[]string{"\x1b[2mdim\x1b[0m"}, 3},
		{[]string{"\x1b]0;title\x07ab"}, 2},
		{[]string{"\x1b]8;;https://e.x/a\\b\x07link\x1b]8;;\x07"}, 4}, // a backslash inside a link target
		{[]string{"\x1b]0;t\x1b\\ab"}, 2},                             // string ended by ESC \
		{[]string{"字字"}, 4},
		{[]string{"\xe5\xad", "\x97x"}, 3}, // a rune split across writes
		{[]string{"\tx"}, 9},
		{[]string{strings.Repeat("y", 20)}, 20}, // full row: wraps on the next character
		{[]string{strings.Repeat("y", 21)}, 1},
		{[]string{"abc\rd"}, 1},
	}
	for _, c := range cases {
		resetLive()
		live.width = 20
		for _, s := range c.in {
			trackOutput(s)
		}
		if live.col != c.want {
			t.Errorf("%q: col %d, want %d", c.in, live.col, c.want)
		}
	}
}

// liveEditor is a prompt editor registered as the live one, drawing on v, as during a turn.
func liveEditor(v *vt, keys string) *editor {
	resetLive()
	e := &editor{ui: &UI{}, in: bufio.NewReader(strings.NewReader("")), out: v, prompt: "> ",
		matches: make([]slash.Match, 0, slash.MaxMatches), width: v.width, height: 20}
	live.ed, live.running, live.width = e, true, v.width
	for _, r := range keys {
		e.insert(r)
	}
	e.draw()
	return e
}

func TestOutputGoesAboveTheInput(t *testing.T) {
	defer resetLive()
	v := &vt{t: t, width: 30}
	liveEditor(v, "abc")
	writeLocked(os.Stdout, "partial out")
	if got := strings.Join(v.screen(), "|"); got != "partial out|> abc" {
		t.Fatalf("after a partial line: %q", got)
	}
	if v.row != 1 || v.col != 5 {
		t.Errorf("cursor %d,%d, want 1,5 (end of the input)", v.row, v.col)
	}
	writeLocked(os.Stdout, " more\nline2\n")
	if got := strings.Join(v.screen(), "|"); got != "partial out more|line2|> abc" {
		t.Fatalf("output must continue the partial line: %q", got)
	}
	writeLocked(os.Stdout, strings.Repeat("w", 30)) // exactly one full row
	writeLocked(os.Stdout, "next")
	if got := strings.Join(v.screen(), "|"); got != "partial out more|line2|"+strings.Repeat("w", 30)+"|next|> abc" {
		t.Errorf("full row then more output: %q", got)
	}

	live.queue = []string{"queued one\nsecond line", strings.Repeat("long ", 20)}
	live.steer = []string{"steer me"}
	redrawLocked()
	got := v.screen()
	want := "next|  steer: steer me|  queued: queued one…|  queued: long long long lon…|> abc"
	if strings.Join(got[len(got)-5:], "|") != want {
		t.Errorf("pending rows: %q\nwant %q", strings.Join(got[len(got)-5:], "|"), want)
	}
	if v.row != len(got)-1 || v.col != 5 {
		t.Errorf("cursor %d,%d, want on the input row", v.row, v.col)
	}
}

func TestSubmittedMessageIsErasedThenPrinted(t *testing.T) {
	defer resetLive()
	v := &vt{t: t, width: 30}
	e := liveEditor(v, "hello there")
	e.tty = true
	writeLocked(os.Stdout, "out")
	if line, done := e.enter(); !done || line != "hello there" {
		t.Fatalf("enter: %q %v", line, done)
	}
	if got := strings.Join(v.screen(), "|"); got != "out" {
		t.Errorf("the block should be gone after Enter: %q", got)
	}
	live.running = true
	e.setText("/config")
	e.draw()
	if _, done := e.enter(); done || !e.held {
		t.Errorf("a command entered during a turn should be held")
	}
	e.draw()
	if !strings.Contains(strings.Join(v.screen(), "|"), "runs when the turn ends") {
		t.Errorf("no hint for a held command: %q", v.screen())
	}
	live.running = false
	if line, done, _ := e.apply(key{wake: true}, nil); !done || line != "/config" {
		t.Errorf("a held command should run when the turn ends: %q %v", line, done)
	}
	e.setText("/mem")
	live.running = true
	e.enter()
	e.insert('x')
	live.running = false
	if _, done, _ := e.apply(key{wake: true}, nil); done {
		t.Errorf("editing a held command should cancel it")
	}
	w := e.appendStatic(nil, "a prompt that is long enough to wrap onto two rows")
	v2 := &vt{t: t, width: 30}
	v2.Write(w)
	if got := strings.Join(v2.screen(), "|"); got != "> a prompt that is long enoug|  h to wrap onto two rows" {
		t.Errorf("static prompt: %q", got)
	}
}

// fakeModel answers each request from steps (a JSON delta) and records the user messages it saw.
func fakeModel(t *testing.T, steps []string, onRequest func(i int)) (*httptest.Server, *[]string) {
	var mu sync.Mutex
	var seen []string
	n := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		i := n
		n++
		seen = append(seen, string(body))
		mu.Unlock()
		if onRequest != nil {
			onRequest(i)
		}
		if i >= len(steps) {
			http.Error(w, "no more", 500)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s}]}\n\ndata: [DONE]\n\n", steps[i])
	}))
	return srv, &seen
}

const toolCallStep = `{"tool_calls":[{"index":0,"id":"c1","function":{"name":"bash","arguments":"{\"command\":\"echo hi\"}"}}]}`

func testAgent(t *testing.T, url string) *Agent {
	cfg := Config{APIKey: "x", BaseURL: url, Model: "fake", MaxTokens: 100, DataDir: t.TempDir(), ConfigDir: t.TempDir()}
	a := &Agent{cfg: &cfg, client: NewClient(&cfg), ui: &UI{}, session: newSession(&cfg, ""),
		system: Message{Role: "system", Content: "test"}}
	t.Cleanup(func() { a.session.Close() })
	return a
}

func TestSteerAfterToolCallAndQueueAfterTurn(t *testing.T) {
	defer resetLive()
	resetLive()
	devnull, _ := os.Open(os.DevNull)
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = devnull, devnull
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()

	srv, seen := fakeModel(t, []string{toolCallStep, `{"content":"steered"}`, `{"content":"queued done"}`}, func(i int) {
		if i == 0 { // typed while the model is working on its first step
			enqueue("STEER-1", true)
			enqueue("QUEUE-1", false)
			enqueue("QUEUE-2", false)
		}
	})
	defer srv.Close()
	a := testAgent(t, srv.URL)
	a.startTurn("start", "", false, false)

	if len(*seen) != 3 {
		t.Fatalf("requests: %d, want 3", len(*seen))
	}
	var roles []string
	for _, m := range a.history {
		roles = append(roles, m.Role+":"+m.Content)
	}
	got := strings.Join(roles, " | ")
	want := "user:start | assistant: | tool:hi\n | user:STEER-1 | assistant:steered | user:QUEUE-1\n\nQUEUE-2 | assistant:queued done"
	if got != want {
		t.Errorf("history:\n%s\nwant:\n%s", got, want)
	}
	if !strings.Contains((*seen)[1], "STEER-1") || strings.Contains((*seen)[1], "QUEUE-1") {
		t.Errorf("second request should carry the steer message only")
	}
	if turnRunning() || len(live.queue)+len(live.steer) != 0 {
		t.Errorf("turn should be over with nothing waiting")
	}
}

func TestSteerDuringFinalReplyContinuesTheTurn(t *testing.T) {
	defer resetLive()
	resetLive()
	devnull, _ := os.Open(os.DevNull)
	stdout := os.Stdout
	os.Stdout = devnull
	defer func() { os.Stdout = stdout }()
	srv, seen := fakeModel(t, []string{`{"content":"answer"}`, `{"content":"follow-up"}`}, func(i int) {
		if i == 0 {
			enqueue("also this", true)
		}
	})
	defer srv.Close()
	a := testAgent(t, srv.URL)
	a.startTurn("q", "", false, false)
	if len(*seen) != 2 || a.history[len(a.history)-2].Content != "also this" {
		t.Errorf("steer after a reply without tool calls should still be sent: %d requests", len(*seen))
	}
}

func TestCancelPutsWaitingMessagesBack(t *testing.T) {
	defer resetLive()
	resetLive()
	devnull, _ := os.Open(os.DevNull)
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = devnull, devnull
	defer func() { os.Stdout, os.Stderr = stdout, stderr }()
	srv, _ := fakeModel(t, nil, func(i int) {
		enqueue("keep me", false)
		cancelTurn()
		time.Sleep(50 * time.Millisecond)
	})
	defer srv.Close()
	a := testAgent(t, srv.URL)
	a.startTurn("x", "", false, false)
	if live.leftover != "keep me" || turnRunning() {
		t.Errorf("leftover %q running %v", live.leftover, turnRunning())
	}
	// with an editor open, they go straight into the input
	resetLive()
	v := &vt{t: t, width: 40}
	e := liveEditor(v, "draft")
	live.queue = []string{"q1"}
	live.mu.Lock()
	live.mu.Unlock()
	abortTurn()
	if string(e.buf) != "q1\ndraft" {
		t.Errorf("input after cancel: %q", string(e.buf))
	}
	_ = context.Background
}

// One streamed chunk of model text while the input box is on screen: erase, write, redraw.
func BenchmarkLiveWrite(b *testing.B) {
	defer resetLive()
	resetLive()
	devnull, _ := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	stdout := os.Stdout
	os.Stdout = devnull
	defer func() { os.Stdout = stdout }()
	e := &editor{ui: &UI{color: true}, in: bufio.NewReader(strings.NewReader("")), out: devnull, prompt: "> ",
		matches: make([]slash.Match, 0, slash.MaxMatches), width: 100, height: 40}
	live.ed, live.running, live.width = e, true, 100
	for _, r := range "a message typed while the model works" {
		e.insert(r)
	}
	e.draw()
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		live.mu.Lock()
		writeLocked(os.Stdout, "some streamed tokens ")
		live.mu.Unlock()
	}
}
