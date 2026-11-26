package markdown

import (
	"bytes"
	"strings"
	"unicode/utf8"
	"unsafe"

	"harness/internal/termwidth"
)

// Markdown rendering for the model's replies (only with colour on). Text streams to the terminal
// as it arrives, but only up to the end of the first row, measured so it can never wrap (unknown
// wide characters count double); when the line is complete, liveReplaceLine swaps that one row
// for the rendered line:
// headings, bold/italic/strike, inline code, links, lists, quotes, rules and fenced code, wrapped
// at word boundaries with hanging indents. Table rows are held back until the table ends, then
// drawn with box characters, columns fitted to the terminal and cells wrapped (or as records, if
// the terminal is too narrow for that). The state is one
// line and one pending table, both capped; anything over a cap is shown as plain text.

const (
	LineLimit  = 16 << 10
	mdTableMax = 32 << 10
)

// Inline styles (bit set).
const (
	stBold uint8 = 1 << iota
	stItalic
	stCode
	stStrike
	stLink
	stHead
	stDim
	stMark // list markers
)

type run struct {
	s   string
	st  uint8
	url string
}

func appendSGR(w []byte, st uint8) []byte {
	w = append(w, "\x1b[0"...)
	if st&(stBold|stHead) != 0 {
		w = append(w, ";1"...)
	}
	if st&stDim != 0 {
		w = append(w, ";2"...)
	}
	if st&stItalic != 0 {
		w = append(w, ";3"...)
	}
	if st&stLink != 0 {
		w = append(w, ";4"...)
	}
	if st&stStrike != 0 {
		w = append(w, ";9"...)
	}
	switch {
	case st&stCode != 0:
		w = append(w, ";38;5;114"...) // green
	case st&stLink != 0:
		w = append(w, ";38;5;75"...) // blue
	case st&stHead != 0:
		w = append(w, ";38;5;141"...) // purple
	case st&(stBold|stMark) != 0:
		w = append(w, ";38;5;215"...) // orange
	}
	return append(w, 'm')
}

var noHyperlinks bool

// DisableHyperlinks turns off OSC 8 links for terminals that may print the escape codes.
func DisableHyperlinks() { noHyperlinks = true }

// appendRuns writes styled runs; links are also OSC 8 hyperlinks (clickable where supported).
func appendRuns(w []byte, runs []run) []byte {
	cur := uint8(0)
	for _, r := range runs {
		if r.st != cur {
			if r.st == 0 {
				w = append(w, "\x1b[0m"...)
			} else {
				w = appendSGR(w, r.st)
			}
			cur = r.st
		}
		link := r.url != "" && !noHyperlinks
		if link {
			w = append(append(append(w, "\x1b]8;;"...), r.url...), 7)
		}
		w = append(w, r.s...)
		if link {
			w = append(w, "\x1b]8;;\x07"...)
		}
	}
	if cur != 0 {
		w = append(w, "\x1b[0m"...)
	}
	return w
}

func strWidth(s string) int {
	n := 0
	for _, r := range s {
		n += termwidth.Rune(r)
	}
	return n
}

func runsWidth(runs []run) int {
	n := 0
	for _, r := range runs {
		n += strWidth(r.s)
	}
	return n
}

func isAlnum(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c >= 0x80
}

func isPunct(c byte) bool { return c > ' ' && c < 0x7f && !isAlnum(c) }

// backtickRun returns the length of the run of c starting at i.
func runLen(s string, i int, c byte) int {
	n := 0
	for i+n < len(s) && s[i+n] == c {
		n++
	}
	return n
}

// codeSpanEnd returns where the code span opened by n backticks at i ends (index of its closing
// run), or -1.
func codeSpanEnd(s string, i, n int) int {
	for j := i + n; j < len(s); {
		if s[j] != '`' {
			j++
			continue
		}
		m := runLen(s, j, '`')
		if m == n {
			return j
		}
		j += m
	}
	return -1
}

