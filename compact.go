package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
	"unicode/utf8"
)

// Context limit and compaction. The user picks a limit (100k-1M tokens, /config); 10% before it
// the older part of the conversation is summarized by the model and replaced with the summary,
// keeping the most recent part (up to 10% of the limit) word for word. Checked before every
// request, so a long tool loop compacts in the middle of a turn too.
//
// Token counts come from the server: each reply reports the prompt tokens of the request, which
// gives tokens per byte of what was sent; the next request's size is its bytes times that ratio.

const (
	ctxStep         = 100_000
	ctxMax          = 1_000_000
	ctxDefault      = 200_000
	defaultTokRatio = 1.0 / 3 // tokens per byte until the server has reported a count
	capLookupAt     = 30_000  // look up the model's own maximum once the context gets this big
	summaryMax      = 16_000  // output tokens for a summary
	shortToolOut    = 1500    // tool output bytes per result when a summary request is too long
)

type ctxState struct {
	ratio      float64 // prompt tokens per request byte, learned from the server's counts
	model      string  // model the fields below belong to
	looked     bool    // the model's maximum was looked up
	cap        int     // the model's maximum from /models (0 = unknown)
	learned    int     // the provider rejected a request as too long; its stated maximum
	failedAt   int     // estimate at the last failed compaction (don't retry until it grows)
	fails      int     // failed compactions in a row: each doubles the growth needed to retry
	lastPrompt int     // prompt tokens of the last request, as the provider counted them
}

// contextLimit is the saved setting: 100k steps from 100k to 1M, default 200k.
func (s *Settings) contextLimit() int {
	if v := s.ContextLimit; v >= ctxStep && v <= ctxMax && v%ctxStep == 0 {
		return v
	}
	return ctxDefault
}

// fitLimit lowers a limit to what the model takes: the largest 100k step within its maximum,
// or the maximum itself when it is below 100k.
func fitLimit(set, modelMax int) int {
	if modelMax <= 0 || set <= modelMax {
		return set
	}
	if s := modelMax / ctxStep * ctxStep; s > 0 {
		return s
	}
	return modelMax
}

// newConversation forgets what belonged to the previous conversation (/new, /sessions).
func (a *Agent) newConversation() {
	c := a.ctx()
	c.lastPrompt, c.failedAt, c.fails = 0, 0, 0
}

func (a *Agent) ratio() float64 {
	if a.cx.ratio == 0 {
		return defaultTokRatio
	}
	return a.cx.ratio
}

// ctx returns the state for the active model, starting fresh when the model changed (the
// learned ratio is kept: it is re-learned from the next reply anyway).
func (a *Agent) ctx() *ctxState {
	if ref := a.cfg.modelRef(); a.cx.model != ref {
		a.cx = ctxState{ratio: a.cx.ratio, model: ref}
	}
	return &a.cx
}

// ctxLimit is the limit in effect for the active model.
func (a *Agent) ctxLimit() int {
	c := a.ctx()
	lim := fitLimit(a.cfg.Settings.contextLimit(), c.cap)
	if c.learned > 0 && c.learned < lim {
		lim = c.learned
	}
	return lim
}

// lookupCap reads the model's maximum context from the provider's model list, once per model
// (the list is cached for the run). Says so when it lowers the chosen limit.
func (a *Agent) lookupCap() {
	c := a.ctx()
	if c.looked {
		return
	}
	c.looked = true
	if info, err := a.cfg.modelInfo(); err == nil && info.Context > 0 {
		a.setCap(info.Context)
	}
}

func (a *Agent) setCap(n int) {
	c := a.ctx()
	c.looked, c.cap = true, n
	if set := a.cfg.Settings.contextLimit(); fitLimit(set, n) < set {
		lim := a.ctxLimit()
		a.ui.Info(fmt.Sprintf("%s takes up to %s tokens: using a %s context limit (compacts at %s)",
			a.cfg.modelRef(), kTok(n), kTok(lim), kTok(lim/10*9)))
	}
}

