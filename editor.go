package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
	"unsafe"
)

// Prompt line editor (raw mode): live slash-command search, history, cursor keys, bracketed paste.
// It also runs while a turn is working: the input block (queued messages, input rows, menu) is
// drawn below the output, and liveWrite (live.go) moves it out of the way for each output write.
// Keys are read without holding live.mu, then applied and drawn under it. Rendering reuses one
// byte buffer and redraws only the block, once per key. No timers or background redraws.

var errInterrupt = errors.New("interrupt")

const (
	menuRows    = 6
	histMax     = 100
	histEntryMx = 8 << 10
	pasteMax    = 1 << 20
	pendingRows = 3 // queued/steer messages shown above the input (one row each)

	// The input block's look (like opencode): a dark grey panel with light text and a blue bar
	// on the left edge in place of "> ". Sent prompts keep it, so they are easy to find when
	// scrolling back.
	inputBG   = "\x1b[0;48;5;236;38;5;252m"
	inputBar  = "\x1b[38;5;75m▌\x1b[38;5;252m " // same 2 columns as "> "
	inputHint = "\x1b[38;5;244m"
)

type editor struct {
	ui      *UI
	in      *bufio.Reader
	out     io.Writer
	isStdin bool // in reads the terminal: Esc disambiguation may wait on the fd
	tty     bool // stdin and stdout are terminals: the editor can run during turns

	buf    []rune
	pos    int
	width  int
	height int

	prompt string // "> " for the main prompt; readField uses its own label
	field  bool   // readField: no command menu, history or "\\" continuation
	secret bool   // show '*' instead of the text (API keys)

	hist  []string
	hpos  int
	draft string

	matches   []cmdMatch
	sel       int
	dismissed bool // Esc closed the menu until the input changes

	// Drawn block: queued messages, text rows (wrapped at the terminal width), menu, note.
	shown   bool // the block is on screen
	partial bool // the block starts one row below an unfinished output line
	drawn   int  // rows currently on screen
	crow    int  // row the cursor is on, relative to the block's first row
	vtop    int  // first text row shown when the input is taller than the terminal

	note         string // one-off hint under the input, cleared by the next key
	held         bool   // a command entered during a turn: it runs when the turn ends
	alt          bool   // the last line was sent with Alt+Enter
	steerDefault bool   // Enter during a turn steers (else queues); Alt+Enter does the other

	render  []byte
	qbuf    []byte
	pbuf    []rune // pasted text, read before taking the lock
	prefill string // initial text for the next readLine
}

func newEditor(ui *UI) *editor {
	return &editor{ui: ui, in: stdin, out: os.Stdout, isStdin: true, prompt: "> ",
		tty: isTerminal(os.Stdin) && isTerminal(os.Stdout), matches: make([]cmdMatch, 0, maxMatches)}
}

// key is one decoded keypress.
type key struct {
	r     rune // character or control code; 0 for an escape sequence
	csi   byte // final byte of an escape sequence ('A', '~', ...)
	num   int  // its numeric parameter
	alt   bool // Esc then Enter (Alt+Enter)
	esc   bool // a lone Esc
	paste bool // pasted text is in e.pbuf
	wake  bool // the turn ended (see wakeEditorLocked)
}

