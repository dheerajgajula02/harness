package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"strconv"
	"sync"
	"time"
	"unicode/utf8"
)

// --json: one JSON event per line on stdout, written and flushed as it happens, for programs that
// run harness without a terminal (Bottie runs it over SSH, detached, and tails the file). Every
// event has type, seq (1, 2, 3 ... per process) and ts. "start" is the first line, "done" the
// last; nothing is written after "done". Warnings before "start" wait for it. With --input jsonl
// each turn ends with "turn_done". Events are encoded by hand into one reused buffer.

const eventOutputMax = 16 << 10 // tool output per tool_result event (the model gets its usual amount)

type events struct {
	mu          sync.Mutex
	w           *bufio.Writer
	seq         int
	started     bool     // "start" written
	held        []string // warnings before "start"
	closed      bool     // "done" written
	tmp         bytes.Buffer
	turn, total evStats
	reasoning   bool // --json-reasoning: emit reasoning deltas
}

// evStats are the counts done (the whole run) and turn_done (one turn) report.
type evStats struct {
	steps, prompt, completion, cached, cacheWrite, pruned int
	start                                                 time.Time
}

func newEvents(w io.Writer) *events {
	ev := &events{w: bufio.NewWriterSize(w, 32<<10)}
	ev.total.start = time.Now()
	ev.turn.start = ev.total.start
	return ev
}

// begin starts an event line: {"type":"...","seq":N,"ts":"..." (the caller adds fields and calls end).
func (e *events) begin(typ string) bool {
	if e.closed {
		return false
	}
	e.seq++
	w := e.w
	w.WriteString(`{"type":"`)
	w.WriteString(typ)
	w.WriteString(`","seq":`)
	var nb [32]byte
	w.Write(strconv.AppendInt(nb[:0], int64(e.seq), 10))
	w.WriteString(`,"ts":"`)
	w.Write(time.Now().UTC().AppendFormat(nb[:0], "2006-01-02T15:04:05.000Z07:00"))
	w.WriteByte('"')
	return true
}

func (e *events) end() {
	e.w.WriteString("}\n")
	e.w.Flush()
}

func (e *events) str(key, val string) {
	e.w.WriteString(`,"`)
	e.w.WriteString(key)
	e.w.WriteString(`":"`)
	writeJSONChars(e.w, val)
	e.w.WriteByte('"')
}

func (e *events) num(key string, n int) {
	e.w.WriteString(`,"`)
	e.w.WriteString(key)
	e.w.WriteString(`":`)
	var nb [24]byte
	e.w.Write(strconv.AppendInt(nb[:0], int64(n), 10))
}

func (e *events) boolean(key string, b bool) {
	e.w.WriteString(`,"`)
	e.w.WriteString(key)
	if b {
		e.w.WriteString(`":true`)
	} else {
		e.w.WriteString(`":false`)
	}
}

// startInfo is what the "start" event reports.
type startInfo struct {
	sessionID, cwd, model, forkedFrom string
	resumed                           bool
	modelFrom                         string // "flag", "session" or "default"
	contextLimit, contextTokens       int
	prefixHash                        string
}

func (e *events) start(s startInfo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.started || !e.begin("start") {
		return
	}
	e.started = true
	e.str("session_id", s.sessionID)
	e.boolean("resumed", s.resumed)
	if s.forkedFrom != "" {
		e.str("forked_from", s.forkedFrom)
	}
	e.str("cwd", s.cwd)
	e.str("model", s.model)
	if s.modelFrom != "" {
		e.str("model_from", s.modelFrom)
	}
	e.str("version", version)
	e.num("pid", os.Getpid())
	if s.contextLimit > 0 {
		e.num("context_limit", s.contextLimit)
		e.num("context_tokens", s.contextTokens)
	}
	if s.prefixHash != "" {
		e.str("prefix_hash", s.prefixHash)
	}
	e.end()
	for _, m := range e.held {
		if e.begin("warning") {
			e.str("message", m)
			e.end()
		}
	}
	e.held = nil
}

// delta is a streamed piece of reply text ("text") or reasoning ("reasoning").
func (e *events) delta(typ, s string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.begin(typ) {
		e.str("delta", s)
		e.end()
	}
}

func (e *events) assistant(text string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.begin("assistant") {
		e.str("text", text)
		e.end()
	}
}

