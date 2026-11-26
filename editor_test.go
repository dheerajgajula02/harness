package main

import (
	"bufio"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

func names(ms []cmdMatch) []string {
	out := make([]string, len(ms))
	for i, m := range ms {
		out[i] = commandSpecs[m.cmd].name
	}
	return out
}

func TestSearchRanking(t *testing.T) {
	cases := []struct {
		q     string
		first string
		has   []string
	}{
		{"", "help", nil},
		{"eff", "effort", nil},
		{"var", "effort", nil}, // alias
		{"variant", "effort", nil},
		{"think", "effort", nil},
		{"ses", "sessions", nil},
		{"res", "", []string{"sessions", "new"}}, // resume / reset aliases
		{"cfg", "config", nil},                   // subsequence
		{"settings", "config", nil},
		{"q", "exit", nil}, // exact alias beats prefixes
		{"quit", "exit", nil},
		{"mod", "model", []string{"models"}},
		{"memory", "mem", nil},
	}
	buf := make([]cmdMatch, 0, maxMatches)
	for _, c := range cases {
		got := names(searchCommands(c.q, buf))
		if len(got) == 0 {
			t.Errorf("%q: no matches", c.q)
			continue
		}
		if c.first != "" && got[0] != c.first {
			t.Errorf("%q: first = %s, want %s (all %v)", c.q, got[0], c.first, got)
		}
		for _, h := range c.has {
			if !strings.Contains(strings.Join(got, ","), h) {
				t.Errorf("%q: missing %s in %v", c.q, h, got)
			}
		}
	}
	if got := searchCommands("", buf); len(got) != len(commandSpecs) {
		t.Errorf("empty query should list every command, got %d", len(got))
	}
	if got := searchCommands("zzzx", buf); len(got) != 0 {
		t.Errorf("nonsense matched %v", names(got))
	}
}

func TestSearchNoAllocs(t *testing.T) {
	buf := make([]cmdMatch, 0, maxMatches)
	for _, q := range []string{"", "e", "var", "cfg", "zzz"} {
		if n := testing.AllocsPerRun(100, func() { searchCommands(q, buf) }); n != 0 {
			t.Errorf("searchCommands(%q) allocates %v times", q, n)
		}
	}
}

func BenchmarkSearch(b *testing.B) {
	buf := make([]cmdMatch, 0, maxMatches)
	for i := 0; i < b.N; i++ {
		searchCommands("cfg", buf)
	}
}

func testEditor(keys string) *editor {
	return &editor{ui: &UI{}, in: bufio.NewReader(strings.NewReader(keys)), out: io.Discard,
		matches: make([]cmdMatch, 0, maxMatches), width: 40}
}

func TestEditorKeys(t *testing.T) {
	cases := []struct{ name, keys, want string }{
		{"plain text", "hello\r", "hello"},
		{"enter on a partial command runs the highlighted one", "/var\r", "/effort"},
		{"alias with argument passes through", "/variant high\r", "/variant high"},
		{"tab completes, then type an argument", "/ef\tlow\r", "/effort low"},
		{"down arrow moves the menu", "/se\x1b[B\r", "/tools"}, // sessions, servers(/tools), settings(/config)
		{"exact name runs as typed", "/model\r", "/model"},
		{"exact alias runs as typed", "/q\r", "/q"},
		{"uppercase still searches", "/EFF\r", "/effort"},
		{"left arrow then insert", "abc\x1b[D\x1b[DX\r", "aXbc"},
		{"home/end keys", "bc\x1b[Ha\x1b[Fd\r", "abcd"},
		{"backspace", "abx\x7fc\r", "abc"},
		{"delete key", "abxc\x1b[D\x1b[D\x1b[3~\r", "abc"},
		{"ctrl-u clears to start", "junk\x15ok\r", "ok"},
		{"ctrl-w deletes a word", "one two\x17three\r", "one three"},
		{"ctrl-c clears a non-empty line", "abc\x03def\r", "def"},
		{"backslash continues the line", "a\\\rb\r", "a\nb"},
		{"bracketed paste keeps newlines", "\x1b[200~line1\r\nline2\x1b[201~\r", "line1\nline2"},
		{"paste with an escape-like byte", "\x1b[200~a\x1b[2b\x1b[201~\r", "a\x1b[2b"},
		{"utf-8", "héllo wörld\r", "héllo wörld"},
		{"long line scrolls without breaking", strings.Repeat("x", 300) + "\r", strings.Repeat("x", 300)},
	}
	for _, c := range cases {
		got, err := testEditor(c.keys).readLine()
		if err != nil || got != c.want {
			t.Errorf("%s: got %q (%v), want %q", c.name, got, err, c.want)
		}
	}
}

func TestEditorHistoryAndExit(t *testing.T) {
	e := testEditor("first\rsecond\r\x1b[A\x1b[A\r\x1b[A\x1b[B\x1b[B\r")
	for _, want := range []string{"first", "second", "first", ""} {
		got, err := e.readLine()
		if err != nil || got != want {
			t.Fatalf("history: got %q (%v), want %q", got, err, want)
		}
	}
	if _, err := testEditor("\x03").readLine(); !errors.Is(err, errInterrupt) {
		t.Errorf("ctrl-c on empty line: %v", err)
	}
	if _, err := testEditor("\x04").readLine(); err != io.EOF {
		t.Errorf("ctrl-d on empty line: %v", err)
	}
}

func TestResolveCommand(t *testing.T) {
	for in, want := range map[string]string{"effort": "effort", "variant": "effort", "VARIANT": "effort",
		"resume": "sessions", "quit": "exit", "settings": "config", "nope": ""} {
		if got := resolveCommand(in); got != want {
			t.Errorf("resolveCommand(%q) = %q, want %q", in, got, want)
		}
	}
	seen := map[string]string{}
	for _, c := range commandSpecs {
		for _, k := range append([]string{c.name}, c.aliases...) {
			if prev, dup := seen[k]; dup {
				t.Errorf("%q is used by both /%s and /%s", k, prev, c.name)
			}
			seen[k] = c.name
		}
	}
}

// One keystroke with the menu open: insert, search, redraw.
func BenchmarkKeystroke(b *testing.B) {
	e := testEditor("")
	e.ui = &UI{color: true}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		e.buf, e.pos = append(e.buf[:0], '/', 'e'), 2
		e.insert('f')
		e.draw()
	}
}

