package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeLLM is a model server for compaction tests. Normal requests get steps tool-calling replies
// (each with pad text, so the context grows: text isn't pruned like tool output), then "done".
// It reports prompt tokens as ratio * body bytes. Summary requests are answered by summary.
type fakeLLM struct {
	mu        sync.Mutex
	steps, n  int
	pad       string
	ratio     float64
	maxTokens int // normal requests above this many tokens get a 400 "too long"
	summary   func(r *http.Request, body string) (int, string)
	summaries []string // summary request bodies
	prompts   []int    // prompt tokens of normal requests
}

func (f *fakeLLM) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b, _ := io.ReadAll(r.Body)
	body := string(b)
	if !strings.HasSuffix(r.URL.Path, "/chat/completions") {
		http.NotFound(w, r)
		return
	}
	tok := int(float64(len(body)) * f.ratio)
	sse := func(delta string) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":%s}]}\n\n", delta)
		fmt.Fprintf(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":%d,\"completion_tokens\":5}}\n\ndata: [DONE]\n\n", tok)
	}
	if strings.Contains(body, "Write the handoff summary now") {
		f.mu.Lock()
		f.summaries = append(f.summaries, body)
		k := len(f.summaries)
		f.mu.Unlock()
		code, text := 200, fmt.Sprintf("SUMMARY-%d of the work so far", k)
		if f.summary != nil {
			code, text = f.summary(r, body)
		}
		if code != 200 {
			w.WriteHeader(code)
			fmt.Fprintf(w, `{"error":{"message":%q}}`, text)
			return
		}
		t, _ := json.Marshal(map[string]string{"content": text})
		sse(string(t))
		return
	}
	f.mu.Lock()
	if f.maxTokens > 0 && tok > f.maxTokens {
		f.mu.Unlock()
		w.WriteHeader(400)
		fmt.Fprintf(w, `{"error":{"message":"This model's maximum context length is %d tokens. However, your messages resulted in %d tokens."}}`, f.maxTokens, tok)
		return
	}
	f.n++
	n := f.n
	f.prompts = append(f.prompts, tok)
	f.mu.Unlock()
	if n <= f.steps {
		c, _ := json.Marshal(f.pad)
		sse(fmt.Sprintf(`{"content":%s,"tool_calls":[{"index":0,"id":"c%d","function":{"name":"bash","arguments":"{\"command\":\"echo step %d\"}"}}]}`, c, n, n))
		return
	}
	sse(`{"content":"done"}`)
}

func compactAgent(t *testing.T, url string, limit int) *Agent {
	t.Helper()
	cfg := Config{APIKey: "x", BaseURL: url, Model: "fake", MaxTokens: 1000, DataDir: t.TempDir(), ConfigDir: t.TempDir()}
	cfg.Settings.ContextLimit = limit
	devnull, _ := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	stdout, stderr := os.Stdout, os.Stderr
	os.Stdout, os.Stderr = devnull, devnull
	t.Cleanup(func() { os.Stdout, os.Stderr = stdout, stderr; devnull.Close() })
	a := &Agent{cfg: &cfg, client: NewClient(&cfg), ui: &UI{}, session: newSession(&cfg, ""),
		system: Message{Role: "system", Content: "test system prompt"}}
	t.Cleanup(a.session.Close)
	return a
}

// checkPaired fails if any tool call lacks its result or a result lacks its call.
func checkPaired(t *testing.T, h []Message) {
	t.Helper()
	for i := 0; i < len(h); i++ {
		if h[i].Role == "tool" {
			t.Fatalf("message %d: tool result without its call", i)
		}
		if n := len(h[i].ToolCalls); n > 0 {
			for j := 1; j <= n; j++ {
				if i+j >= len(h) || h[i+j].Role != "tool" || h[i+j].ToolCallID != h[i].ToolCalls[j-1].ID {
					t.Fatalf("message %d: tool call %d without its result", i, j)
				}
			}
			i += n
		}
	}
}