// findClose finds the closing delimiter (d copies of c) for emphasis opened before from.
func findClose(s string, from int, c byte, d int) int {
	for j := from; j < len(s); {
		switch s[j] {
		case '\\':
			j += 2
			continue
		case '`':
			n := runLen(s, j, '`')
			if e := codeSpanEnd(s, j, n); e >= 0 {
				j = e + n
			} else {
				j += n
			}
			continue
		case c:
			n := runLen(s, j, c)
			if n == d && s[j-1] != ' ' && (c != '_' || j+n >= len(s) || !isAlnum(s[j+n])) {
				return j
			}
			if n >= d && d == 2 && s[j-1] != ' ' { // "***" closing a bold that holds an italic end
				return j + n - 2
			}
			j += n
			continue
		}
		j++
	}
	return -1
}

func safeURL(u string) string {
	for i := 0; i < len(u); i++ {
		if u[i] < 0x21 || u[i] == 0x7f {
			return ""
		}
	}
	return u
}

// parseInline splits one line of markdown into styled runs.
func parseInline(dst []run, s string, st uint8, url string) []run {
	start := 0
	text := func(end int) {
		if end > start {
			dst = append(dst, run{s[start:end], st, url})
		}
	}
	for i := 0; i < len(s); {
		c := s[i]
		switch {
		case c == '\\' && i+1 < len(s) && isPunct(s[i+1]):
			text(i)
			start = i + 1
			i += 2
			continue
		case c == '`':
			n := runLen(s, i, '`')
			e := codeSpanEnd(s, i, n)
			if e < 0 {
				i += n
				continue
			}
			text(i)
			code := s[i+n : e]
			if len(code) >= 2 && code[0] == ' ' && code[len(code)-1] == ' ' && strings.TrimSpace(code) != "" {
				code = code[1 : len(code)-1]
			}
			if code != "" {
				dst = append(dst, run{code, st | stCode, url})
			}
			i = e + n
			start = i
			continue
		case c == '*' || c == '_' || c == '~':
			n := runLen(s, i, c)
			d := min(n, 2)
			if c == '~' && n != 2 {
				i += n
				continue
			}
			// An opener is followed by text. A run stuck to the end of a word and followed by
			// punctuation ("word**,") can only close, so it is left as text.
			opens := n <= 3 && i+n < len(s) && s[i+n] != ' ' && (c != '_' || i == 0 || !isAlnum(s[i-1])) &&
				(!isPunct(s[i+n]) || i == 0 || s[i-1] == ' ' || isPunct(s[i-1]))
			if opens {
				if n == 3 {
					d = 2 // "***x***": bold here, the third star opens an italic inside
				}
				if j := findClose(s, i+d, c, d); j > i+d {
					text(i)
					add := stItalic
					switch {
					case c == '~':
						add = stStrike
					case d == 2:
						add = stBold
					}
					dst = parseInline(dst, s[i+d:j], st|add, url)
					i = j + d
					start = i
					continue
				}
			}
			i += n
			continue
		case c == '[' || c == '!' && i+1 < len(s) && s[i+1] == '[':
			k := i
			if c == '!' {
				k++
			}
			e := k + 1
			for e < len(s) && s[e] != ']' {
				if s[e] == '\\' {
					e++
				}
				e++
			}
			if e+1 < len(s) && s[e+1] == '(' {
				p, depth := e+2, 0
				for ; p < len(s); p++ {
					if s[p] == '(' {
						depth++
					} else if s[p] == ')' {
						if depth == 0 {
							break
						}
						depth--
					}
				}
				if p < len(s) {
					u, _, _ := strings.Cut(strings.TrimSpace(s[e+2:p]), " ") // drop a "title"
					u = safeURL(strings.Trim(u, "<>"))
					label := s[k+1 : e]
					if u != "" {
						text(i)
						if label == "" {
							label = u
						}
						dst = parseInline(dst, label, st|stLink, u)
						if l := strings.TrimSpace(label); l != u && "https://"+l != u && "http://"+l != u &&
							"https://"+l+"/" != u && "mailto:"+l != u {
							dst = append(dst, run{" (" + u + ")", st | stDim, u})
						}
						i = p + 1
						start = i
						continue
					}
				}
			}
			i++
			continue
		case c == '<' && (strings.HasPrefix(s[i+1:], "http://") || strings.HasPrefix(s[i+1:], "https://")):
			if e := strings.IndexByte(s[i:], '>'); e > 0 {
				if u := safeURL(s[i+1 : i+e]); u != "" {
					text(i)
					dst = append(dst, run{u, st | stLink, u})
					i += e + 1
					start = i
					continue
				}
			}
		}
		i++
	}
	text(len(s))
	return dst
}