// readLine edits one input line. Returns errInterrupt on Ctrl-C with an empty line, io.EOF on Ctrl-D.
func (e *editor) readLine() (string, error) {
	if e.isStdin {
		if !e.tty {
			return readInput(stdin, e.ui)
		}
		restore, err := rawMode()
		if err != nil {
			return readInput(stdin, e.ui)
		}
		io.WriteString(e.out, "\x1b[?2004h") // bracketed paste: pasted newlines don't submit
		defer func() {
			io.WriteString(e.out, "\x1b[?2004l")
			restore()
		}()
	} else if e.width == 0 {
		e.width = 80
	}

	live.mu.Lock()
	if e.isStdin {
		e.width, e.height = termSize()
		winched.Store(false)
		live.width, live.height = e.width, e.height
		wakePipe()
		if !live.running {
			live.col = 0 // idle: the prompt starts on a fresh line
		}
		if live.leftover != "" { // messages that were waiting when a turn was cancelled
			if e.prefill != "" {
				live.leftover += "\n" + e.prefill
			}
			e.prefill, live.leftover = live.leftover, ""
		}
		live.ed = e
		defer func() {
			live.mu.Lock()
			live.ed = nil
			live.mu.Unlock()
		}()
	}
	e.buf, e.pos, e.sel, e.dismissed, e.note, e.alt, e.held = e.buf[:0], 0, 0, false, "", false, false
	e.shown, e.partial, e.drawn, e.crow, e.vtop = false, false, 0, 0, 0
	e.hpos, e.draft = len(e.hist), ""
	if e.prefill != "" {
		e.setText(e.prefill)
		e.prefill = ""
	}
	e.update()
	e.draw()
	live.mu.Unlock()
	for {
		k, err := e.readKey()
		live.mu.Lock()
		line, done, err := e.apply(k, err)
		if !done {
			e.draw()
		}
		live.mu.Unlock()
		if done {
			return line, err
		}
	}
}

// readKey reads one key, an escape sequence or a whole bracketed paste. It doesn't hold the lock,
// so output keeps flowing while it waits.
func (e *editor) readKey() (key, error) {
	if e.isStdin && e.in.Buffered() == 0 && live.wakeR >= 0 && waitKeyOrWake(live.wakeR) {
		return key{wake: true}, nil
	}
	r, _, err := e.in.ReadRune()
	if err != nil || r != 27 {
		return key{r: r}, err
	}
	if !e.waitInput() {
		return key{esc: true}, nil
	}
	b, _ := e.in.ReadByte()
	switch b {
	case '\r', '\n':
		return key{r: '\r', alt: true}, nil
	case '[', 'O':
	default:
		return key{}, nil // Alt+other key: ignored
	}
	k := key{}
	for {
		c, err := e.in.ReadByte()
		if err != nil {
			return key{}, err
		}
		switch {
		case c >= '0' && c <= '9':
			k.num = k.num*10 + int(c-'0')
			continue
		case c == ';':
			continue
		}
		k.csi = c
		break
	}
	if k.csi == '~' && k.num == 200 {
		e.readPaste()
		k.paste = true
	}
	return k, nil
}

// readPaste reads bracketed-paste text literally (newlines included) up to "\x1b[201~".
func (e *editor) readPaste() {
	const end = "\x1b[201~"
	e.pbuf = e.pbuf[:0]
	matched, lastCR := 0, false
	// Text copied off the screen from an earlier prompt has the input bar ("▌ ") at the start of
	// every row: dropped, so it doesn't end up in the prompt.
	lineStart, afterBar := true, false
	for len(e.pbuf) < pasteMax {
		r, _, err := e.in.ReadRune()
		if err != nil {
			return
		}
		if r == rune(end[matched]) {
			if matched++; matched == len(end) {
				return
			}
			continue
		}
		for i := 0; i < matched; i++ { // a partial terminator was ordinary text
			e.pbuf = append(e.pbuf, rune(end[i]))
		}
		matched = 0
		if r == '\n' && lastCR { // CRLF counts as one newline
			lastCR = false
			continue
		}
		lastCR = r == '\r'
		if r == '\r' {
			r = '\n'
		}
		if lineStart && r == '▌' {
			lineStart, afterBar = false, true
			continue
		}
		if afterBar && r == ' ' {
			afterBar = false
			continue
		}
		lineStart, afterBar = r == '\n', false
		if r == '\n' || r == '\t' || r >= 32 {
			e.pbuf = append(e.pbuf, r)
		}
	}
}

// busy reports whether a turn is running while this editor reads input (live.mu held).
func (e *editor) busy() bool { return live.ed == e && live.running }

