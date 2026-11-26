package main

import (
	"fmt"
	"os"
	"strings"
)

// showContext is /context: what the next request would send, by part, against the limit.
// Sizes are bytes times the tokens-per-byte ratio learned from the provider's counts.
func (a *Agent) showContext() {
	if !a.ctx().looked {
		if _, cached := modelInfoCache[modelCacheKey(a.cfg.BaseURL, a.cfg.APIKey)]; !cached {
			a.ui.Info("loading models...")
		}
		a.lookupCap()
	}
	type part struct {
		name  string
		bytes int
		note  string
	}
	var sum, user, reply, calls, results part
	sum.name, user.name, reply.name, calls.name, results.name = "summary", "your messages", "replies", "tool calls", "tool results"
	nUser, nReply, nCalls, nResults, trimmed, nTools := 0, 0, 0, 0, 0, 0
	for i := range a.history {
		m := &a.history[i]
		switch m.Role {
		case "user":
			if strings.HasPrefix(m.Content, compactHead) {
				sum.bytes += msgBytes(m)
				continue
			}
			user.bytes += msgBytes(m)
			nUser++
		case "assistant":
			b := msgBytes(m)
			for j := range m.ToolCalls {
				f := &m.ToolCalls[j]
				cb := len(f.ID) + len(f.Function.Name) + len(f.Function.Arguments) + 32
				calls.bytes += cb
				b -= cb
			}
			reply.bytes += b
			nCalls += len(m.ToolCalls)
			if m.Content != "" {
				nReply++
			}
		case "tool":
			results.bytes += msgBytes(m)
			nResults++
			if m.Content == prunedStub {
				trimmed++
			}
		}
	}
	schemas := 0
	for _, s := range toolSchemas() {
		schemas += len(s)
		nTools++
	}
	user.note, reply.note, calls.note = plural(nUser, "message"), plural(nReply, "reply"), plural(nCalls, "call")
	results.note = plural(nResults, "result")
	if trimmed > 0 {
		results.note += fmt.Sprintf(" (%s trimmed)", plural(trimmed, "old one"))
	}
	if sum.bytes > 0 {
		sum.note = "earlier conversation, compacted"
	} else {
		sum.note = "not compacted yet"
	}
	parts := []part{{"system prompt", msgBytes(&a.system), "instructions, AGENTS.md, skill list"},
		{"tool definitions", schemas, plural(nTools, "tool")}, sum, user, reply, calls, results}

	total := 0
	for _, p := range parts {
		total += p.bytes
	}
	used, lim := a.tokens(total), a.ctxLimit()
	at := lim / 10 * 9
	pct := used * 100 / max(lim, 1)

	var b strings.Builder
	fmt.Fprintf(&b, "%s ~%s of %s tokens (%d%%), compacts at %s\n", a.ui.c("1", "context"), kTok(used), kTok(lim), pct, kTok(at))
	b.WriteString("  " + a.bar(used, lim, 40) + "\n")
	for _, p := range parts {
		fmt.Fprintf(&b, "  %-17s %7s  %s\n", p.name, tokText(a.tokens(p.bytes)), a.ui.dim(p.note))
	}
	free := at - used
	if free > 0 {
		fmt.Fprintf(&b, "%s ~%s before compacting, ~%s to the limit\n", a.ui.c("1", "free   "), kTok(free), kTok(lim-used))
	} else {
		fmt.Fprintf(&b, "%s none: it compacts before the next request\n", a.ui.c("1", "free   "))
	}
	c := a.ctx()
	model := a.cfg.modelRef()
	switch {
	case c.learned > 0 && c.learned <= lim:
		model += fmt.Sprintf(", rejected more than %s tokens", kTok(c.learned))
	case c.cap > 0:
		model += ", takes up to " + kTok(c.cap)
	default:
		model += ", maximum not reported by the provider"
	}
	if set := a.cfg.Settings.contextLimit(); set != lim {
		model += fmt.Sprintf("; your limit %s is lowered to %s for it", kTok(set), kTok(lim))
	}
	fmt.Fprintf(&b, "%s %s\n", a.ui.c("1", "model  "), model)
	if c.lastPrompt > 0 {
		fmt.Fprintf(&b, "%s the last request was %s tokens, as counted by the provider\n", a.ui.c("1", "counted"), withCommas(c.lastPrompt))
	}
	if a.cx.ratio > 0 {
		fmt.Fprintf(&b, "%s sizes use %.2f tokens per byte, measured from the provider's counts\n", a.ui.c("1", "method "), a.cx.ratio)
	} else {
		b.WriteString(a.ui.c("1", "method ") + " sizes are estimated (3 bytes per token) until the first reply gives a real count\n")
	}
	fmt.Fprintf(&b, "%s limit and compaction in /config; /compact summarizes now; old tool output is trimmed past %s\n",
		a.ui.c("1", "       "), kTok(lim*6/10))
	os.Stdout.WriteString(b.String())
}

// bar draws used/lim as a bar of width cells, with a mark where compaction starts.
func (a *Agent) bar(used, lim, width int) string {
	fill := min(width, used*width/max(lim, 1))
	mark := width * 9 / 10
	var b strings.Builder
	for i := 0; i < width; i++ {
		switch {
		case i < fill && a.ui.color:
			b.WriteString("█")
		case i < fill:
			b.WriteByte('#')
		case i == mark:
			b.WriteByte('|')
		case a.ui.color:
			b.WriteString("░")
		default:
			b.WriteByte('.')
		}
	}
	return b.String()
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	if strings.HasSuffix(word, "y") {
		return fmt.Sprintf("%d %sies", n, word[:len(word)-1])
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// tokText is a token count for the table: 0, 850, 3.1k, 45k.
func tokText(n int) string {
	switch {
	case n == 0:
		return "0"
	case n < 1000:
		return fmt.Sprint(n)
	case n < 10_000:
		return fmt.Sprintf("%.1fk", float64(n)/1000)
	}
	return kTok(n)
}

func withCommas(n int) string {
	s := fmt.Sprint(n)
	for i := len(s) - 3; i > 0; i -= 3 {
		s = s[:i] + "," + s[i:]
	}
	return s
}
