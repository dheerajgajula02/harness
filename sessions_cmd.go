package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"
	"time"
	"unicode/utf8"
)

// harness sessions [--json] [--cwd DIR] [--limit N]                 most recently active first
// harness sessions show ID [--json] [--all] [--tail N] [--after K]  one message per line
// harness sessions rename ID TITLE
//
// For programs (Bottie) that list and read sessions on a machine. Both stream: the list reads
// only each file's first line and last few KB; show reads one record at a time.

const sessionsHelp = `usage: harness sessions [--json] [--cwd DIR] [--limit N]
       harness sessions show ID [--json] [--all] [--tail N] [--after K]
       harness sessions rename ID TITLE`

func runSessionsCommand(cfg *Config, args []string) int {
	if len(args) > 0 {
		switch args[0] {
		case "show":
			return runSessionsShow(cfg, args[1:])
		case "rename":
			if len(args) != 3 {
				fmt.Fprintln(os.Stderr, sessionsHelp)
				return 1
			}
			if err := setSessionTitle(cfg, args[1], args[2]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				return 1
			}
			return 0
		}
	}
	fs := flag.NewFlagSet("sessions", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "one JSON object per line")
	cwd := fs.String("cwd", "", "only sessions started in this folder")
	limit := fs.Int("limit", 0, "at most N sessions (0: all)")
	fs.Usage = func() { fmt.Fprintln(os.Stderr, sessionsHelp); fs.PrintDefaults() }
	if fs.Parse(args) != nil || fs.NArg() > 0 {
		return 1
	}
	out := bufio.NewWriterSize(os.Stdout, 16<<10)
	defer out.Flush()
	var tb tailBufs
	walkSessions(cfg, *cwd, *limit, func(m *SessionMeta, f *os.File, e sessionEntry) {
		t := readTail(f, e.size, &tb, m.Date != "")
		if t.updated == "" {
			t.updated = time.Unix(0, e.mod).UTC().Format(tsFormat)
		}
		inUse, pid := sessionInUse(cfg, m.ID)
		if !*asJSON {
			title := m.Title
			if inUse {
				title = "[in use] " + title
			}
			fmt.Fprintf(out, "%-24s %s  %s\n", m.ID, t.updated[:16], truncate(title, 70))
			return
		}
		ls := listedSession{ID: m.ID, Cwd: m.Cwd, Title: m.Title, Model: m.Model, Created: utcTS(m.Created),
			Updated: t.updated, Bytes: e.size, InUse: inUse, ForkedFrom: m.ForkedFrom, TitleSet: e.titleSet}
		if inUse {
			ls.PID = pid
		}
		if st := t.stat; st != nil {
			ls.Messages, ls.LastUser, ls.LastStatus, ls.ContextTokens = st.Messages+t.after, st.LastUser, st.Status, st.ContextTokens
			if st.Model != "" {
				ls.Model = st.Model
			}
			if t.lastUser != "" {
				ls.LastUser = t.lastUser
			}
			if t.after > 0 { // a turn after the last saved state: running now, or it never ended
				ls.LastStatus = "interrupted"
				if inUse {
					ls.LastStatus = "running"
				}
			}
		}
		b, _ := json.Marshal(&ls)
		out.Write(b)
		out.WriteByte('\n')
	})
	return 0
}

// listedSession is one line of sessions --json.
type listedSession struct {
	ID            string `json:"id"`
	Cwd           string `json:"cwd"`
	Title         string `json:"title"`
	Model         string `json:"model"`
	Created       string `json:"created"`
	Updated       string `json:"updated"`
	Bytes         int64  `json:"bytes"`
	InUse         bool   `json:"in_use"`
	PID           int    `json:"pid,omitempty"` // the holder, when in use
	ForkedFrom    string `json:"forked_from,omitempty"`
	TitleSet      bool   `json:"title_set"`
	Messages      int    `json:"messages,omitempty"` // these four are unknown for sessions from before 0.3
	LastUser      string `json:"last_user,omitempty"`
	LastStatus    string `json:"last_status,omitempty"`
	ContextTokens int    `json:"context_tokens,omitempty"`
}

// utcTS writes an RFC 3339 time as records' ts are (UTC, milliseconds); older sessions have local
// times without them.
func utcTS(s string) string {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t.UTC().Format(tsFormat)
	}
	return s
}

// tailBufs are readTail's buffers, reused across sessions.
type tailBufs struct{ small, big []byte }

// tailInfo is what the end of a session file says.
type tailInfo struct {
	updated  string       // ts of the last record ("" for files from before records had one)
	stat     *sessionStat // the last stat record, if it is in the tail
	after    int          // message records after it
	lastUser string       // the last user message after it
}

// readTail reads the last 4 KB of a session file: a finished turn ends with its stat record, so
// it is normally the last line. A session that has them (more: true) but not in those (a turn is
// running, or was killed) gets 64 KB.
func readTail(f *os.File, size int64, tb *tailBufs, more bool) tailInfo {
	if tb.small == nil {
		tb.small = make([]byte, 4<<10)
	}
	t := scanTail(f, size, tb.small)
	if t.stat == nil && more && size > int64(len(tb.small)) {
		if tb.big == nil {
			tb.big = make([]byte, 64<<10)
		}
		t = scanTail(f, size, tb.big)
	}
	return t
}

