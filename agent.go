package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"
	"unsafe"
)

const maxSteps = 100

// errStepLimit ends a turn that used up its tool rounds (--max-steps, or maxSteps requests).
var errStepLimit = errors.New("step limit reached")

type Agent struct {
	cfg     *Config
	client  *Client
	session *Session
	system  Message
	history []Message
	ui      *UI

	ed             *editor // prompt editor, also used for input fields in menus (nil with -p)
	pendingTurn    string  // set by a command (e.g. /skills name task) to run as the next turn
	pendingCompact bool    // set by /compact: runs like a turn
	shellDir       string  // where "!cmd" runs; "!cd" changes it, the model's tools don't follow
	prefill        string  // text to start the next prompt with
	cx             ctxState
	maxRounds      int       // --max-steps: tool rounds per turn (0: up to maxSteps requests)
	readonly       bool      // --readonly (the system prompt says so)
	sysHash        [3]string // hashes of the system prompt's parts (see prefixHashes)
}

func (a *Agent) push(m Message) {
	// Valid UTF-8 only: invalid bytes are sent as \ufffd but would load back as the character
	// itself, and the next process's request would differ (no prompt cache).
	if !utf8.ValidString(m.Content) {
		m.Content = strings.ToValidUTF8(m.Content, "\uFFFD")
	}
	a.history = append(a.history, m)
	if err := a.session.Append(m); err != nil {
		a.ui.Warn("session save failed: " + err.Error())
	}
}