// apply handles one key (live.mu held). done means readLine returns line and err.
func (e *editor) apply(k key, err error) (string, bool, error) {
	if k.wake {
		if e.held && !e.busy() {
			line, done := e.enter()
			return line, done, nil
		}
		return "", false, nil
	}
	e.note = ""
	if err != nil {
		e.finish()
		return "", true, err
	}
	switch {
	case k.paste:
		if cap(e.pbuf) > 64<<10 { // don't keep a big paste's buffer around
			defer func() { e.pbuf = nil }()
		}
		e.buf = append(e.buf[:e.pos], append(e.pbuf, e.buf[e.pos:]...)...)
		e.pos += len(e.pbuf)
		e.changed()
		return "", false, nil
	case k.esc:
		e.dismissed = true // lone Esc closes the menu
		return "", false, nil
	case k.csi != 0:
		e.applyCSI(k)
		return "", false, nil
	}
	switch r := k.r; r {
	case '\r', '\n':
		if line, done := e.enter(); done {
			e.alt = k.alt
			return line, true, nil
		}
	case '\t':
		if e.menuOpen() {
			e.setText("/" + commandSpecs[e.matches[e.sel].cmd].name + " ")
		}
	case 127, 8:
		if e.pos > 0 {
			e.buf = append(e.buf[:e.pos-1], e.buf[e.pos:]...)
			e.pos--
			e.changed()
		}
	case 1: // Ctrl-A
		e.pos = 0
	case 5: // Ctrl-E
		e.pos = len(e.buf)
	case 21: // Ctrl-U
		e.buf = append(e.buf[:0], e.buf[e.pos:]...)
		e.pos = 0
		e.changed()
	case 11: // Ctrl-K
		e.buf = e.buf[:e.pos]
		e.changed()
	case 23: // Ctrl-W
		start := e.pos
		for start > 0 && e.buf[start-1] == ' ' {
			start--
		}
		for start > 0 && e.buf[start-1] != ' ' {
			start--
		}
		e.buf = append(e.buf[:start], e.buf[e.pos:]...)
		e.pos = start
		e.changed()
	case 3: // Ctrl-C: clear the line, else cancel the turn, else exit
		switch {
		case len(e.buf) > 0:
			e.setText("")
		case e.busy():
			if live.cancel != nil {
				live.cancel()
			}
			e.note = "cancelling..."
		case live.ed == e && time.Since(live.ended) < time.Second:
			e.note = "the turn just ended; Ctrl-C again to exit" // don't exit on a late cancel
			live.ended = time.Time{}
		default:
			e.finish()
			return "", true, errInterrupt
		}
	case 4: // Ctrl-D
		if len(e.buf) == 0 {
			if e.busy() {
				break
			}
			e.finish()
			return "", true, io.EOF
		}
		if e.pos < len(e.buf) {
			e.buf = append(e.buf[:e.pos], e.buf[e.pos+1:]...)
			e.changed()
		}
	default:
		if r >= 32 && r != utf8.RuneError {
			e.insert(r)
		}
	}
	return "", false, nil
}

func (e *editor) applyCSI(k key) {
	switch k.csi {
	case 'A':
		e.up()
	case 'B':
		e.down()
	case 'C':
		e.pos = min(len(e.buf), e.pos+1)
	case 'D':
		e.pos = max(0, e.pos-1)
	case 'H':
		e.pos = 0
	case 'F':
		e.pos = len(e.buf)
	case '~':
		switch k.num {
		case 1, 7:
			e.pos = 0
		case 4, 8:
			e.pos = len(e.buf)
		case 3:
			if e.pos < len(e.buf) {
				e.buf = append(e.buf[:e.pos], e.buf[e.pos+1:]...)
				e.changed()
			}
		}
	}
}

// readField asks for one value under label (e.g. "base URL: "), with the same editing keys and
// paste handling as the prompt. secret shows '*' per character. Returns errInterrupt on Ctrl-C
// and io.EOF on Ctrl-D with an empty field.
func (e *editor) readField(label, initial string, secret bool) (string, error) {
	if e.isStdin && !e.tty {
		os.Stdout.WriteString(label)
		line, err := stdin.ReadString('\n')
		if err != nil && line == "" {
			return "", err
		}
		if line = strings.TrimSpace(line); line == "" {
			line = initial
		}
		return line, nil
	}
	prompt := e.prompt
	e.prompt, e.field, e.secret, e.prefill = label, true, secret, initial
	defer func() { e.prompt, e.field, e.secret = prompt, false, false }()
	line, err := e.readLine()
	return strings.TrimSpace(line), err
}