func scanTail(f *os.File, size int64, buf []byte) (t tailInfo) {
	off := max(0, size-int64(len(buf)))
	n, _ := f.ReadAt(buf[:size-off], off)
	b := buf[:n]
	end := bytes.LastIndexByte(b, '\n')
	if end < 0 {
		return t
	}
	b = b[:end]  // an unfinished last line is left out
	if off > 0 { // the first line may be cut
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		} else {
			b = nil
		}
	}
	last := true
	for len(b) > 0 {
		line := b
		if i := bytes.LastIndexByte(b, '\n'); i >= 0 {
			line, b = b[i+1:], b[:i]
		} else {
			b = nil
		}
		if last { // ts is each record's last field; a quote in a string is always escaped
			last = false
			if i := bytes.LastIndex(line, []byte(`"ts":"`)); i >= 0 && bytes.HasSuffix(line, []byte(`"}`)) {
				t.updated = string(line[i+6 : len(line)-2])
			}
		}
		switch {
		case bytes.HasPrefix(line, []byte(`{"stat":`)):
			var r sessionRecord
			if json.Unmarshal(line, &r) == nil && r.Stat != nil {
				t.stat = r.Stat
				return t
			}
		case isMsgLine(line):
			t.after++
			if t.lastUser == "" && bytes.HasPrefix(line, []byte(`{"msg":{"role":"user"`)) {
				var r sessionRecord
				if json.Unmarshal(line, &r) == nil && r.Msg != nil {
					t.lastUser = clipRunes(stripDateNote(r.Msg.Content), lastUserMax)
				}
			}
		}
	}
	return t
}

// isMsgLine reports whether a session file line holds a message (a compaction's summary too).
func isMsgLine(line []byte) bool {
	_, _, ok := msgKind(line[:min(len(line), 48)], line[max(0, len(line)-24):])
	return ok
}

// msgKind sorts a line by its first and last bytes: a message, or a compaction (with its kept
// count; older files end the line with "compact":true} and have none).
func msgKind(head, tail []byte) (compact bool, kept int, ok bool) {
	switch {
	case bytes.HasPrefix(head, []byte(`{"compact":true`)):
		if rest, found := bytes.CutPrefix(head[len(`{"compact":true`):], []byte(`,"kept":`)); found {
			for _, c := range rest {
				if c < '0' || c > '9' {
					break
				}
				kept = kept*10 + int(c-'0')
			}
		}
		return true, kept, true
	case bytes.HasPrefix(head, []byte(`{"msg":`)):
		return bytes.HasSuffix(bytes.TrimRight(tail, "\r\n"), []byte(`"compact":true}`)), 0, true
	}
	return false, 0, false
}

// scanSession reads a session file once in 64 KB pieces, never holding a whole line, and calls fn
// for each complete message record with its offset and index (message records counted from the
// file's start: the "index" of sessions show).
func scanSession(f *os.File, fn func(off int64, idx int, compact bool, kept int)) {
	rd := bufio.NewReaderSize(f, 64<<10)
	var off, lineStart int64
	idx, start := 0, true
	var head, tail []byte // a line's first bytes and its last bytes so far
	for {
		chunk, err := rd.ReadSlice('\n')
		if start {
			head = append(head[:0], chunk[:min(len(chunk), 48)]...)
			tail = tail[:0]
		}
		tail = append(tail, chunk[max(0, len(chunk)-24):]...)
		if len(tail) > 24 {
			tail = append(tail[:0], tail[len(tail)-24:]...)
		}
		off += int64(len(chunk))
		if err == bufio.ErrBufferFull {
			start = false
			continue
		}
		if err != nil {
			return // an unfinished last line doesn't count
		}
		if c, kept, ok := msgKind(head, tail); ok {
			fn(lineStart, idx, c, kept)
			idx++
		}
		lineStart, start = off, true
	}
}

// sessionMessage is one line of sessions show --json.
type sessionMessage struct {
	Index          int         `json:"index"` // stable: the message's place in the file
	Role           string      `json:"role"`
	Text           string      `json:"text"`
	ToolCalls      []shownCall `json:"tool_calls,omitempty"`
	ToolCallID     string      `json:"tool_call_id,omitempty"`
	TS             string      `json:"ts,omitempty"`
	CompactSummary bool        `json:"compact_summary,omitempty"`
	Truncated      bool        `json:"truncated,omitempty"`
}

type shownCall struct {
	ID    string          `json:"id"`
	Name  string          `json:"name"`
	Input json.RawMessage `json:"input"`
}