// vt is a minimal terminal: enough of VT100 to check what the editor puts on screen.
type vt struct {
	t          *testing.T
	width      int
	rows       [][]rune
	row, col   int
	autoWraps  int
	scrollback int
}

func (v *vt) Write(p []byte) (int, error) {
	s := []rune(string(p))
	for i := 0; i < len(s); i++ {
		switch r := s[i]; r {
		case '\r':
			v.col = 0
		case '\n': // the tty's output processing (ONLCR) makes it CR LF
			v.row++
			v.col = 0
		case 0x1b:
			if i+1 < len(s) && s[i+1] == ']' { // OSC (hyperlinks): skip to BEL
				for i < len(s) && s[i] != 7 {
					i++
				}
				continue
			}
			j, num := i+2, 0
			for ; j < len(s) && (s[j] >= '0' && s[j] <= '9' || s[j] == ';' || s[j] == '?'); j++ {
				if s[j] >= '0' && s[j] <= '9' {
					num = num*10 + int(s[j]-'0')
				}
			}
			if num == 0 {
				num = 1
			}
			switch s[j] {
			case 'A':
				v.row = max(0, v.row-num)
			case 'C':
				v.col = min(v.width-1, v.col+num)
			case 'K':
				v.line()
				if v.col < len(v.rows[v.row]) {
					v.rows[v.row] = v.rows[v.row][:v.col]
				}
			case 'J': // erase below
				v.line()
				if v.col < len(v.rows[v.row]) {
					v.rows[v.row] = v.rows[v.row][:v.col]
				}
				v.rows = v.rows[:v.row+1]
			}
			i = j
		default:
			if v.col >= v.width {
				v.autoWraps++
				v.row, v.col = v.row+1, 0
			}
			v.line()
			for len(v.rows[v.row]) <= v.col {
				v.rows[v.row] = append(v.rows[v.row], ' ')
			}
			v.rows[v.row][v.col] = r
			v.col += runeWidth(r)
		}
	}
	return len(p), nil
}

func (v *vt) line() {
	for len(v.rows) <= v.row {
		v.rows = append(v.rows, nil)
	}
}