func TestAutoCompactMidTurn(t *testing.T) {
	f := &fakeLLM{steps: 45, pad: strings.Repeat("progress notes ", 1400), ratio: 0.25} // ~21 KB a step
	srv := httptest.NewServer(f)
	defer srv.Close()
	a := compactAgent(t, srv.URL+"/v1", 100_000)
	if err := a.Turn(context.Background(), "build the thing"); err != nil {
		t.Fatal(err)
	}
	if len(f.summaries) < 2 {
		t.Fatalf("want at least 2 compactions in one long turn, got %d", len(f.summaries))
	}
	for i, p := range f.prompts {
		if p > 100_000 {
			t.Fatalf("request %d sent %d tokens, over the 100k limit", i, p)
		}
	}
	h := a.history
	if !strings.HasPrefix(h[0].Content, compactHead) || !strings.Contains(h[0].Content, fmt.Sprintf("SUMMARY-%d", len(f.summaries))) {
		t.Fatalf("history should start with the latest summary: %.120q", h[0].Content)
	}
	if h[len(h)-1].Content != "done" {
		t.Fatalf("turn didn't finish: last %q", h[len(h)-1].Content)
	}
	checkPaired(t, h)
	// A summary request: the transcript, no tools, no main system prompt, earlier summary included.
	s := f.summaries[1]
	if strings.Contains(s, `"tools"`) || strings.Contains(s, "test system prompt") || !strings.Contains(s, "[summary of the conversation before this point]") ||
		!strings.Contains(s, "SUMMARY-1") || !strings.Contains(s, "[tool call] bash") || !strings.Contains(s, "[tool result]\\nstep ") {
		t.Fatalf("summary request content wrong: %.600s", s)
	}
	var req struct {
		Messages []Message `json:"messages"`
	}
	if err := json.Unmarshal([]byte(s), &req); err != nil || len(req.Messages) != 2 || req.Messages[0].Role != "system" {
		t.Fatalf("summary request isn't valid JSON with system + transcript: %v", err)
	}
	// After the turn, tokens per byte come from the server's counts (0.25 of the JSON body).
	if r := a.ratio(); r < 0.2 || r > 0.35 {
		t.Errorf("learned ratio %.3f, want about 0.25", r)
	}
	// Reload: the same conversation as in memory.
	a.session.Close()
	_, loaded, err := loadSession(a.cfg, a.session.Meta.ID)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded) != len(h) {
		t.Fatalf("reloaded %d messages, have %d", len(loaded), len(h))
	}
	for i := range h {
		if loaded[i].Role != h[i].Role || loaded[i].Content != h[i].Content || loaded[i].ToolCallID != h[i].ToolCallID {
			t.Fatalf("reloaded message %d differs", i)
		}
	}
}