// wrapper breaks runs into lines of at most width columns, at spaces; a word longer than a line
// is split. Spaces at a break are dropped. Lines are stored back to back in out (reused).
type wrapper struct {
	out  []run
	ends []int // end of each line in out
	word []run

	width, curW, wordW, spW int
	sp                      run
}

func (z *wrapper) lines() int { return len(z.ends) }

func (z *wrapper) line(i int) []run {
	start := 0
	if i > 0 {
		start = z.ends[i-1]
	}
	return z.out[start:z.ends[i]]
}

func (z *wrapper) breakLine() { z.ends, z.curW = append(z.ends, len(z.out)), 0 }

func (z *wrapper) wrap(runs []run, width int) {
	if cap(z.out) > 4096 { // a huge earlier line: don't keep its buffer
		z.out, z.word = nil, nil
	}
	z.out, z.ends, z.word = z.out[:0], z.ends[:0], z.word[:0]
	z.width, z.curW, z.wordW, z.spW = max(width, 1), 0, 0, 0
	for _, r := range runs {
		s := r.s
		for len(s) > 0 {
			i := strings.IndexByte(s, ' ')
			if i < 0 {
				z.word, z.wordW = append(z.word, run{s, r.st, r.url}), z.wordW+strWidth(s)
				break
			}
			if i > 0 {
				z.word, z.wordW = append(z.word, run{s[:i], r.st, r.url}), z.wordW+strWidth(s[:i])
			}
			j := i
			for j < len(s) && s[j] == ' ' {
				j++
			}
			z.emit()
			if z.curW > 0 {
				z.sp, z.spW = run{s[i:j], r.st, r.url}, j-i
			}
			s = s[j:]
		}
	}
	z.emit()
	if z.curW > 0 || len(z.ends) == 0 || len(z.out) > z.ends[len(z.ends)-1] {
		z.breakLine()
	}
}

// emit places the pending word (and the space before it) on the current line.
func (z *wrapper) emit() {
	if len(z.word) == 0 {
		return
	}
	if z.curW > 0 && z.curW+z.spW+z.wordW > z.width {
		z.breakLine()
	}
	if z.curW > 0 && z.spW > 0 {
		z.out, z.curW = append(z.out, z.sp), z.curW+z.spW
	}
	for _, p := range z.word {
		for {
			pw := strWidth(p.s)
			if z.curW+pw <= z.width {
				z.out, z.curW = append(z.out, p), z.curW+pw
				break
			}
			cut, used := 0, 0
			for cut < len(p.s) {
				r, size := utf8.DecodeRuneInString(p.s[cut:])
				if rw := termwidth.Rune(r); z.curW+used+rw <= z.width {
					used += rw
					cut += size
				} else {
					break
				}
			}
			if cut == 0 && z.curW == 0 { // one rune wider than the line
				_, cut = utf8.DecodeRuneInString(p.s)
			}
			if cut > 0 {
				z.out = append(z.out, run{p.s[:cut], p.st, p.url})
			}
			z.breakLine()
			if p.s = p.s[cut:]; p.s == "" {
				break
			}
		}
	}
	z.word, z.wordW, z.spW = z.word[:0], 0, 0
}

// longestWord is the width of the widest run of non-space text (it may span styles).
func longestWord(runs []run) int {
	best, cur := 0, 0
	for _, r := range runs {
		for _, c := range r.s {
			if c == ' ' {
				cur = 0
				continue
			}
			cur += termwidth.Rune(c)
			best = max(best, cur)
		}
	}
	return best
}

// Record rows start with a dim bar, so each record reads as one block.
var recIndent = []run{{s: "│ ", st: stDim}}

const blanks = "                                                                                "

func spaces(n int) run { return run{s: blanks[:min(max(n, 0), len(blanks))]} }

// appendWrapped writes body wrapped to width, the first row after first and the others after cont.
func (m *Stream) appendWrapped(w []byte, first, cont []run, body []run, width int) []byte {
	z := &m.wr
	z.wrap(body, width-runsWidth(first))
	for i := 0; i < z.lines(); i++ {
		if i == 0 {
			w = appendRuns(w, first)
		} else {
			w = appendRuns(w, cont)
		}
		w = append(appendRuns(w, z.line(i)), '\n')
	}
	return w
}

// ---- block structure ----