// runSessionsShow: by default what the model sees now (from the last compaction, the summary
// first); --all everything, without the kept messages a compaction writes again; --after K the
// messages after index K (as --all does); --tail N only the last N of those.
func runSessionsShow(cfg *Config, args []string) int {
	fs := flag.NewFlagSet("sessions show", flag.ContinueOnError)
	asJSON := fs.Bool("json", false, "one JSON object per message")
	all := fs.Bool("all", false, "everything, including what came before compactions")
	tail := fs.Int("tail", 0, "only the last `N` messages")
	after := fs.Int("after", -1, "only messages after index `K` (to follow a session)")
	fs.Usage = func() { fmt.Fprintln(os.Stderr, sessionsHelp); fs.PrintDefaults() }
	// The id may come before or after the flags.
	var id string
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		id, args = args[0], args[1:]
	}
	if fs.Parse(args) != nil {
		return 1
	}
	if id == "" && fs.NArg() == 1 {
		id = fs.Arg(0)
	} else if fs.NArg() > 0 || id == "" || *tail < 0 {
		fs.Usage()
		return 1
	}
	if !validSessionID(id) {
		fmt.Fprintf(os.Stderr, "invalid session id %q\n", id)
		return 1
	}
	f, err := os.Open(sessionPath(cfg, id))
	if err != nil {
		if os.IsNotExist(err) {
			err = fmt.Errorf("no session %s", id)
		}
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	defer f.Close()
	skipKept := *all || *after >= 0

	// Pass 1 (bytes only): where to start reading, and that message's index.
	type pos struct {
		off int64
		idx int
	}
	var comp pos   // the last compaction (the default view starts there)
	var first *pos // the first message shown, without --tail
	var ring []pos // the last N messages shown, with --tail
	var head int   // ring's oldest entry
	keptEnd := -1  // index of the last kept message the last compaction wrote again
	scanSession(f, func(off int64, idx int, compact bool, kept int) {
		if compact {
			comp, keptEnd = pos{off, idx}, idx+kept
		} else if skipKept && idx <= keptEnd {
			return
		}
		if idx <= *after {
			return
		}
		switch {
		case *tail > 0 && len(ring) < *tail:
			ring = append(ring, pos{off, idx})
		case *tail > 0:
			ring[head] = pos{off, idx}
			head = (head + 1) % len(ring)
		case first == nil:
			first = &pos{off, idx}
		}
	})
	start := pos{0, 0}
	switch {
	case *tail > 0 && len(ring) > 0:
		start = ring[head]
	case *tail > 0 || first == nil && skipKept:
		return 0 // nothing to show
	case skipKept:
		start = *first
	}
	if !skipKept && comp.off > start.off { // the default view: from the last compaction
		start = comp
	}
	ring = nil

	// Pass 2: decode and write from there.
	f.Seek(start.off, io.SeekStart)
	out := bufio.NewWriterSize(os.Stdout, 32<<10)
	defer out.Flush()
	rd := bufio.NewReaderSize(f, 64<<10)
	idx, skipTo := start.idx, -1
	for {
		line, err := rd.ReadBytes('\n')
		if err != nil {
			break // EOF; an unfinished last line is left out
		}
		compact, kept, ok := msgKind(line[:min(len(line), 48)], line[max(0, len(line)-24):])
		if !ok {
			continue
		}
		i := idx
		idx++
		var r sessionRecord
		if json.Unmarshal(line, &r) != nil || r.Msg == nil {
			continue
		}
		if compact {
			if skipKept {
				skipTo = i + kept
			}
		} else if i <= skipTo {
			continue
		}
		writeShown(out, &r, i, *asJSON)
	}
	return 0
}

func writeShown(out *bufio.Writer, r *sessionRecord, idx int, asJSON bool) {
	m := r.Msg
	sm := sessionMessage{Index: idx, Role: m.Role, Text: m.Content, ToolCallID: m.ToolCallID, TS: r.TS, CompactSummary: r.Compact}
	if r.Compact {
		sm.Text = strings.TrimSuffix(strings.TrimPrefix(sm.Text, compactHead), compactFoot)
	} else if m.Role == "user" {
		sm.Text = stripDateNote(sm.Text)
	}
	if m.Role == "tool" && len(sm.Text) > eventOutputMax {
		cut := eventOutputMax
		for cut > 0 && !utf8.RuneStart(sm.Text[cut]) {
			cut--
		}
		sm.Text, sm.Truncated = sm.Text[:cut], true
	}
	for _, tc := range m.ToolCalls {
		in := json.RawMessage(tc.Function.Arguments)
		if !json.Valid(in) {
			in, _ = json.Marshal(tc.Function.Arguments) // the raw string
		}
		sm.ToolCalls = append(sm.ToolCalls, shownCall{tc.ID, tc.Function.Name, in})
	}
	if asJSON {
		b, _ := json.Marshal(&sm)
		out.Write(b)
		out.WriteByte('\n')
		return
	}
	who := sm.Role
	if sm.CompactSummary {
		who = "summary"
	}
	if sm.Text != "" {
		fmt.Fprintf(out, "[%s] %s\n", who, sm.Text)
	}
	for _, c := range sm.ToolCalls {
		fmt.Fprintf(out, "[tool call] %s %s\n", c.Name, c.Input)
	}
	out.WriteByte('\n')
}