func (e *editor) insert(r rune) {
	e.buf = append(e.buf, 0)
	copy(e.buf[e.pos+1:], e.buf[e.pos:])
	e.buf[e.pos] = r
	e.pos++
	e.changed()
}

func (e *editor) setText(s string) {
	e.buf = append(e.buf[:0], []rune(s)...)
	e.pos = len(e.buf)
	e.changed()
}

func (e *editor) changed() {
	e.held = false // editing a held command cancels it
	e.dismissed = false
	e.sel = 0
	e.update()
}

// update recomputes the menu: open only while the input is "/word" (no space yet).
func (e *editor) update() {
	e.matches = e.matches[:0]
	if e.field || len(e.buf) == 0 || e.buf[0] != '/' {
		return
	}
	e.qbuf = e.qbuf[:0]
	for _, r := range e.buf[1:] {
		if r == ' ' || r == '\n' {
			return
		}
		if r >= 'A' && r <= 'Z' {
			r += 'a' - 'A'
		}
		e.qbuf = utf8.AppendRune(e.qbuf, r)
	}
	// Zero-copy view of qbuf; it is not modified while searchCommands runs.
	e.matches = searchCommands(unsafe.String(unsafe.SliceData(e.qbuf), len(e.qbuf)), e.matches)
}

func (e *editor) menuOpen() bool { return len(e.matches) > 0 && !e.dismissed }

// isCommand: lines starting with / or ! run here, not as a message to the model.
func isCommand(line string) bool {
	t := strings.TrimSpace(line)
	return strings.HasPrefix(t, "/") || strings.HasPrefix(t, "!")
}

// enter submits, or accepts the highlighted command, or continues a line ending in "\".
// Commands and fields stay on screen; a message is erased, because the turn prints it (with
// the input background) when it is sent, which during a turn may be later.
func (e *editor) enter() (string, bool) {
	if e.menuOpen() {
		word := strings.TrimPrefix(string(e.buf), "/")
		if resolveCommand(word) == "" { // partial: run the highlighted command
			e.setText("/" + commandSpecs[e.matches[e.sel].cmd].name)
		}
	}
	if !e.field && e.pos == len(e.buf) && e.pos > 0 && e.buf[e.pos-1] == '\\' {
		e.buf[e.pos-1] = '\n'
		e.changed()
		e.draw()
		return "", false
	}
	line := string(e.buf)
	if !e.field && e.busy() && isCommand(line) {
		e.held, e.dismissed = true, true // runs by itself when the turn ends
		return "", false
	}
	e.held = false
	if e.field || isCommand(line) || !e.tty {
		e.finish()
	} else {
		w := e.appendErase(e.render[:0])
		e.out.Write(w)
		e.render = w
	}
	if t := strings.TrimSpace(line); !e.field && t != "" && len(line) <= histEntryMx &&
		(len(e.hist) == 0 || e.hist[len(e.hist)-1] != line) {
		if len(e.hist) == histMax {
			e.hist = append(e.hist[:0], e.hist[1:]...)
		}
		e.hist = append(e.hist, line)
	}
	return line, true
}

// finish clears the menu, leaves the whole input on screen and moves to a fresh line.
func (e *editor) finish() {
	e.matches = e.matches[:0]
	e.pos = len(e.buf)
	e.note = ""
	e.draw()
	io.WriteString(e.out, "\r\n")
	e.shown, e.drawn, e.crow, e.partial = false, 0, 0, false
	if live.ed == e {
		live.col = 0
	}
}

func (e *editor) up() {
	if e.field {
		return
	}
	if e.menuOpen() {
		e.sel = max(0, e.sel-1)
		return
	}
	if e.hpos > 0 {
		if e.hpos == len(e.hist) {
			e.draft = string(e.buf)
		}
		e.hpos--
		e.setText(e.hist[e.hpos])
	}
}

