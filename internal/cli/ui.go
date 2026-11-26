package cli

import (
	"fmt"
	"os"
	"strings"
	"time"

	"harness/internal/markdown"
)

// UI is a line-based terminal printer. Colors (and markdown) only when stdout is a terminal.
type UI struct {
	color       bool
	showThink   bool
	inReasoning bool
	thinkShown  bool
	wroteText   bool
	markdown    bool // render replies as markdown (needs colour)
	md          markdown.Stream
	ev          *events // --json: events on stdout instead of terminal output; notices go to stderr
}

func NewUI() *UI {
	st, err := os.Stdout.Stat()
	u := &UI{color: err == nil && st.Mode()&os.ModeCharDevice != 0 && os.Getenv("NO_COLOR") == "", markdown: true}
	if u.color {
		live.width, live.height = termSize()
		switch os.Getenv("TERM") { // links stay underlined text there, without the clickable codes
		case "", "dumb", "linux":
			markdown.DisableHyperlinks()
		}
	}
	return u
}

func (u *UI) renderMD() bool { return u.color && u.markdown }

func (u *UI) c(code, s string) string {
	if !u.color {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (u *UI) dim(s string) string { return u.c("2", s) }

func (u *UI) BeginAssistant() {
	u.inReasoning, u.thinkShown, u.wroteText = false, false, false
	if u.renderMD() {
		u.md.Output = markdown.Output{Width: outWidth, Write: uiOut, ReplaceLine: liveReplaceLine}
		u.md.Reset()
	}
}

// out and errOut print through liveWrite, which keeps the input box below the output.
func uiOut(s string) { liveWrite(os.Stdout, s) }
func uiErr(s string) { liveWrite(os.Stderr, s) }

func (u *UI) EndAssistant() {
	if u.ev != nil {
		return
	}
	switch {
	case u.wroteText && u.renderMD():
		u.md.Flush() // renders what is pending and ends the line
	case u.inReasoning || u.wroteText:
		uiOut("\n")
	}
	u.inReasoning = false
}

func (u *UI) Reasoning(s string) {
	if u.ev != nil {
		if u.ev.reasoning {
			u.ev.delta("reasoning", s)
		}
		return
	}
	if u.showThink {
		u.inReasoning = true
		uiOut(u.dim(s))
	} else if !u.thinkShown {
		u.thinkShown = true
		u.inReasoning = true
		uiOut(u.dim("thinking..."))
	}
}

func (u *UI) Text(s string) {
	if u.ev != nil {
		u.ev.delta("text", s)
		return
	}
	if u.inReasoning {
		u.inReasoning = false
		uiOut("\n")
	}
	u.wroteText = true
	if u.renderMD() {
		u.md.Write(s)
		return
	}
	uiOut(s)
}

// Assistant is the whole text of a model reply, once it has ended.
func (u *UI) Assistant(text string) {
	if u.ev != nil {
		u.ev.assistant(text)
	}
}

// Usage reports one model request's token counts.
func (u *UI) Usage(t Usage) {
	if u.ev != nil && t.PromptTokens+t.CompletionTokens > 0 {
		u.ev.usage(t)
	}
}

func (u *UI) Compacted(before, after int) {
	if u.ev != nil {
		u.ev.compacted(before, after)
	}
}

// ToolCall shows a tool call; step is the turn's tool round (1, 2, ...).
func (u *UI) ToolCall(id, name, args string, step int) {
	if u.ev != nil {
		u.ev.toolCall(id, name, args, step)
		return
	}
	uiOut(u.c("36", "> "+name) + " " + summarizeArgs(args) + "\n")
}

func (u *UI) ToolResult(id, name, out string, isErr bool, d time.Duration, step int) {
	if u.ev != nil {
		u.ev.toolResult(id, name, out, isErr, d, step)
		return
	}
	lines := strings.Split(strings.TrimRight(out, "\n"), "\n")
	head := lines[0]
	if len(head) > 120 {
		head = head[:120] + "..."
	}
	more := ""
	if len(lines) > 1 {
		more = fmt.Sprintf("  (+%d lines)", len(lines)-1)
	}
	uiOut(u.dim("  "+head+more) + "\n")
}

func (u *UI) Stats(t Usage, d time.Duration) {
	if u.ev != nil {
		return
	}
	uiOut(u.dim(fmt.Sprintf("[in %d tok | out %d tok | %.1fs]", t.PromptTokens, t.CompletionTokens, d.Seconds())) + "\n")
}

func (u *UI) Warn(s string) {
	if u.ev != nil {
		os.Stderr.WriteString("warning: " + s + "\n")
		u.ev.warning(s, "", nil)
		return
	}
	uiErr(u.c("33", "! "+s) + "\n")
}

// WarnCode is Warn with a code and the things it is about, for --json.
func (u *UI) WarnCode(s, code string, what []string) {
	if u.ev != nil {
		os.Stderr.WriteString("warning: " + s + "\n")
		u.ev.warning(s, code, what)
		return
	}
	u.Info(s)
}

// Pruned counts old tool outputs replaced by a stub (reported in done).
func (u *UI) Pruned(n int) {
	if u.ev != nil {
		u.ev.pruned(n)
	}
}

func (u *UI) Error(s string) {
	if u.ev != nil {
		os.Stderr.WriteString("error: " + s + "\n")
		return
	}
	uiErr(u.c("31", "error: "+s) + "\n")
}

func (u *UI) Info(s string) {
	if u.ev != nil {
		os.Stderr.WriteString(s + "\n")
		return
	}
	uiOut(u.dim(s) + "\n")
}