func msgBytes(m *Message) int {
	n := len(m.Role) + len(m.Content) + len(m.ReasoningContent) + len(m.ToolCallID) + 16
	for i := range m.ToolCalls {
		f := &m.ToolCalls[i]
		n += len(f.ID) + len(f.Function.Name) + len(f.Function.Arguments) + 32
	}
	return n
}

// contextBytes is the size of what the next request sends: system prompt, tool schemas, history.
func (a *Agent) contextBytes() int {
	n := msgBytes(&a.system)
	for _, s := range toolSchemas() {
		n += len(s)
	}
	for i := range a.history {
		n += msgBytes(&a.history[i])
	}
	return n
}

func (a *Agent) tokens(bytes int) int { return int(float64(bytes) * a.ratio()) }

// learnRatio records the server's prompt token count for a request of the given size.
func (a *Agent) learnRatio(promptTokens, bytes int) {
	if bytes > 0 {
		if r := float64(promptTokens) / float64(bytes); r >= 0.05 && r <= 1.5 {
			a.cx.ratio = r
		}
	}
}

// pruneLimit is when old tool outputs are replaced by a stub: once they pass 60% of the limit.
func pruneLimit(limit int, ratio float64) int { return int(float64(limit) * 0.6 / ratio) }

// compactIfNeeded runs before every request: it compacts when the request would pass 90% of the
// limit. Returns the request's estimated tokens and bytes. Only a cancel is returned as an error;
// a failed compaction is reported and the request goes ahead.
func (a *Agent) compactIfNeeded(ctx context.Context) (est, bytes int, err error) {
	bytes = a.contextBytes()
	est = a.tokens(bytes)
	if est >= capLookupAt {
		a.lookupCap()
	}
	c, lim := a.ctx(), a.ctxLimit()
	if est < lim/10*9 || (c.fails > 0 && est < c.failedAt+(lim/10)<<min(c.fails-1, 4)) {
		return est, bytes, nil
	}
	if err := a.compact(ctx, false); err != nil {
		if ctx.Err() != nil {
			return 0, 0, ctx.Err()
		}
		c = a.ctx()
		c.failedAt = est
		c.fails++
		a.ui.Warn("compacting failed: " + err.Error() + " (continuing without it)")
	}
	bytes = a.contextBytes()
	return a.tokens(bytes), bytes, nil
}

// learnOverflow handles the provider rejecting a request as too long: the smallest number in
// its message is taken as the real maximum (e.g. "maximum context length is 128000 tokens.
// However, you requested 130567"), else the request's own estimate.
func (a *Agent) learnOverflow(err error, est int) {
	var he *httpError
	n := est
	if errors.As(err, &he) {
		if m := smallestNumber(he.body, 1000); m > 0 && m < n {
			n = m
		}
	}
	c := a.ctx()
	if n > 0 && (c.learned == 0 || n < c.learned) {
		c.learned = n
	}
	lim := a.ctxLimit()
	a.ui.Warn(fmt.Sprintf("the provider says the context is too long (~%s tokens); compacting, and at %s from now on",
		kTok(est), kTok(lim/10*9)))
}

func smallestNumber(s string, min int) int {
	best := 0
	for i := 0; i < len(s); {
		if s[i] < '0' || s[i] > '9' {
			i++
			continue
		}
		v := 0
		for ; i < len(s) && (s[i] >= '0' && s[i] <= '9' || s[i] == ','); i++ {
			if s[i] != ',' && v < 1e12 {
				v = v*10 + int(s[i]-'0')
			}
		}
		if v >= min && (best == 0 || v < best) {
			best = v
		}
	}
	return best
}

// isContextOverflow reports whether a request failed for being longer than the model takes.
func isContextOverflow(err error) bool {
	var he *httpError
	if !errors.As(err, &he) || (he.code != 400 && he.code != 413 && he.code != 422) {
		return false
	}
	b := strings.ToLower(he.body)
	for _, s := range []string{"context length", "context_length", "context window", "context_window",
		"maximum context", "too long", "too many tokens", "token count exceeds", "maximum number of tokens",
		"reduce the length", "too large"} {
		if strings.Contains(b, s) {
			return true
		}
	}
	return false
}