func (e *editor) down() {
	if e.field {
		return
	}
	if e.menuOpen() {
		e.sel = min(len(e.matches)-1, e.sel+1)
		return
	}
	if e.hpos < len(e.hist) {
		e.hpos++
		if e.hpos == len(e.hist) {
			e.setText(e.draft)
		} else {
			e.setText(e.hist[e.hpos])
		}
	}
}

func (e *editor) waitInput() bool {
	if e.in.Buffered() > 0 {
		return true
	}
	if !e.isStdin {
		return false
	}
	return waitInput(50 * time.Millisecond)
}

// runeWidth is the terminal columns a rune takes: 0 for combining marks and format characters,
// 2 for CJK, fullwidth forms and emoji, else 1 (tables in width.go, generated from Unicode data).
func runeWidth(r rune) int {
	switch {
	case r < 0x300:
		return 1
	case inRanges(zeroWidthRanges[:], r):
		return 0
	case r >= 0x1100 && inRanges(wideRanges[:], r):
		return 2
	}
	return 1
}

func inRanges(t [][2]rune, r rune) bool {
	lo, hi := 0, len(t)
	for lo < hi {
		mid := (lo + hi) / 2
		switch {
		case r < t[mid][0]:
			hi = mid
		case r > t[mid][1]:
			lo = mid + 1
		default:
			return true
		}
	}
	return false
}

// wrapsBefore reports whether the rune at i (or the cursor at pos, at the end) starts a new row.
// Layout and cursor placement both use it, so they always agree.
func wrapsBefore(buf []rune, pos, i, col, avail int) bool {
	if i < len(buf) {
		return buf[i] != '\n' && col+runeWidth(buf[i]) > avail
	}
	return i == pos && col >= avail
}

func (e *editor) bg() bool { return e.ui.color && !e.field }

// appendPrefix writes the start of a text row: the prompt on the first row, ". " after a
// newline, blanks on a wrapped row.
func (e *editor) appendPrefix(w []byte, first, wrapped bool) []byte {
	if e.bg() {
		w = append(w, inputBG...)
		return append(w, inputBar...)
	}
	switch {
	case first && e.ui.color:
		w = append(w, "\x1b[1;32m"...)
		w = append(w, e.prompt...)
		return append(w, "\x1b[0m"...)
	case first:
		return append(w, e.prompt...)
	case !wrapped && e.prompt == "> ":
		return append(w, ". "...)
	}
	for i := 0; i < len(e.prompt); i++ {
		w = append(w, ' ')
	}
	return w
}

// endRow fills the rest of the row (with the input background, if any) and resets attributes.
func (e *editor) endRow(w []byte) []byte {
	w = append(w, "\x1b[K"...)
	if e.bg() {
		w = append(w, "\x1b[0m"...)
	}
	return w
}

func appendMove(w []byte, n int, dir byte) []byte {
	if n <= 0 {
		return w
	}
	w = append(w, "\x1b["...)
	w = strconv.AppendInt(w, int64(n), 10)
	return append(w, dir)
}

// layout returns the number of text rows for buf and the row/column of pos.
func (e *editor) layout(buf []rune, pos, avail int) (total, crow, ccol int) {
	row, col := 0, 0
	for i := 0; i <= len(buf); i++ {
		if wrapsBefore(buf, pos, i, col, avail) {
			row, col = row+1, 0
		}
		if i == pos {
			crow, ccol = row, col
		}
		if i == len(buf) {
			break
		}
		if buf[i] == '\n' {
			row, col = row+1, 0
		} else {
			col += runeWidth(buf[i])
		}
	}
	return row + 1, crow, ccol
}