func fenceOpen(t string) (c byte, n int, lang string, ok bool) {
	if len(t) < 3 || t[0] != '`' && t[0] != '~' {
		return 0, 0, "", false
	}
	c = t[0]
	n = runLen(t, 0, c)
	info := strings.TrimSpace(t[n:])
	if n < 3 || c == '`' && strings.IndexByte(info, '`') >= 0 {
		return 0, 0, "", false
	}
	lang, _, _ = strings.Cut(info, " ")
	return c, n, lang, true
}

func isRule(t string) bool {
	c, n := byte(0), 0
	for i := 0; i < len(t); i++ {
		switch t[i] {
		case ' ':
		case '-', '*', '_':
			if c != 0 && t[i] != c {
				return false
			}
			c = t[i]
			n++
		default:
			return false
		}
	}
	return n >= 3
}

// listMarker returns the marker ("-", "1.") and the text after it, for a list item.
func listMarker(t string) (string, string, bool) {
	if len(t) >= 2 && (t[0] == '-' || t[0] == '*' || t[0] == '+') && t[1] == ' ' {
		return t[:1], strings.TrimLeft(t[2:], " "), true
	}
	d := 0
	for d < len(t) && d < 9 && t[d] >= '0' && t[d] <= '9' {
		d++
	}
	if d > 0 && d+1 < len(t) && (t[d] == '.' || t[d] == ')') && t[d+1] == ' ' {
		return t[:d+1], strings.TrimLeft(t[d+2:], " "), true
	}
	return "", "", false
}

// splitCells appends the cells of a table row to dst.
func splitCells(dst []string, l string) []string {
	l = strings.TrimSpace(l)
	l = strings.TrimPrefix(l, "|")
	if strings.HasSuffix(l, "|") && !strings.HasSuffix(l, "\\|") {
		l = l[:len(l)-1]
	}
	start := 0
	for i := 0; i < len(l); i++ {
		switch l[i] {
		case '\\':
			i++
		case '`':
			n := runLen(l, i, '`')
			if e := codeSpanEnd(l, i, n); e >= 0 {
				i = e + n - 1
			} else {
				i += n - 1
			}
		case '|':
			dst = append(dst, strings.TrimSpace(l[start:i]))
			start = i + 1
		}
	}
	return append(dst, strings.TrimSpace(l[start:]))
}

// isSeparator reports whether l is a table's "|---|:--:|" row.
func (m *Stream) isSeparator(l string) bool {
	if !strings.Contains(l, "-") {
		return false
	}
	m.cells = splitCells(m.cells[:0], l)
	for _, c := range m.cells {
		c = strings.TrimSuffix(strings.TrimPrefix(c, ":"), ":")
		if c == "" || strings.Trim(c, "-") != "" {
			return false
		}
	}
	return true
}

// ---- streaming ----

// Output is the terminal surface used while rendering a reply.
type Output struct {
	Width       func() int
	Write       func(string)
	ReplaceLine func([]byte)
}

// Stream renders one streamed reply at a time.
type Stream struct {
	Output Output

	line        []byte // the line being received
	shown       int    // bytes of it shown raw
	rawCols     int    // columns they take (counted high)
	rawStop     bool   // the first row is full: the rest shows when the line is rendered
	lineW       int    // terminal width when the line started
	decided     bool   // its first non-space character has arrived
	hold        bool   // a table row: not shown until the table is drawn
	long        bool   // over LineLimit: shown as plain text
	inCode      bool
	fenceC      byte
	fenceN      int
	fenceIndent int  // spaces before the opening fence (a block nested in a list item)
	quoteCode   bool // inside a fenced block that is inside a quote
	table       []string
	tableSz     int
	clean       []byte
	out         []byte
	runs        []run
	wr          wrapper

	// Table scratch, reused between tables.
	cells  []string
	aligns []uint8
	ends   []int
	rowEnd []int
	widths []int
	colWr  []wrapper
	rec    []run

	SuppressPreview bool // tests: show only rendered lines (the reference for streamed output)
}

// Reset clears the state from the previous reply.
func (m *Stream) Reset() {
	m.newLine()
	m.inCode, m.quoteCode = false, false
	m.dropTable()
	if cap(m.ends) > 4096 || cap(m.colWr) > 64 { // a huge earlier table: don't keep its buffers
		m.cells, m.ends, m.rowEnd, m.widths, m.colWr = nil, nil, nil, nil, nil
	}
	if cap(m.line) > 64<<10 {
		m.line = nil
	}
	if cap(m.out) > 64<<10 {
		m.out = nil
	}
}