func TestOverflowErrorCompactsAndRetries(t *testing.T) {
	// The provider takes only 50k tokens, which harness doesn't know: the request is rejected,
	// harness learns the real maximum from the message, compacts and sends it again.
	f := &fakeLLM{steps: 30, pad: strings.Repeat("progress notes ", 1400), ratio: 0.25, maxTokens: 50_000}
	srv := httptest.NewServer(f)
	defer srv.Close()
	a := compactAgent(t, srv.URL+"/v1", 200_000)
	if err := a.Turn(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if a.cx.learned != 50_000 || a.ctxLimit() != 50_000 {
		t.Fatalf("learned %d, limit %d; want 50000", a.cx.learned, a.ctxLimit())
	}
	if len(f.summaries) < 2 || a.history[len(a.history)-1].Content != "done" {
		t.Fatalf("compactions %d, last %q", len(f.summaries), a.history[len(a.history)-1].Content)
	}
	checkPaired(t, a.history)
}

func TestFailedCompactionKeepsConversation(t *testing.T) {
	f := &fakeLLM{steps: 25, pad: strings.Repeat("progress notes ", 1400), ratio: 0.25,
		summary: func(*http.Request, string) (int, string) { return 400, "bad request" }}
	srv := httptest.NewServer(f)
	defer srv.Close()
	a := compactAgent(t, srv.URL+"/v1", 100_000)
	if err := a.Turn(context.Background(), "go"); err != nil {
		t.Fatal(err)
	}
	if a.history[0].Content != "go" || len(a.history) != 2+25*2 {
		t.Fatalf("conversation changed: first %q, %d messages", a.history[0].Content, len(a.history))
	}
	// Retried only after the context grew 10%, then 20%, 40% of the limit: not before every request.
	if n := len(f.summaries); n < 1 || n > 4 {
		t.Fatalf("%d summary attempts", n)
	}
}

func TestCancelDuringCompaction(t *testing.T) {
	started := make(chan struct{}, 1)
	f := &fakeLLM{steps: 25, pad: strings.Repeat("progress notes ", 1400), ratio: 0.25,
		summary: func(r *http.Request, _ string) (int, string) {
			started <- struct{}{}
			<-r.Context().Done()
			return 500, "gone"
		}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	a := compactAgent(t, srv.URL+"/v1", 100_000)
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	err := a.Turn(ctx, "go")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want cancelled, got %v", err)
	}
	if a.history[0].Content != "go" {
		t.Fatal("cancelled compaction changed the conversation")
	}
	checkPaired(t, a.history)
}

func TestManualCompact(t *testing.T) {
	f := &fakeLLM{steps: 2, pad: "working", ratio: 0.25}
	srv := httptest.NewServer(f)
	defer srv.Close()
	a := compactAgent(t, srv.URL+"/v1", 200_000)
	if err := a.compactNow(context.Background()); err != nil || len(f.summaries) != 0 {
		t.Fatalf("empty conversation: %v, %d requests", err, len(f.summaries))
	}
	if err := a.Turn(context.Background(), "first task"); err != nil {
		t.Fatal(err)
	}
	if err := a.compactNow(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(a.history) != 1 || !strings.Contains(a.history[0].Content, "SUMMARY-1") || !strings.Contains(f.summaries[0], "first task") {
		t.Fatalf("after /compact: %d messages", len(a.history))
	}
	if err := a.compactNow(context.Background()); err != nil || len(f.summaries) != 1 {
		t.Fatal("compacting just a summary again should do nothing")
	}
	f.n = 0
	if err := a.Turn(context.Background(), "second task"); err != nil {
		t.Fatal(err)
	}
	checkPaired(t, a.history)
}

func TestTailStart(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	for n := 0; n < 2000; n++ {
		var h []Message
		for len(h) < 2+rng.Intn(40) {
			switch rng.Intn(3) {
			case 0:
				h = append(h, Message{Role: "user", Content: strings.Repeat("u", rng.Intn(3000))})
			case 1:
				h = append(h, Message{Role: "assistant", Content: strings.Repeat("a", rng.Intn(3000))})
			default:
				calls := 1 + rng.Intn(3)
				m := Message{Role: "assistant"}
				for c := 0; c < calls; c++ {
					m.ToolCalls = append(m.ToolCalls, ToolCall{ID: fmt.Sprint(c)})
				}
				h = append(h, m)
				for c := 0; c < calls; c++ {
					h = append(h, Message{Role: "tool", ToolCallID: fmt.Sprint(c), Content: strings.Repeat("t", rng.Intn(8000))})
				}
			}
		}
		budget := rng.Intn(20000)
		k := tailStart(h, budget)
		if k < 1 || k > len(h) {
			t.Fatalf("k=%d of %d", k, len(h))
		}
		if k < len(h) {
			if h[k].Role == "tool" {
				t.Fatal("tail starts at a tool result")
			}
			size := 0
			for i := k; i < len(h); i++ {
				size += msgBytes(&h[i])
			}
			if size > budget {
				t.Fatalf("tail %d bytes over budget %d", size, budget)
			}
		}
		checkPaired(t, h[k:])
		checkPaired(t, h[:k])
	}
}

func TestRepairHistory(t *testing.T) {
	call := func(ids ...string) Message {
		m := Message{Role: "assistant"}
		for _, id := range ids {
			m.ToolCalls = append(m.ToolCalls, ToolCall{ID: id})
		}
		return m
	}
	res := func(id string) Message { return Message{Role: "tool", ToolCallID: id} }
	u := func(s string) Message { return Message{Role: "user", Content: s} }
	h := []Message{u("a"), call("1", "2"), res("1"), res("2"), u("b"), call("3", "4"), res("3"), // killed mid-tool
		u("c"), call("5"), res("5"), res("orphan"), u("d"), call("6")}
	got := repairHistory(h)
	var s []string
	for _, m := range got {
		s = append(s, m.Role+m.Content+m.ToolCallID)
	}
	if want := "usera assistant tool1 tool2 userb userc assistant tool5 userd"; strings.Join(s, " ") != want {
		t.Fatalf("got  %s\nwant %s", strings.Join(s, " "), want)
	}
	checkPaired(t, got)
}

func TestFitLimitAndOverflow(t *testing.T) {
	for _, c := range [][3]int{{200_000, 0, 200_000}, {300_000, 256_000, 200_000}, {200_000, 262_144, 200_000},
		{1_000_000, 1_048_576, 1_000_000}, {100_000, 32_768, 32_768}, {200_000, 200_000, 200_000}} {
		if got := fitLimit(c[0], c[1]); got != c[2] {
			t.Errorf("fitLimit(%d, %d) = %d, want %d", c[0], c[1], got, c[2])
		}
	}
	for v, want := range map[int]int{0: 200_000, 50_000: 200_000, 300_000: 300_000, 350_000: 200_000, 1_000_000: 1_000_000, 2_000_000: 200_000} {
		if got := (&Settings{ContextLimit: v}).contextLimit(); got != want {
			t.Errorf("setting %d -> %d, want %d", v, got, want)
		}
	}
	over := []string{
		`{"error":{"message":"This model's maximum context length is 128000 tokens. However, your messages resulted in 130,567 tokens."}}`,
		`{"error":{"code":400,"message":"The input token count exceeds the maximum number of tokens allowed 1048576.","status":"INVALID_ARGUMENT"}}`,
		`{"type":"error","error":{"type":"invalid_request_error","message":"prompt is too long: 210000 tokens > 200000 maximum"}}`,
	}
	for i, body := range over {
		if !isContextOverflow(&httpError{400, body}) {
			t.Errorf("not recognised as too long: %s", body)
		}
		if got, want := smallestNumber(body, 1000), []int{128000, 1048576, 200000}[i]; got != want {
			t.Errorf("max in %q: %d, want %d", body, got, want)
		}
	}
	for _, e := range []error{&httpError{400, `{"error":"invalid model"}`}, &httpError{500, "context length"}, errors.New("too long")} {
		if isContextOverflow(e) {
			t.Errorf("wrongly treated as too long: %v", e)
		}
	}
}

func TestWriteJSONChars(t *testing.T) {
	rng := rand.New(rand.NewSource(2))
	pieces := []string{"a", "é", "中", "🚀", "\"", "\\", "\n", "\t", "\r", "\x00", "\x1f", "\x7f", "\xff", "\xe4\xb8", "</script>", "\u2028", "&<>"}
	for n := 0; n < 5000; n++ {
		var b strings.Builder
		for i := rng.Intn(30); i > 0; i-- {
			b.WriteString(pieces[rng.Intn(len(pieces))])
		}
		s := b.String()
		var buf bytes.Buffer
		w := bufio.NewWriter(&buf)
		w.WriteByte('"')
		writeJSONChars(w, s)
		w.WriteByte('"')
		w.Flush()
		var got, want string
		if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
			t.Fatalf("invalid JSON for %q: %s (%v)", s, buf.Bytes(), err)
		}
		ref, _ := json.Marshal(s)
		json.Unmarshal(ref, &want)
		if got != want {
			t.Fatalf("%q: got %q, want %q", s, got, want)
		}
	}
	if n := testing.AllocsPerRun(100, func() {
		w := bufio.NewWriterSize(io.Discard, 4096)
		writeJSONChars(w, "line one\n\"quoted\" \\ tab\t 中文 🚀 \xff end")
	}); n > 1 { // the writer itself
		t.Errorf("%v allocations", n)
	}
}

func TestModelContextFromList(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[
			{"id":"a","limit":{"context":1048576,"output":65535}},
			{"id":"b","context_length":"128000"},
			{"id":"c","context_window":32768.0},
			{"id":"d","max_model_len":8192},
			{"id":"e","limit":42,"context_length":null},
			{"id":"f","limit":{"context":"lots"},"context_window":{"x":1}},
			{"id":"g"}]}`)
	}))
	defer srv.Close()
	got, err := fetchModelInfo(srv.URL, "k")
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{"a": 1048576, "b": 128000, "c": 32768, "d": 8192, "e": 0, "f": 0, "g": 0}
	for _, m := range got {
		if m.Context != want[m.ID] {
			t.Errorf("%s: context %d, want %d", m.ID, m.Context, want[m.ID])
		}
	}
	if len(got) != 7 {
		t.Errorf("%d models, want 7", len(got))
	}
}

// Compacting a near-1M-token conversation: the transcript is written into the request message
// by message, so the heap grows by little more than one message, not by the whole conversation.
func TestCompactMemory(t *testing.T) {
	var got atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n, _ := io.Copy(io.Discard, r.Body)
		got.Store(n)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"short summary\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()
	a := compactAgent(t, srv.URL+"/v1", 1_000_000)
	block := strings.Repeat("some file contents line\n", 1400) // ~33 KB
	for i := 0; len(a.history) < 180; i++ {
		id := fmt.Sprint("c", i)
		a.history = append(a.history, Message{Role: "assistant", Content: "step", ToolCalls: []ToolCall{{ID: id}}},
			Message{Role: "tool", ToolCallID: id, Content: block + fmt.Sprint(i)})
	}
	size := a.contextBytes()
	var peak atomic.Uint64
	stop := make(chan struct{})
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	base := ms.HeapAlloc
	go func() {
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(time.Millisecond):
				runtime.ReadMemStats(&ms)
				if ms.HeapAlloc > peak.Load() {
					peak.Store(ms.HeapAlloc)
				}
			}
		}
	}()
	if err := a.compact(context.Background(), true); err != nil {
		t.Fatal(err)
	}
	close(stop)
	grew := int64(peak.Load()) - int64(base)
	t.Logf("conversation %d KB (~%dk tokens): request %d KB, heap +%d KB at peak while compacting",
		size>>10, a.tokens(size)/1000, got.Load()>>10, grew>>10)
	if got.Load() < int64(size) {
		t.Fatalf("request %d bytes, conversation %d: transcript incomplete", got.Load(), size)
	}
	if grew > 1<<20 {
		t.Fatalf("heap grew %d KB while compacting; want under 1 MB", grew>>10)
	}
}

func TestKTok(t *testing.T) {
	for n, want := range map[int]string{950: "950", 1000: "1k", 181_400: "181k", 1_000_000: "1M", 1_048_576: "1.05M", 1_500_000: "1.5M"} {
		if got := kTok(n); got != want {
			t.Errorf("kTok(%d) = %q, want %q", n, got, want)
		}
	}
}

func TestContextView(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[{"id":"fake","limit":{"context":256000}}]}`)
	}))
	defer srv.Close()
	a := compactAgent(t, srv.URL, 300_000)
	a.history = []Message{{Role: "user", Content: compactHead + "earlier work" + compactFoot},
		{Role: "user", Content: "fix the bug"},
		{Role: "assistant", Content: "looking", ToolCalls: []ToolCall{{ID: "1"}, {ID: "2"}}},
		{Role: "tool", ToolCallID: "1", Content: prunedStub}, {Role: "tool", ToolCallID: "2", Content: strings.Repeat("x", 30000)},
		{Role: "assistant", Content: "fixed"}}
	a.cx.ratio, a.cx.model = 0.25, a.cfg.modelRef()
	a.cx.lastPrompt = 12345
	r, w, _ := os.Pipe()
	stdout := os.Stdout
	os.Stdout = w
	a.showContext()
	w.Close()
	os.Stdout = stdout
	b, _ := io.ReadAll(r)
	out := string(b)
	used := a.tokens(a.contextBytes())
	for _, want := range []string{
		fmt.Sprintf("context ~%s of 200k tokens (%d%%), compacts at 180k", kTok(used), used*100/200_000),
		"summary", "earlier conversation, compacted", "your messages", "1 message", "2 replies", "2 calls",
		"tool results", "7.5k  2 results (1 old one trimmed)", "fake, takes up to 256k; your limit 300k is lowered to 200k for it",
		"the last request was 12,345 tokens", "0.25 tokens per byte", "|"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// A command that tries to prompt on the terminal (sudo's password, ssh's passphrase) has none:
// it fails at once instead of hanging, and the model is told to ask the user to run it.
func TestBashHasNoTerminal(t *testing.T) {
	start := time.Now()
	out, err := runBash(context.Background(), json.RawMessage(`{"command":"read -r x < /dev/tty; echo got $x","timeout":20}`))
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("took %v: it waited for the terminal", d)
	}
	if err != nil || !strings.Contains(out, "No such device or address") || !strings.Contains(out, "harness prompt: !read -r x < /dev/tty; echo got $x]") {
		t.Fatalf("got %q, %v", out, err)
	}
	if cmd, ok := terminalHint(out); !ok || cmd != "read -r x < /dev/tty; echo got $x" {
		t.Fatalf("hint for the user: %q %v", cmd, ok)
	}
	out, _ = runBash(context.Background(), json.RawMessage(`{"command":"echo fine; exit 3"}`))
	if strings.Contains(out, "harness:") {
		t.Fatalf("note added to an unrelated failure: %q", out)
	}
}