var errNothingToCompact = errors.New("nothing to compact yet")

// compactNow is /compact: the whole conversation becomes a summary.
func (a *Agent) compactNow(ctx context.Context) error {
	if len(a.history) == 0 {
		a.ui.Info("nothing to compact yet")
		return nil
	}
	if len(a.history) == 1 && strings.HasPrefix(a.history[0].Content, compactHead) {
		a.ui.Info("already compacted: the conversation is just the summary")
		return nil
	}
	return a.compact(ctx, true)
}

// tailStart picks where the kept recent part begins: the earliest point from which the rest
// fits in budget bytes and which doesn't separate tool calls from their results (a user or an
// assistant message, never a tool result). len(h) keeps nothing; it never returns 0.
func tailStart(h []Message, budget int) int {
	k, size := len(h), 0
	for i := len(h) - 1; i >= 1; i-- {
		if size += msgBytes(&h[i]); size > budget {
			break
		}
		if h[i].Role != "tool" {
			k = i
		}
	}
	return k
}

// compact summarizes the older part of the conversation and replaces it with the summary. all
// summarizes everything (/compact); otherwise the most recent part, up to 10% of the limit, is
// kept as it is. On any failure the conversation stays as it was.
func (a *Agent) compact(ctx context.Context, all bool) error {
	h := a.history
	lim := a.ctxLimit()
	k := len(h)
	if !all {
		k = tailStart(h, int(float64(lim/10)/a.ratio()))
	}
	if k == 0 {
		return errNothingToCompact
	}
	before := a.tokens(a.contextBytes())
	a.ui.Info(fmt.Sprintf("compacting context (~%s of %s tokens)...", kTok(before), kTok(lim)))
	start := time.Now()
	summary, err := a.summarize(ctx, h[:k], false)
	if err != nil && isContextOverflow(err) && ctx.Err() == nil {
		summary, err = a.summarize(ctx, h[:k], true) // too long even for that: shorten tool outputs
	}
	if err != nil {
		return err
	}
	nh := make([]Message, 0, 1+len(h)-k)
	nh = append(nh, Message{Role: "user", Content: compactHead + summary + compactFoot})
	nh = append(nh, h[k:]...)
	if err := a.session.Compact(nh); err != nil {
		a.ui.Warn("session save failed: " + err.Error())
	}
	clear(h) // the old messages are garbage now; drop them before the next allocation
	a.history = nh
	c := a.ctx()
	c.failedAt, c.fails = 0, 0
	after := a.tokens(a.contextBytes())
	a.ui.Compacted(before, after)
	a.ui.Info(fmt.Sprintf("compacted: ~%s -> ~%s tokens, %d recent messages kept (%.0fs)",
		kTok(before), kTok(after), len(nh)-1, time.Since(start).Seconds()))
	return nil
}

const (
	compactHead = "[The earlier part of this conversation was compacted to save context. Summary of it, written for you to continue the work:]\n\n"
	compactFoot = "\n\n[End of summary. The conversation continues from here.]"

	compactSystem = `You compact a long conversation between a user and a coding agent so the agent can continue the work in a fresh context. Your summary replaces the transcript: anything you leave out is lost to the agent.

Write a handoff summary with these parts:
1. Goal: what the user wants overall.
2. User instructions: every request, constraint and preference the user gave, in order. Quote the user's exact words where the wording matters.
3. Decisions: what was decided and why.
4. Files: each file created, changed or read that matters, its current state, and key details (names, functions, paths, values).
5. Commands and results: what was run and what came out, including errors and how they were fixed.
6. State: what is done, what is in progress, and the exact next steps.

Be specific and dense: keep names, paths, numbers and error messages exact. No filler. Stay under 1500 words. Do not call tools; answer with the summary only.`

	transcriptIntro = "Transcript of the conversation so far:\n"
	transcriptOutro = "\n\n[end of transcript]\n\nWrite the handoff summary now."
)