// dropTable forgets the held rows, keeping the slice for the next table unless it was huge.
func (m *Stream) dropTable() {
	clear(m.table)
	m.table, m.tableSz = m.table[:0], 0
	if cap(m.table) > 256 {
		m.table = nil
	}
}

func (m *Stream) newLine() {
	m.line, m.decided, m.hold, m.long = m.line[:0], false, false, false
	m.shown, m.rawCols, m.rawStop, m.lineW = 0, 0, false, 0
}

func bytesString(b []byte) string { return unsafe.String(unsafe.SliceData(b), len(b)) }

// Write takes streamed text: control characters are dropped and tabs become spaces.
func (m *Stream) Write(s string) {
	c := m.clean[:0]
	for i := 0; i < len(s); i++ {
		switch b := s[i]; {
		case b == '\t':
			c = append(c, "    "...)
		case b == '\n' || b >= 0x20 && b != 0x7f:
			c = append(c, b)
		}
	}
	m.clean = c
	for len(c) > 0 {
		i := bytes.IndexByte(c, '\n')
		if i < 0 {
			m.partial(c)
			break
		}
		m.partial(c[:i])
		m.endLine()
		c = c[i+1:]
	}
	if cap(m.clean) > 64<<10 {
		m.clean = nil
	}
}

func (m *Stream) partial(p []byte) {
	if len(p) == 0 {
		return
	}
	if m.long {
		m.Output.Write(bytesString(p))
		return
	}
	if len(m.line)+len(p) > LineLimit { // too long to render: plain text from here on
		if m.hold || !m.decided { // nothing of this line is on screen yet: a pending table goes first
			m.flushTable()
			m.shown = 0
		}
		m.Output.Write(bytesString(m.line[m.shown:]))
		m.Output.Write(bytesString(p))
		m.long, m.hold, m.line = true, false, m.line[:0]
		return
	}
	m.line = append(m.line, p...)
	if !m.decided {
		k := 0
		for k < len(m.line) && m.line[k] == ' ' {
			k++
		}
		if k == len(m.line) {
			return // only spaces so far: nothing to show, and it may yet be a table row
		}
		m.decided = true
		m.hold = !m.inCode && m.line[k] == '|'
		if !m.hold && len(m.table) > 0 { // the table has ended: draw it, then this line
			m.flushTable()
			m.shown, m.rawCols, m.rawStop = 0, 0, false
		}
	}
	if !m.hold {
		m.showRaw()
	}
}

// showRaw shows more of the line as it streams, up to the end of the first row.
func (m *Stream) showRaw() {
	if m.rawStop || m.SuppressPreview {
		return
	}
	if m.lineW == 0 {
		m.lineW = m.Output.Width()
	}
	s := m.line[m.shown:]
	cut := 0
	for cut < len(s) && utf8.FullRune(s[cut:]) {
		r, size := utf8.DecodeRune(s[cut:])
		w := 1
		if r >= 0x1100 {
			w = 2
		}
		if m.rawCols+w > m.lineW-2 {
			m.rawStop = true
			break
		}
		m.rawCols += w
		cut += size
	}
	if cut > 0 {
		m.Output.Write(bytesString(s[:cut]))
		m.shown += cut
	}
}

func (m *Stream) endLine() {
	l := bytesString(m.line) // valid until the next partial() appends to m.line
	hold, long := m.hold, m.long
	m.newLine()
	if long {
		m.Output.Write("\n")
		return
	}
	if hold {
		m.table = append(m.table, strings.Clone(l))
		m.tableSz += len(l) + 16 // rows cost memory too, however short
		if len(m.table) == 2 && !m.isSeparator(m.table[1]) || m.tableSz > mdTableMax {
			m.flushTable() // not a table (or too big): plain lines
		}
		return
	}
	w := m.Output.Width() - 1
	out := m.out[:0]
	if len(m.table) > 0 {
		out = m.appendTable(out, w)
		m.dropTable()
	}
	out = m.appendLine(out, l, w)
	m.out = out
	m.Output.ReplaceLine(out)
}