// Turn runs the model/tool loop for one user message until the model stops calling tools.
func (a *Agent) Turn(ctx context.Context, input string) error {
	a.push(Message{Role: "user", Content: a.session.withDate(input)})
	defer a.stripReasoning()
	start := time.Now()
	var total Usage
	retried := false
	rounds := 0
	for step := 0; step < maxSteps; step++ {
		est, bytes, err := a.compactIfNeeded(ctx)
		if err != nil {
			return err
		}
		msgs := make([]Message, 0, len(a.history)+1)
		msgs = append(append(msgs, a.system), a.history...)
		a.ui.BeginAssistant()
		msg, usage, err := a.client.Stream(ctx, msgs, toolSchemas(), StreamHandlers{
			OnText:      a.ui.Text,
			OnReasoning: a.ui.Reasoning,
		})
		a.ui.EndAssistant()
		if usage.PromptTokens > 0 {
			a.learnRatio(usage.PromptTokens, bytes)
			a.ctx().lastPrompt = usage.PromptTokens
		}
		total.PromptTokens = usage.PromptTokens
		total.CompletionTokens += usage.CompletionTokens
		if err != nil && !retried && msg.Content == "" && len(msg.ToolCalls) == 0 && isContextOverflow(err) {
			retried = true // too long for the provider after all: compact now and send it again, once
			a.learnOverflow(err, est)
			cerr := a.compact(ctx, false)
			if cerr == nil {
				continue
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			a.ui.Warn("compacting failed: " + cerr.Error())
		}
		if err != nil {
			if msg.Content != "" {
				msg.ToolCalls = nil
				msg.ReasoningContent = ""
				a.push(msg)
				a.ui.Assistant(msg.Content)
			}
			a.ui.Usage(usage)
			return err
		}
		a.push(msg)
		a.ui.Assistant(msg.Content)
		a.ui.Usage(usage)
		if len(msg.ToolCalls) == 0 {
			if steer := takeSteer(); steer != "" && ctx.Err() == nil { // typed during the reply
				a.steerIn(steer)
				continue
			}
			a.ui.Stats(total, time.Since(start))
			return nil
		}
		for _, tc := range msg.ToolCalls {
			var out string
			if ctx.Err() != nil {
				out = "error: cancelled by user"
			} else {
				a.ui.ToolCall(tc.ID, tc.Function.Name, tc.Function.Arguments, rounds+1)
				t0 := time.Now()
				var isErr bool
				out, isErr = runTool(ctx, tc.Function.Name, tc.Function.Arguments)
				a.ui.ToolResult(tc.ID, tc.Function.Name, out, isErr, time.Since(t0), rounds+1)
				if cmd, ok := terminalHint(out); ok { // said here too: the model may not pass it on
					a.ui.Warn("that needs your terminal (e.g. a password); to run it yourself, type:  !" + cmd)
				}
			}
			a.push(Message{Role: "tool", ToolCallID: tc.ID, Content: out})
		}
		a.prune()
		if a.ui.ev != nil {
			a.ui.ev.step()
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if rounds++; a.maxRounds > 0 && rounds >= a.maxRounds {
			return fmt.Errorf("stopped after %d tool rounds (--max-steps): %w", rounds, errStepLimit)
		}
		if steer := takeSteer(); steer != "" { // steering: in before the model's next step
			a.steerIn(steer)
		}
	}
	return fmt.Errorf("stopped after %d steps: %w", maxSteps, errStepLimit)
}

func (a *Agent) steerIn(text string) {
	a.showPrompt(text)
	a.push(Message{Role: "user", Content: text})
}

// showPrompt prints a message as it is sent to the model, styled like the input box.
func (a *Agent) showPrompt(text string) {
	if a.ed == nil || !a.ed.tty {
		return
	}
	live.mu.Lock()
	defer live.mu.Unlock()
	w := a.ed.appendStatic(nil, text)
	writeLocked(os.Stdout, unsafe.String(unsafe.SliceData(w), len(w)))
}

// Reasoning is only needed while a tool loop is in flight; drop it after the turn to save memory and tokens.
func (a *Agent) stripReasoning() {
	for i := range a.history {
		a.history[i].ReasoningContent = ""
	}
	a.prune()
}

// prune stubs old tool outputs past the limit and records the decision in the session, so the
// next process replays it (see sessionRecord).
func (a *Agent) prune() {
	above := pruneLimit(a.ctxLimit(), a.ratio())
	n, from := pruneToolOutputs(a.history, above, above/2)
	if n == 0 {
		return
	}
	if err := a.session.record(sessionRecord{Prune: &from}); err != nil {
		a.ui.Warn("session save failed: " + err.Error())
	}
	a.ui.Pruned(n)
}

// Old tool outputs dominate history size. Once they exceed above bytes (60% of the context
// limit, see pruneLimit), replace the oldest with a stub, always keeping the newest keep bytes
// intact. Pruning in one big step (rather than a sliding window) keeps the request prefix
// stable for provider prompt caching. The full output stays in the session file on disk.
const prunedStub = "[old tool output removed to save memory; rerun the tool if needed]"

// It returns how many outputs it replaced and the index before which all of them are replaced.
func pruneToolOutputs(h []Message, pruneAbove, pruneKeep int) (pruned, keepFrom int) {
	total := 0
	for _, m := range h {
		if m.Role == "tool" {
			total += len(m.Content)
		}
	}
	if total <= pruneAbove {
		return 0, 0
	}
	// Find where the protected newest pruneKeep bytes begin.
	keepFrom = len(h)
	kept := 0
	for i := len(h) - 1; i >= 0; i-- {
		if h[i].Role == "tool" {
			if kept+len(h[i].Content) > pruneKeep {
				break
			}
			kept += len(h[i].Content)
		}
		keepFrom = i
	}
	for i := 0; i < keepFrom; i++ {
		if h[i].Role == "tool" && len(h[i].Content) > len(prunedStub) {
			h[i].Content = prunedStub
			pruned++
		}
	}
	return pruned, keepFrom
}

// turnStatus is how a turn ended, as done reports it.
func turnStatus(err error) string {
	switch {
	case err == nil:
		return "completed"
	case errors.Is(err, errStepLimit):
		return "step_limit"
	case errors.Is(err, context.Canceled):
		return "cancelled"
	}
	return "error"
}

// endTurn saves the state after a turn (see sessionStat).
func (a *Agent) endTurn(err error) {
	s := a.session
	c := a.ctx()
	st := sessionStat{Messages: s.count, Status: turnStatus(err), Model: a.cfg.modelRef(),
		ContextTokens: a.tokens(a.contextBytes()), Ratio: c.ratio, ModelContext: c.cap, LearnedLimit: c.learned,
		Prefix: a.prefixHashes(), LastUser: s.lastUser}
	s.stat = st
	if err := s.record(sessionRecord{Stat: &st}); err != nil {
		a.ui.Warn("session save failed: " + err.Error())
	}
}

// resumeState takes over what the session's last run learned (token ratio, the model's context
// maximum), so this run estimates, prunes and compacts as that one would have.
func (a *Agent) resumeState() {
	st := &a.session.stat
	a.cx = ctxState{ratio: st.Ratio}
	if st.Model == a.cfg.modelRef() {
		a.cx.model, a.cx.cap, a.cx.looked, a.cx.learned = st.Model, st.ModelContext, st.ModelContext > 0, st.LearnedLimit
	}
}

// buildSystem sets the system prompt for the session: its date, the folder's AGENTS.md files,
// the tool notes and skills. The parts are hashed for prefixHashes.
func (a *Agent) buildSystem() {
	base, agentsMD := buildSystemPrompt(a.cfg, a.session.date())
	note, sk := toolsNote(a.readonly), skillPromptSection()
	a.system = Message{Role: "system", Content: base + agentsMD + note + sk}
	a.sysHash = [3]string{hashHex(base, note), hashHex(agentsMD), hashHex(sk)}
}

// prefixHashes describes what the next request sends before the conversation.
func (a *Agent) prefixHashes() *prefixParts {
	h := uint32(2166136261)
	for _, s := range toolSchemas() {
		h = fnv32(h, s)
	}
	return &prefixParts{System: a.sysHash[0], AgentsMD: a.sysHash[1], Skills: a.sysHash[2], Tools: fmt.Sprintf("%08x", h)}
}

// prefixHash is one hash of the whole prefix and the model, for the start event.
func prefixHash(p *prefixParts, model string) string {
	return hashHex(p.System, p.AgentsMD, p.Skills, p.Tools, model)
}

// prefixChanges names the parts that differ from a previous run's (nil if none or unknown).
func prefixChanges(old *prefixParts, oldModel string, cur *prefixParts, model string) []string {
	if old == nil {
		return nil
	}
	var what []string
	for _, c := range [...]struct {
		name string
		a, b string
	}{{"system", old.System, cur.System}, {"agents_md", old.AgentsMD, cur.AgentsMD}, {"skills", old.Skills, cur.Skills},
		{"tools", old.Tools, cur.Tools}, {"model", oldModel, model}} {
		if c.a != c.b && c.a != "" {
			what = append(what, c.name)
		}
	}
	return what
}

// fnv32 continues an FNV-1a hash over b.
func fnv32[T ~string | ~[]byte](h uint32, b T) uint32 {
	for i := 0; i < len(b); i++ {
		h = (h ^ uint32(b[i])) * 16777619
	}
	return h
}

func hashHex(parts ...string) string {
	h := uint32(2166136261)
	for _, p := range parts {
		h = fnv32(fnv32(h, p), "\x00")
	}
	return fmt.Sprintf("%08x", h)
}

func summarizeArgs(raw string) string {
	var m map[string]any
	if json.Unmarshal([]byte(raw), &m) != nil {
		return truncate(raw, 100)
	}
	for _, k := range []string{"command", "pattern", "path"} {
		if v, ok := m[k].(string); ok {
			s := v
			if k == "pattern" {
				if p, ok := m["path"].(string); ok {
					s += "  in " + p
				}
			}
			return truncate(s, 100)
		}
	}
	return truncate(strings.TrimSpace(raw), 100)
}