// summarize asks the model for a summary of msgs. The transcript is written into the request
// message by message (see writeTranscript), never built as one string. short cuts each tool
// output to its first shortToolOut bytes.
func (a *Agent) summarize(ctx context.Context, msgs []Message, short bool) (string, error) {
	req := &chatRequest{Model: a.cfg.Model, Messages: []Message{{Role: "system", Content: compactSystem}},
		Transcript: msgs, ShortTools: short, MaxTokens: min(a.cfg.MaxTokens, summaryMax),
		ReasoningEffort: a.cfg.effort(), Stream: true}
	req.StreamOptions.IncludeUsage = true
	msg, _, err := a.client.StreamReq(ctx, req, StreamHandlers{})
	if err != nil {
		return "", err
	}
	s := strings.TrimSpace(msg.Content)
	if s == "" {
		return "", errors.New("the model returned an empty summary")
	}
	return s, nil
}

// writeTranscript writes msgs as the content of one user message.
func writeTranscript(w *bufio.Writer, msgs []Message, short bool) {
	w.WriteString(`{"role":"user","content":"`)
	writeJSONChars(w, transcriptIntro)
	for i := range msgs {
		m := &msgs[i]
		switch m.Role {
		case "user":
			if strings.HasPrefix(m.Content, compactHead) {
				writeJSONChars(w, "\n\n[summary of the conversation before this point]\n")
				writeJSONChars(w, strings.TrimSuffix(strings.TrimPrefix(m.Content, compactHead), compactFoot))
			} else {
				writeJSONChars(w, "\n\n[user]\n")
				writeJSONChars(w, m.Content)
			}
		case "assistant":
			if m.Content != "" {
				writeJSONChars(w, "\n\n[assistant]\n")
				writeJSONChars(w, m.Content)
			}
			for j := range m.ToolCalls {
				writeJSONChars(w, "\n[tool call] ")
				writeJSONChars(w, m.ToolCalls[j].Function.Name)
				writeJSONChars(w, " ")
				writeJSONChars(w, m.ToolCalls[j].Function.Arguments)
			}
		case "tool":
			writeJSONChars(w, "\n[tool result]\n")
			out := m.Content
			if short && len(out) > shortToolOut {
				cut := shortToolOut
				for cut > 0 && !utf8.RuneStart(out[cut]) {
					cut--
				}
				writeJSONChars(w, out[:cut])
				writeJSONChars(w, fmt.Sprintf("\n[... %d more bytes]", len(out)-cut))
				continue
			}
			writeJSONChars(w, out)
		}
	}
	writeJSONChars(w, transcriptOutro)
	w.WriteString(`"}`)
}

const hexDigits = "0123456789abcdef"

// writeJSONChars writes s as the inside of a JSON string, without allocating. Invalid UTF-8
// becomes U+FFFD, as encoding/json does.
func writeJSONChars(w *bufio.Writer, s string) {
	start := 0
	for i := 0; i < len(s); {
		c := s[i]
		if c < utf8.RuneSelf {
			if c >= 0x20 && c != '"' && c != '\\' {
				i++
				continue
			}
			w.WriteString(s[start:i])
			switch c {
			case '"':
				w.WriteString(`\"`)
			case '\\':
				w.WriteString(`\\`)
			case '\n':
				w.WriteString(`\n`)
			case '\r':
				w.WriteString(`\r`)
			case '\t':
				w.WriteString(`\t`)
			default:
				w.WriteString(`\u00`)
				w.WriteByte(hexDigits[c>>4])
				w.WriteByte(hexDigits[c&15])
			}
			i++
			start = i
			continue
		}
		if r, size := utf8.DecodeRuneInString(s[i:]); r == utf8.RuneError && size == 1 {
			w.WriteString(s[start:i])
			w.WriteString(`\ufffd`)
			i++
			start = i
		} else {
			i += size
		}
	}
	w.WriteString(s[start:])
}

// kTok formats a token count: 181k, 1M, 1.05M, 950.
func kTok(n int) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprint(math.Round(float64(n)/1e4)/100) + "M"
	case n >= 1000:
		return fmt.Sprintf("%dk", (n+500)/1000)
	}
	return fmt.Sprint(n)
}