// appendRows writes text rows [vtop, vtop+shown) of buf, the first starting at the cursor, the
// others after "\r\n". The last row is left open (no endRow).
func (e *editor) appendRows(w []byte, buf []rune, pos, vtop, shown, avail int) []byte {
	vis := func(r int) bool { return r >= vtop && r < vtop+shown }
	if vis(0) {
		w = e.appendPrefix(w, true, false)
	}
	row, col := 0, 0
	for i := 0; i <= len(buf); i++ {
		if wrapsBefore(buf, pos, i, col, avail) {
			row, col = row+1, 0
			if vis(row) {
				if row > vtop {
					w = append(e.endRow(w), "\r\n"...)
				}
				w = e.appendPrefix(w, false, true)
			}
		}
		if i == len(buf) {
			break
		}
		r := buf[i]
		if r == '\n' {
			row, col = row+1, 0
			if vis(row) {
				if row > vtop {
					w = append(e.endRow(w), "\r\n"...)
				}
				w = e.appendPrefix(w, false, false)
			}
			continue
		}
		if vis(row) {
			switch {
			case e.secret:
				w = append(w, '*')
			case r == '\t':
				w = append(w, ' ')
			default:
				w = utf8.AppendRune(w, r)
			}
		}
		if e.secret {
			col++
		} else {
			col += runeWidth(r)
		}
	}
	return w
}

// appendStatic renders a sent prompt the way the input box showed it (same wrapping and
// background), ending on a fresh line. Very tall prompts show their first rows.
func (e *editor) appendStatic(w []byte, text string) []byte {
	buf := []rune(text)
	avail := max(8, e.width-len(e.prompt)-1)
	total, _, _ := e.layout(buf, -1, avail)
	shown := min(total, max(3, e.height-4))
	if e.height <= 0 {
		shown = min(total, 20)
	}
	w = append(e.endRow(e.appendRows(w, buf, -1, 0, shown, avail)), "\r\n"...)
	if shown < total {
		w = append(w, e.ui.dim(fmt.Sprintf("  ... %d more rows", total-shown))...)
		w = append(w, "\r\n"...)
	}
	return w
}

// appendPending writes one dim row per message waiting to be sent (steer first), each followed
// by "\r\n", and returns the row count.
func (e *editor) appendPending(w []byte) ([]byte, int) {
	if live.ed != e || len(live.steer)+len(live.queue) == 0 {
		return w, 0
	}
	rows, n := 0, len(live.steer)+len(live.queue)
	for i := 0; i < n && rows < pendingRows; i++ {
		label, msg := "  queued: ", ""
		if i < len(live.steer) {
			label, msg = "  steer: ", live.steer[i]
		} else {
			msg = live.queue[i-len(live.steer)]
		}
		if rows == pendingRows-1 && n > pendingRows {
			label, msg = "  ", strconv.Itoa(n-rows)+" more waiting"
		}
		if e.ui.color {
			w = append(w, "\x1b[2m"...)
		}
		w = append(w, label...)
		w = appendClipped(w, msg, e.width-1-len(label))
		w = append(w, "\x1b[0m\x1b[K\r\n"...)
		rows++
	}
	return w, rows
}

// appendClipped writes the first line of s, cut to cols columns with "…" if anything is left out.
func appendClipped(w []byte, s string, cols int) []byte {
	used := 0
	for i, r := range s {
		if r == '\n' || used+runeWidth(r) > cols-1 {
			if r != '\n' || i < len(s)-1 {
				w = append(w, "…"...)
			}
			return w
		}
		if r == '\t' || r < 32 {
			r = ' '
		}
		w = utf8.AppendRune(w, r)
		used += runeWidth(r)
	}
	return w
}

// draw repaints the input block. It moves only relative to the cursor, so it works wherever the
// prompt is on screen.
func (e *editor) draw() {
	e.render = e.appendDraw(e.render[:0])
	e.out.Write(e.render)
}