func (m *Stream) flushTable() {
	if len(m.table) == 0 {
		return
	}
	m.out = m.appendTable(m.out[:0], m.Output.Width()-1)
	m.dropTable()
	m.Output.ReplaceLine(m.out)
}

// Flush ends the reply: renders what is pending. Every path leaves the cursor at the start of a
// fresh line.
func (m *Stream) Flush() {
	if len(m.line) > 0 || m.long || m.hold {
		m.endLine()
	}
	m.flushTable() // a table that was still open
	m.Reset()
}

// inline parses a line into m.runs (reused).
func (m *Stream) inline(s string, st uint8) []run {
	if cap(m.runs) > 4096 { // a huge earlier line: don't keep its buffer
		m.runs = nil
	}
	m.runs = parseInline(m.runs[:0], s, st, "")
	return m.runs
}

// appendLine renders one complete line (without its newline) and ends it with "\n". A fence
// line renders as nothing (or its language).
func (m *Stream) appendLine(w []byte, l string, width int) []byte {
	width = max(width, 20)
	t := strings.TrimLeft(l, " ")
	indent := len(l) - len(t)
	if m.inCode {
		if c, n, lang, ok := fenceOpen(t); ok && c == m.fenceC && n >= m.fenceN && lang == "" {
			m.inCode = false
			return w
		}
		strip := 0 // the fence's own indentation (a block nested in a list item) isn't code
		for strip < m.fenceIndent && strip < len(l) && l[strip] == ' ' {
			strip++
		}
		return appendCode(w, nil, l[strip:], width, m.fenceIndent)
	}
	if c, n, lang, ok := fenceOpen(t); ok {
		m.inCode, m.fenceC, m.fenceN, m.fenceIndent = true, c, n, min(indent, width/2)
		if lang != "" {
			w = append(appendRuns(w, []run{spaces(m.fenceIndent + 2), {s: lang, st: stDim}}), '\n')
		}
		return w
	}
	if t == "" || t[0] != '>' {
		m.quoteCode = false // a code block inside a quote ends with the quote
	}
	return m.appendBlock(w, l, width, nil, 0)
}

// appendBlock renders a line that is not fenced code: heading, rule, quote, list item or
// paragraph. Every row starts with pfx (the bars of the quotes it is inside); base is added to
// the text's style.
func (m *Stream) appendBlock(w []byte, l string, width int, pfx []run, base uint8) []byte {
	t := strings.TrimLeft(l, " ")
	indent := len(l) - len(t)
	room := max(width-runsWidth(pfx), 2)
	if t == "" {
		return append(appendRuns(w, pfx), '\n')
	}
	if indent < 4 {
		if h := runLen(t, 0, '#'); h >= 1 && h <= 6 && (h == len(t) || t[h] == ' ') {
			txt := strings.TrimSpace(t[h:])
			if s := strings.TrimRight(txt, "#"); s == "" || strings.HasSuffix(s, " ") {
				txt = strings.TrimSpace(s)
			}
			return m.appendWrapped(w, pfx, pfx, m.inline(txt, stHead), width)
		}
		if isRule(t) {
			w = appendRuns(w, pfx)
			return append(appendRuns(w, []run{{s: strings.Repeat("─", min(room, 80)), st: stDim}}), '\n')
		}
	}
	pre := spaces(min(indent, room/2))
	// Row prefixes: quote bars (pfx), then indentation and markers. Built in small arrays that
	// stay on the stack unless quotes nest deeply.
	var firstBuf, contBuf [6]run
	first := append(firstBuf[:0], pfx...)
	cont := append(contBuf[:0], pfx...)
	if t[0] == '>' {
		depth := 0
		for len(t) > 0 && t[0] == '>' {
			depth++
			t = strings.TrimPrefix(t[1:], " ")
		}
		for depth > 1 && runsWidth(pfx)+len(pre.s)+2*depth > width/2 { // keep room for the text
			depth--
		}
		bars := append(make([]run, 0, len(pfx)+2), pfx...)
		bars = append(bars, pre, run{s: strings.Repeat("│ ", depth), st: stDim})
		ft := strings.TrimLeft(t, " ")
		if m.quoteCode {
			if c, n, lang, ok := fenceOpen(ft); ok && c == m.fenceC && n >= m.fenceN && lang == "" {
				m.quoteCode = false
				return w
			}
			return appendCode(w, bars, t, width, 0)
		}
		if c, n, lang, ok := fenceOpen(ft); ok {
			m.quoteCode, m.fenceC, m.fenceN = true, c, n
			if lang != "" {
				w = append(appendRuns(appendRuns(w, bars), []run{{s: "  " + lang, st: stDim}}), '\n')
			}
			return w
		}
		return m.appendBlock(w, t, width, bars, base|stItalic)
	}
	if mark, rest, ok := listMarker(t); ok {
		marker := run{s: mark, st: stMark}
		if len(mark) == 1 {
			marker.s = "•"
			// Task list: "- [ ] todo" / "- [x] done".
			if len(rest) >= 3 && rest[0] == '[' && rest[2] == ']' && (len(rest) == 3 || rest[3] == ' ') &&
				(rest[1] == ' ' || rest[1] == 'x' || rest[1] == 'X') {
				marker = run{s: "[ ]", st: stDim}
				if rest[1] != ' ' {
					marker = run{s: "[x]", st: stCode}
				}
				rest = strings.TrimLeft(rest[3:], " ")
			}
		}
		first = append(first, pre, marker, run{s: " "})
		cont = append(cont, pre, spaces(strWidth(marker.s)+1))
		return m.appendWrapped(w, first, cont, m.inline(rest, base), width)
	}
	first = append(first, pre)
	return m.appendWrapped(w, first, first, m.inline(t, base), width)
}