func (e *events) toolCall(id, name, args string, step int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.begin("tool_call") {
		return
	}
	e.str("id", id)
	e.str("name", name)
	e.num("step", step)
	e.w.WriteString(`,"input":`)
	// The parsed arguments object, kept on one line; the raw string if it isn't valid JSON.
	e.tmp.Reset()
	if json.Compact(&e.tmp, []byte(args)) == nil {
		e.w.Write(e.tmp.Bytes())
	} else {
		e.w.WriteByte('"')
		writeJSONChars(e.w, args)
		e.w.WriteByte('"')
	}
	if e.tmp.Cap() > 64<<10 {
		e.tmp = bytes.Buffer{}
	}
	e.end()
}

func (e *events) toolResult(id, name, out string, isErr bool, d time.Duration, step int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.begin("tool_result") {
		return
	}
	e.str("id", id)
	e.str("name", name)
	e.num("step", step)
	truncated := len(out) > eventOutputMax
	if truncated {
		cut := eventOutputMax
		for cut > 0 && !utf8.RuneStart(out[cut]) {
			cut--
		}
		out = out[:cut]
	}
	e.str("output", out)
	e.boolean("truncated", truncated)
	e.boolean("is_error", isErr)
	e.num("ms", int(d.Milliseconds()))
	e.end()
}

func (e *events) usage(u Usage) {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, st := range [...]*evStats{&e.turn, &e.total} {
		st.prompt += u.PromptTokens
		st.completion += u.CompletionTokens
		st.cached += u.cached()
		st.cacheWrite += u.cacheWrite()
	}
	if e.begin("usage") {
		e.num("prompt_tokens", u.PromptTokens)
		e.num("completion_tokens", u.CompletionTokens)
		e.num("cached_tokens", u.cached())
		e.num("cache_write_tokens", u.cacheWrite())
		e.end()
	}
}

func (e *events) compacted(before, after int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.begin("compact") {
		e.num("tokens_before", before)
		e.num("tokens_after", after)
		e.end()
	}
}

// warning is a notice; code and what (optional) say what it is about, for programs.
func (e *events) warning(msg, code string, what []string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if !e.started && !e.closed {
		if len(e.held) < 50 {
			e.held = append(e.held, msg)
		}
		return
	}
	if !e.begin("warning") {
		return
	}
	e.str("message", msg)
	if code != "" {
		e.str("code", code)
	}
	if what != nil {
		e.w.WriteString(`,"what":[`)
		for i, s := range what {
			if i > 0 {
				e.w.WriteByte(',')
			}
			e.w.WriteByte('"')
			writeJSONChars(e.w, s)
			e.w.WriteByte('"')
		}
		e.w.WriteByte(']')
	}
	e.end()
}

func (e *events) step() {
	e.mu.Lock()
	e.turn.steps++
	e.total.steps++
	e.mu.Unlock()
}

func (e *events) pruned(n int) {
	e.mu.Lock()
	e.turn.pruned += n
	e.total.pruned += n
	e.mu.Unlock()
}

// endInfo is what "turn_done" and "done" report besides the counts.
type endInfo struct {
	sessionID, status, err string
	errCode                string // see errorCode
	httpStatus             int
	pid                    int // the holder, for "session in use"
	contextTokens          int // estimate of the next request
}

// turnDone ends a turn of an --input jsonl run, with that turn's counts.
func (e *events) turnDone(info endInfo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.begin("turn_done") {
		e.endFields(info, &e.turn)
	}
	e.turn = evStats{start: time.Now()}
}

// done writes the last event, with the whole run's counts; anything after it is dropped.
func (e *events) done(info endInfo) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if e.begin("done") {
		e.endFields(info, &e.total)
		e.closed = true
	}
}

func (e *events) endFields(info endInfo, st *evStats) {
	e.str("session_id", info.sessionID)
	e.str("status", info.status)
	if info.err != "" {
		e.str("error", info.err)
		e.str("error_code", info.errCode)
		if info.httpStatus > 0 {
			e.num("http_status", info.httpStatus)
		}
	}
	if info.pid > 0 {
		e.num("pid", info.pid)
	}
	e.num("steps", st.steps)
	e.num("prompt_tokens", st.prompt)
	e.num("completion_tokens", st.completion)
	e.num("cached_tokens", st.cached)
	e.num("cache_write_tokens", st.cacheWrite)
	e.num("pruned", st.pruned)
	if info.contextTokens > 0 {
		e.num("context_tokens", info.contextTokens)
	}
	e.num("ms", int(time.Since(st.start).Milliseconds()))
	e.end()
}