func (v *vt) screen() []string {
	var out []string
	for _, r := range v.rows {
		out = append(out, strings.TrimRight(string(r), " "))
	}
	for len(out) > 0 && out[len(out)-1] == "" {
		out = out[:len(out)-1]
	}
	return out
}

// typeKeys feeds keys one by one into an editor drawing on v and returns the editor.
func typeKeys(v *vt, height int, keys string) *editor {
	e := &editor{ui: &UI{}, in: bufio.NewReader(strings.NewReader("")), out: v, prompt: "> ",
		matches: make([]cmdMatch, 0, maxMatches), width: v.width, height: height}
	e.draw()
	for _, r := range keys {
		e.insert(r)
		e.draw()
	}
	return e
}

func TestEditorWrapsLongInput(t *testing.T) {
	v := &vt{t: t, width: 20}
	text := strings.Repeat("abcdefghij", 5) // 50 chars, 17 per row at width 20
	e := typeKeys(v, 0, text)
	got := v.screen()
	want := []string{"> " + text[:17], "  " + text[17:34], "  " + text[34:]}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("screen:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if v.autoWraps != 0 {
		t.Errorf("terminal auto-wrapped %d times; the editor should break rows itself", v.autoWraps)
	}
	if v.row != 2 || v.col != 2+16 {
		t.Errorf("cursor at %d,%d, want 2,18", v.row, v.col)
	}
	// Move left across a row boundary and insert: rows reflow, cursor follows.
	for i := 0; i < 20; i++ {
		e.pos--
	}
	e.insert('X')
	e.draw()
	joined := strings.Join(v.screen(), "")
	joined = strings.ReplaceAll(strings.TrimPrefix(joined, "> "), "  ", "")
	if joined != text[:30]+"X"+text[30:] {
		t.Errorf("after insert: %q", joined)
	}
	if v.row != 1 || v.col != 2+14 {
		t.Errorf("cursor after insert at %d,%d, want 1,16", v.row, v.col)
	}
	// Deleting back to one line clears the rows below.
	e.buf, e.pos = e.buf[:5], 5
	e.changed()
	e.draw()
	if got := v.screen(); len(got) != 1 || got[0] != "> abcde" {
		t.Errorf("after shrinking: %q", got)
	}
	// Finishing moves below the input.
	e.finish()
	if v.row != 1 {
		t.Errorf("finish left the cursor on row %d", v.row)
	}
}

func TestEditorWrapEdgeCases(t *testing.T) {
	v := &vt{t: t, width: 20}
	typeKeys(v, 0, strings.Repeat("x", 17)) // exactly one full row: cursor goes to the next row
	if got := v.screen(); len(got) != 1 || v.row != 1 || v.col != 2 {
		t.Errorf("full row: screen %q cursor %d,%d", got, v.row, v.col)
	}
	v = &vt{t: t, width: 20}
	typeKeys(v, 0, "line one\nline two")
	if got := strings.Join(v.screen(), "|"); got != "> line one|. line two" {
		t.Errorf("newline rendering: %q", got)
	}
	v = &vt{t: t, width: 20}
	typeKeys(v, 0, strings.Repeat("字", 10)) // wide characters: 8 per row (16 columns)
	if got := v.screen(); len(got) != 2 || v.autoWraps != 0 || v.col != 2+4 {
		t.Errorf("wide runes: %q cursor col %d autowraps %d", got, v.col, v.autoWraps)
	}
	v = &vt{t: t, width: 20}
	e := typeKeys(v, 6, strings.Repeat("y", 17*20)) // 20 rows of text, terminal 6 rows high
	if len(v.screen()) > 6 || e.drawn != 4 {
		t.Errorf("tall input should show a window of rows: drawn %d, screen %d rows", e.drawn, len(v.screen()))
	}
	v = &vt{t: t, width: 30}
	e = typeKeys(v, 0, "/se") // menu below a wrapped block still lines up
	if got := v.screen(); len(got) < 2 || got[0] != "> /se" || v.row != 0 || v.col != 5 {
		t.Errorf("menu: %q cursor %d,%d", got, v.row, v.col)
	}
	e.buf, e.pos = e.buf[:0], 0
	e.changed()
	e.draw()
	if got := v.screen(); len(got) != 1 {
		t.Errorf("menu rows not cleared: %q", got)
	}
}