// appendCode writes a code line after pfx and a gutter of indent+2 spaces, split at the width
// (spaces kept).
func appendCode(w []byte, pfx []run, l string, width, indent int) []byte {
	avail := max(width-runsWidth(pfx)-indent-2, 1)
	for {
		cut, used := 0, 0
		for cut < len(l) {
			r, size := utf8.DecodeRuneInString(l[cut:])
			if rw := termwidth.Rune(r); used+rw <= avail {
				used += rw
				cut += size
			} else {
				break
			}
		}
		if cut == 0 && l != "" {
			_, cut = utf8.DecodeRuneInString(l)
		}
		w = appendRuns(w, pfx)
		w = append(w, blanks[:min(indent+2, len(blanks))]...)
		if cut > 0 {
			w = appendRuns(w, []run{{s: l[:cut], st: stCode}})
		}
		w = append(w, '\n')
		if l = l[cut:]; l == "" {
			return w
		}
	}
}

// appendTable draws the held table rows with box characters, columns fitted to width. A table
// too wide to fit without splitting words is shown as records ("Header: value" lines per row).
// Rows that don't form a table render as plain lines.
func (m *Stream) appendTable(w []byte, width int) []byte {
	plain := func(w []byte) []byte {
		for _, l := range m.table {
			w = m.appendLine(w, l, width)
		}
		return w
	}
	if len(m.table) < 2 || !m.isSeparator(m.table[1]) {
		return plain(w)
	}
	// Column alignment from the separator row (m.cells holds its cells): 1 centre, 2 right.
	aligns := m.aligns[:0]
	for _, a := range m.cells {
		switch {
		case strings.HasPrefix(a, ":") && strings.HasSuffix(a, ":"):
			aligns = append(aligns, 1)
		case strings.HasSuffix(a, ":"):
			aligns = append(aligns, 2)
		default:
			aligns = append(aligns, 0)
		}
	}
	m.aligns = aligns
	// Every cell's runs go into one slice: cell c is arena[ends[c-1]:ends[c]], and row r's
	// cells are numbered rowEnd[r-1]..rowEnd[r]-1. No per-cell allocations.
	arena, ends, rowEnd := m.runs[:0], m.ends[:0], m.rowEnd[:0]
	ncol := 0
	for i, l := range m.table {
		if i == 1 {
			continue
		}
		st := uint8(0)
		if i == 0 {
			st = stHead
		}
		m.cells = splitCells(m.cells[:0], l)
		for _, c := range m.cells {
			arena = parseInline(arena, c, st, "")
			ends = append(ends, len(arena))
		}
		ncol = max(ncol, len(m.cells))
		rowEnd = append(rowEnd, len(ends))
	}
	m.runs, m.ends, m.rowEnd = arena, ends, rowEnd
	nrows := len(rowEnd)
	cell := func(r, j int) []run {
		c := j
		if r > 0 {
			c += rowEnd[r-1]
		}
		if c >= rowEnd[r] {
			return nil // a short row: missing cells are empty
		}
		from := 0
		if c > 0 {
			from = ends[c-1]
		}
		return arena[from:ends[c]]
	}

	if cap(m.widths) < 2*ncol {
		m.widths = make([]int, 2*ncol)
	}
	widths := m.widths[:ncol]        // each column's widest cell
	words := m.widths[ncol : 2*ncol] // and its longest word: narrower than that splits words
	clear(m.widths[:2*ncol])
	sum := 0
	for r := 0; r < nrows; r++ {
		for j := 0; j < ncol; j++ {
			c := cell(r, j)
			widths[j] = max(widths[j], runsWidth(c), 1)
			words[j] = max(words[j], longestWord(c), 1)
		}
	}
	for _, x := range widths {
		sum += x
	}
	// Too wide: narrow the widest column, one step at a time, but never below its longest word.
	avail := width - (3*ncol + 1)
	for sum > avail {
		k := -1
		for j := range widths {
			if widths[j] > words[j] && (k < 0 || widths[j] > widths[k]) {
				k = j
			}
		}
		if k < 0 {
			break
		}
		widths[k]--
		sum--
	}
	if sum > avail {
		// It can't fit without splitting words: show each row as a record instead, one
		// "Header: value" line per cell, which reads better than very narrow columns.
		for r := 1; r < nrows; r++ {
			if r > 1 {
				w = append(w, '\n')
			}
			for j := 0; j < ncol; j++ {
				c := cell(r, j)
				if len(c) == 0 {
					continue
				}
				rec := append(m.rec[:0], cell(0, j)...)
				if len(rec) > 0 {
					rec = append(rec, run{s: ": "})
				}
				rec = append(rec, c...)
				m.rec = rec
				w = m.appendWrapped(w, recIndent, recIndent, rec, width)
			}
		}
		if nrows == 1 { // only a header row
			for j := 0; j < ncol; j++ {
				w = m.appendWrapped(w, recIndent, recIndent, cell(0, j), width)
			}
		}
		if cap(m.rec) > 4096 {
			m.rec = nil
		}
		return w
	}

	border := func(w []byte, l, mid, r string) []byte {
		w = appendSGR(w, stDim)
		w = append(w, l...)
		for j, x := range widths {
			if j > 0 {
				w = append(w, mid...)
			}
			for k := 0; k < x+2; k++ {
				w = append(w, "─"...)
			}
		}
		return append(append(w, r...), "\x1b[0m\n"...)
	}
	pad := func(w []byte, n int) []byte {
		for ; n > 0; n-- {
			w = append(w, ' ')
		}
		return w
	}
	if cap(m.colWr) < ncol {
		m.colWr = make([]wrapper, ncol)
	}
	wr := m.colWr[:ncol] // one wrapper per column, reused for every row
	// Body rows get separators between them only when some row takes several lines.
	multi := false
	for r := 1; r < nrows; r++ {
		for j := 0; j < ncol; j++ {
			if runsWidth(cell(r, j)) > widths[j] {
				multi = true
			}
		}
	}
	drawRow := func(w []byte, r int) []byte {
		height := 1
		for j := 0; j < ncol; j++ {
			wr[j].wrap(cell(r, j), widths[j])
			height = max(height, wr[j].lines())
		}
		multi = multi || height > 1
		for k := 0; k < height; k++ {
			for j := 0; j < ncol; j++ {
				w = append(appendSGR(w, stDim), "│\x1b[0m "...)
				var line []run
				if k < wr[j].lines() {
					line = wr[j].line(k)
				}
				gap := widths[j] - runsWidth(line)
				left := 0
				if j < len(aligns) {
					switch aligns[j] {
					case 1:
						left = gap / 2
					case 2:
						left = gap
					}
				}
				w = pad(w, left)
				w = appendRuns(w, line)
				w = pad(w, gap-left+1)
			}
			w = append(append(appendSGR(w, stDim), "│"...), "\x1b[0m\n"...)
		}
		return w
	}
	w = border(w, "┌", "┬", "┐")
	w = drawRow(w, 0)
	w = border(w, "├", "┼", "┤")
	for r := 1; r < nrows; r++ {
		if r > 1 && multi {
			w = border(w, "├", "┼", "┤")
		}
		w = drawRow(w, r)
	}
	return border(w, "└", "┴", "┘")
}