// appendDraw renders the block into w: queued messages, the input (wrapped to the terminal
// width), then the command menu or a note. If the block isn't on screen yet it starts on the
// row below the output (or on the cursor's row when the output ended a line).
func (e *editor) appendDraw(w []byte) []byte {
	if e.isStdin {
		refreshSizeLocked()
	}
	pw := len(e.prompt)
	avail := max(8, e.width-pw-1) // never write the last column: no terminal auto-wrap quirks

	if e.shown {
		w = appendMove(w, e.crow, 'A')
		w = append(w, '\r')
	} else {
		e.drawn, e.partial = 0, false
		if live.ed == e && live.col > 0 {
			e.partial = live.col < max(1, live.width)
			if !e.partial { // the output filled its row exactly: continue on the next one
				live.col = 0
			}
			w = append(w, "\r\n"...)
		} else {
			w = append(w, '\r')
		}
	}
	w, pend := e.appendPending(w)

	total, crow, ccol := e.layout(e.buf, e.pos, avail)
	maxVis := total
	if e.height > 0 {
		maxVis = max(3, e.height-2-pend)
	}
	if crow < e.vtop {
		e.vtop = crow
	} else if crow >= e.vtop+maxVis {
		e.vtop = crow - maxVis + 1
	}
	e.vtop = max(0, min(e.vtop, total-maxVis))
	shown := min(total-e.vtop, maxVis)
	w = e.appendRows(w, e.buf, e.pos, e.vtop, shown, avail)
	if len(e.buf) == 0 && e.busy() && e.ui.color { // placeholder while the model works
		hint := "type to queue a message (Alt+Enter steers)"
		if e.steerDefault {
			hint = "type to steer the model (Alt+Enter queues)"
		}
		w = append(w, inputHint...)
		w = appendClipped(w, hint, avail)
	}
	w = e.endRow(w)

	rows := pend + shown
	if e.menuOpen() {
		top := max(0, e.sel-menuRows+1)
		for i := top; i < len(e.matches) && rows < pend+shown+menuRows; i++ {
			w = append(w, "\r\n"...)
			w = e.appendRow(w, e.matches[i], i == e.sel)
			w = append(w, "\x1b[K"...)
			rows++
		}
	} else if note := e.note; note != "" || e.held {
		if e.held {
			note = "runs when the turn ends (edit it to cancel; Ctrl-C cancels the turn)"
		}
		w = append(w, "\r\n"...)
		if e.ui.color {
			w = append(w, "\x1b[33m"...)
		}
		w = appendClipped(append(w, "  "...), note, e.width-3)
		w = append(w, "\x1b[0m\x1b[K"...)
		rows++
	}
	at := rows - 1
	for ; at < e.drawn-1; at++ { // clear rows left over from a taller block
		w = append(w, "\r\n\x1b[K"...)
	}
	e.crow = pend + crow - e.vtop
	w = appendMove(w, at-e.crow, 'A')
	w = append(w, '\r')
	w = appendMove(w, pw+ccol, 'C')
	e.drawn = rows
	e.shown = true
	return w
}

// appendErase removes the block and puts the cursor where the output left off.
func (e *editor) appendErase(w []byte) []byte {
	if !e.shown {
		return w
	}
	w = append(w, "\x1b[0m"...)
	w = appendMove(w, e.crow, 'A')
	w = append(w, "\r\x1b[J"...)
	if e.partial {
		w = append(w, "\x1b[A"...)
		w = appendMove(w, live.col, 'C')
	}
	e.shown, e.partial, e.drawn, e.crow = false, false, 0, 0
	return w
}

// appendRow writes one menu row ("  /name args   description  (/alias)") into w without
// allocating, truncated to the terminal width.
func (e *editor) appendRow(w []byte, m cmdMatch, selected bool) []byte {
	if e.ui.color {
		if selected {
			w = append(w, "\x1b[7m"...)
		} else {
			w = append(w, "\x1b[2m"...)
		}
	}
	start := len(w)
	c := &commandSpecs[m.cmd]
	w = append(w, "  /"...)
	w = append(w, c.name...)
	if c.args != "" {
		w = append(w, ' ')
		w = append(w, c.args...)
	}
	for len(w)-start < 20 {
		w = append(w, ' ')
	}
	w = append(w, c.desc...)
	if m.alias >= 0 {
		w = append(w, "  (/"...)
		w = append(w, c.aliases[m.alias]...)
		w = append(w, ')')
	}
	if limit := e.width - 1; utf8.RuneCount(w[start:]) > limit && limit > 1 {
		cut, n := start, 0
		for n < limit-1 {
			_, size := utf8.DecodeRune(w[cut:])
			cut += size
			n++
		}
		w = append(w[:cut], "…"...)
	}
	if e.ui.color {
		w = append(w, "\x1b[0m"...)
	}
	return w
}