func TestModelListFetchedOnce(t *testing.T) {
	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		io.WriteString(w, `{"data":[{"id":"b-model"},{"id":"a-model","capabilities":{"reasoning":{"supported":true,"effort":["low","high"]}}}]}`)
	}))
	defer srv.Close()
	defer delete(modelInfoCache, modelCacheKey(srv.URL, "k"))
	for i := 0; i < 3; i++ {
		infos, err := providerModels(srv.URL, "k")
		if err != nil || len(infos) != 2 || infos[0].ID != "a-model" || len(infos[0].Efforts) != 2 {
			t.Fatalf("models: %+v %v", infos, err)
		}
	}
	cfg := &Config{BaseURL: srv.URL, APIKey: "k", Model: "a-model"}
	if m, err := cfg.modelInfo(); err != nil || m.ID != "a-model" {
		t.Fatalf("modelInfo: %+v %v", m, err)
	}
	if hits != 1 {
		t.Errorf("/models fetched %d times, want once per run", hits)
	}
}

func TestReadField(t *testing.T) {
	v := &vt{width: 60}
	e := &editor{ui: &UI{}, in: bufio.NewReader(strings.NewReader("/v1/x\r")), out: v, prompt: "> ",
		matches: make([]cmdMatch, 0, maxMatches), width: 60}
	got, err := e.readField("base URL: ", "https://h", false)
	if err != nil || got != "https://h/v1/x" {
		t.Fatalf("field with initial text: %q %v (a leading / must not open the command menu)", got, err)
	}
	if len(e.hist) != 0 || e.prompt != "> " || e.field {
		t.Errorf("field leaked into the prompt: hist %v prompt %q field %v", e.hist, e.prompt, e.field)
	}
	v = &vt{width: 60}
	e.in, e.out = bufio.NewReader(strings.NewReader("\x1b[200~sk-secret-123\n\x1b[201~\r")), v
	got, err = e.readField("API key: ", "", true)
	if err != nil || got != "sk-secret-123" {
		t.Fatalf("pasted secret: %q %v", got, err)
	}
	if s := strings.Join(v.screen(), "|"); strings.Contains(s, "secret") || !strings.Contains(s, "API key: ****") {
		t.Errorf("secret shown on screen: %q", s)
	}
	e.in = bufio.NewReader(strings.NewReader("\x03"))
	if _, err := e.readField("name: ", "", false); !errors.Is(err, errInterrupt) {
		t.Errorf("ctrl-c should cancel a field: %v", err)
	}
}

func TestValidProviderName(t *testing.T) {
	for n, ok := range map[string]bool{"openrouter": true, "local-llm_2.0": true, "": false, "a/b": false, "has space": false} {
		if validProviderName(n) != ok {
			t.Errorf("validProviderName(%q) != %v", n, ok)
		}
	}
}

func TestRuneWidth(t *testing.T) {
	for r, want := range map[rune]int{'a': 1, 'é': 1, '│': 1, '─': 1, '•': 1, '▌': 1, '…': 1, '⚠': 1, 'ｱ': 1,
		'字': 2, '한': 2, 'Ａ': 2, '🚀': 2, '✅': 2, '❌': 2, '⭐': 2, '😀': 2, '🧪': 2, '、': 2,
		0x301: 0, 0x200d: 0, 0xfe0f: 0, 0x200b: 0, 0x93e: 1, 0x1f3fb: 2} {
		if got := runeWidth(r); got != want {
			t.Errorf("runeWidth(%U %q) = %d, want %d", r, r, got, want)
		}
	}
	for _, tab := range [][][2]rune{zeroWidthRanges[:], wideRanges[:]} {
		for i, x := range tab {
			if x[0] > x[1] || i > 0 && x[0] <= tab[i-1][1] {
				t.Fatalf("width table not sorted at %d: %x", i, x)
			}
		}
	}
	if n := testing.AllocsPerRun(100, func() { runeWidth('🚀'); runeWidth('字'); runeWidth(0x301) }); n != 0 {
		t.Errorf("runeWidth allocates")
	}
}

// Dumps runeWidth for every code point, for cross-checking against other width tables.
func TestDumpWidths(t *testing.T) {
	path := os.Getenv("WIDTH_DUMP")
	if path == "" {
		t.Skip("set WIDTH_DUMP=file to write the table")
	}
	b := make([]byte, 0x40000)
	for r := range b {
		b[r] = '0' + byte(runeWidth(rune(r)))
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		t.Fatal(err)
	}
}
