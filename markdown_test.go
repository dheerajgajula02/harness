package main

import (
	"fmt"
	"io"
	"math/rand"
	"os"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"
)

var ansi = regexp.MustCompile("\x1b\\[[0-9;]*m|\x1b\\]8;;[^\x07]*\x07")

func plainRuns(runs []run) string {
	var b strings.Builder
	for _, r := range runs {
		b.WriteString(r.s)
	}
	return b.String()
}

func TestParseInline(t *testing.T) {
	cases := []struct{ in, text, styled string }{
		{"plain text", "plain text", ""},
		{"a **bold** b", "a bold b", "bold:B"},
		{"a *it* b", "a it b", "it:I"},
		{"a _it_ b", "a it b", "it:I"},
		{"snake_case_name", "snake_case_name", ""},
		{"2 * 3 * 4", "2 * 3 * 4", ""},
		{"use `x := 1` here", "use x := 1 here", "x := 1:C"},
		{"``a ` b``", "a ` b", "a ` b:C"},
		{"`**not bold**`", "**not bold**", "**not bold**:C"},
		{"~~gone~~", "gone", "gone:S"},
		{"***both***", "both", "both:BI"},
		{"**bold with `code`**", "bold with code", "bold with :B code:BC"},
		{`\*not italic\*`, "*not italic*", ""},
		{"[site](https://ex.com/a)", "site (https://ex.com/a)", "site:L"},
		{"[ex.com](https://ex.com)", "ex.com", "ex.com:L"},
		{"[https://ex.com](https://ex.com)", "https://ex.com", "https://ex.com:L"},
		{"<https://ex.com/x>", "https://ex.com/x", "https://ex.com/x:L"},
		{"![alt](img.png)", "alt (img.png)", "alt:L"},
		{"unclosed **bold", "unclosed **bold", ""},
		{"unclosed `code", "unclosed `code", ""},
		{"[not a link] (x)", "[not a link] (x)", ""},
		{"f(a)[0]", "f(a)[0]", ""},
		// Malformed (an italic closed with two stars): the stray markers stay as text and the
		// well-formed part after them is still styled; nothing in between turns bold.
		{"*italic text**, **_bold and italic_**, and", "*italic text**, bold and italic, and", "bold and italic:BI"},
		{"see **Note:** then (**x**) and \"**q**\" end", "see Note: then (x) and \"q\" end", "Note::B x:B q:B"},
		{"- **`code`** and **bold**.", "- code and bold.", "code:BC bold:B"},
		{"**a** **b**, **c**; *d*.", "a b, c; d.", "a:B b:B c:B d:I"},
		{"rules: ---, ***, and ___ here", "rules: ---, ***, and ___ here", ""},
		{"中文**重点**内容 and **重要：**文本", "中文重点内容 and 重要：文本", "重点:B 重要：:B"},
	}
	for _, c := range cases {
		runs := parseInline(nil, c.in, 0, "")
		if got := plainRuns(runs); got != c.text {
			t.Errorf("%q: text %q, want %q", c.in, got, c.text)
		}
		var styled []string
		for _, r := range runs {
			code := ""
			for _, f := range []struct {
				b uint8
				c string
			}{{stBold, "B"}, {stItalic, "I"}, {stCode, "C"}, {stStrike, "S"}, {stLink, "L"}} {
				if r.st&f.b != 0 {
					code += f.c
				}
			}
			if code != "" {
				styled = append(styled, r.s+":"+code)
			}
		}
		if got := strings.Join(styled, " "); got != c.styled {
			t.Errorf("%q: styled %q, want %q", c.in, got, c.styled)
		}
	}
}

func render(t *testing.T, doc string, width int) []string {
	m := &mdStream{}
	var out []byte
	for _, l := range strings.Split(doc, "\n") {
		out = m.appendLine(out, l, width)
	}
	lines := strings.Split(strings.TrimSuffix(ansi.ReplaceAllString(string(out), ""), "\n"), "\n")
	for _, l := range lines {
		if strWidth(l) > width {
			t.Errorf("line wider than %d: %q", width, l)
		}
	}
	return lines
}

func TestRenderBlocks(t *testing.T) {
	cases := []struct{ in, want string }{
		{"## What changed ##", "What changed"},
		{"# C#", "C#"},
		{"- item **one**", "• item one"},
		{"  * nested", "  • nested"},
		{"12. twelfth", "12. twelfth"},
		{"> quoted *text*", "│ quoted text"},
		{"> > deep", "│ │ deep"},
		{"---", strings.Repeat("─", 40)},
		{"* * *", strings.Repeat("─", 40)},
		{"```go\nx := 1\n    if y {\n```", "  go\n  x := 1\n      if y {"},
		{"~~~\n| not | a table |\n~~~", "  | not | a table |"},
		{"- a long item that has to wrap onto the next row of the terminal",
			"• a long item that has to wrap onto the\n  next row of the terminal"},
		{"a_very_long_word_without_any_spaces_that_cannot_fit_on_one_row_at_all",
			"a_very_long_word_without_any_spaces_that\n_cannot_fit_on_one_row_at_all"},
		{"字字字字字字字字字字字字字字字字字字字字字字", "字字字字字字字字字字字字字字字字字字字字\n字字"},
		{"#hashtag stays", "#hashtag stays"},
		{"> ### Quoted heading\n> * item one\n>   * nested\n> 1. numbered\n>\n> > deeper", "│ Quoted heading\n│ • item one\n│   • nested\n│ 1. numbered\n│ \n│ │ deeper"},
		{"> ```sh\n> echo *hi* **x**\n> ```\n> after *it*", "│   sh\n│   echo *hi* **x**\n│ after it"},
		{"> ```\n> code\nnot quoted **b**", "│   code\nnot quoted b"},
		{"- [ ] todo item\n- [x] done item\n- [X] also done\n- [link](https://e.x) item", "[ ] todo item\n[x] done item\n[x] also done\n• link (https://e.x) item"},
		{"1. step\n   ```bash\n   echo hi\n     indented\n   ```\n   after", "1. step\n     bash\n     echo hi\n       indented\n   after"},
		{"  - deep\n      ```\n      x = *1*\n      ```", "  • deep\n        x = *1*"},
		{"```\n```not a close\n```", "  ```not a close"},
		{"> > > > > > > > > > > > deep quote text here", "│ │ │ │ │ │ │ │ │ │ deep quote text here"}, // bars capped at half the width
		{"", ""},
	}
	for _, c := range cases {
		got := strings.Join(render(t, c.in, 40), "\n")
		if got != c.want {
			t.Errorf("%q:\n%s\nwant:\n%s", c.in, got, c.want)
		}
	}
}

func renderTable(doc string, width int) string {
	m := &mdStream{table: strings.Split(doc, "\n")}
	m.appendTable(nil, 200) // a first table, so the second one runs on reused buffers
	m.table = strings.Split(doc, "\n")
	return strings.TrimSuffix(ansi.ReplaceAllString(string(m.appendTable(nil, width)), ""), "\n")
}

func TestRenderTable(t *testing.T) {
	got := renderTable("| Change | Status |\n|---|:---:|\n| Disk `limit` | Active |\n| CPU \\| sleep | Off |", 60)
	want := `┌─────────────┬────────┐
│ Change      │ Status │
├─────────────┼────────┤
│ Disk limit  │ Active │
│ CPU | sleep │  Off   │
└─────────────┴────────┘`
	if got != want {
		t.Errorf("table:\n%s\nwant:\n%s", got, want)
	}
	// Too wide: the widest column narrows and cells wrap, with separators between rows.
	got = renderTable("| a | b |\n|---|---|\n| short | a much longer cell that will need to wrap |\n| x | y |", 30)
	want = `┌───────┬────────────────────┐
│ a     │ b                  │
├───────┼────────────────────┤
│ short │ a much longer cell │
│       │ that will need to  │
│       │ wrap               │
├───────┼────────────────────┤
│ x     │ y                  │
└───────┴────────────────────┘`
	if got != want {
		t.Errorf("wrapped table:\n%s\nwant:\n%s", got, want)
	}
	for _, l := range strings.Split(got, "\n") {
		if strWidth(l) > 30 {
			t.Errorf("table row wider than 30: %q", l)
		}
	}
	// Short columns keep whole words; the long-text column gives up the space.
	got = renderTable("| Code | Name | Meaning |\n|---|---|---|\n| 401 | Unauthorized | The request lacks valid authentication credentials |", 50)
	want = `┌──────┬──────────────┬──────────────────────────┐
│ Code │ Name         │ Meaning                  │
├──────┼──────────────┼──────────────────────────┤
│ 401  │ Unauthorized │ The request lacks valid  │
│      │              │ authentication           │
│      │              │ credentials              │
└──────┴──────────────┴──────────────────────────┘`
	if got != want {
		t.Errorf("word-aware widths:\n%s\nwant:\n%s", got, want)
	}
	// Emoji and CJK cells line up (two columns each).
	got = renderTable("| 状态 | ok |\n|---|---|\n| ✅ | 成功 |\n| ❌ | no |", 40)
	want = `┌──────┬──────┐
│ 状态 │ ok   │
├──────┼──────┤
│ ✅   │ 成功 │
│ ❌   │ no   │
└──────┴──────┘`
	if got != want {
		t.Errorf("emoji table:\n%s\nwant:\n%s", got, want)
	}
	// Not a table (no separator row): plain lines.
	if got := renderTable("| just | pipes |\n| more | pipes |", 40); got != "| just | pipes |\n| more | pipes |" {
		t.Errorf("non-table: %q", got)
	}
	// Too narrow to fit without splitting words: one record per row, nothing lost.
	got = renderTable("| Code | Name | Meaning |\n|---|---|---|\n| 401 | Unauthorized | The request lacks valid authentication credentials |\n| 404 | Not Found | |", 30)
	want = "│ Code: 401\n│ Name: Unauthorized\n│ Meaning: The request lacks\n│ valid authentication\n│ credentials\n\n│ Code: 404\n│ Name: Not Found"
	if got != want {
		t.Errorf("record layout:\n%s\nwant:\n%s", got, want)
	}
	if got = renderTable("| a | b | c | d | e | f |\n|-|-|-|-|-|-|\n| 1 | 2 | 3 | 4 | 5 | 6 |", 20); got != "│ a: 1\n│ b: 2\n│ c: 3\n│ d: 4\n│ e: 5\n│ f: 6" {
		t.Errorf("many columns: %q", got)
	}
	if got = renderTable("| alpha | beta | gamma | delta |\n|---|---|---|---|", 20); got != "│ alpha\n│ beta\n│ gamma\n│ delta" {
		t.Errorf("header-only table: %q", got)
	}
}

// streamScreen streams doc through the markdown renderer in the given chunk sizes and returns
// what a terminal of the given width shows.
func streamScreen(t *testing.T, doc string, width int, chunks []int) []string {
	return streamScreenWrap(t, doc, width, chunks, false)
}

func streamScreenWrap(t *testing.T, doc string, width int, chunks []int, wrapOK bool) []string {
	return streamWith(t, doc, width, chunks, wrapOK, false, nil)
}

// streamWith streams doc; noRaw renders only finished lines (the reference); ed, if set, is an
// input box drawn below the output on the same terminal, as during a turn.
func streamWith(t *testing.T, doc string, width int, chunks []int, wrapOK, noRaw bool, v *vt) []string {
	r, w, _ := os.Pipe()
	stdout := os.Stdout
	os.Stdout = w
	done := make(chan []byte)
	go func() { b, _ := io.ReadAll(r); done <- b }()
	resetLive()
	live.width, live.height = width, 40
	u := &UI{color: true, markdown: true}
	u.md.noRaw = noRaw
	if v != nil {
		e := &editor{ui: &UI{color: true}, out: v, prompt: "> ", matches: make([]cmdMatch, 0, maxMatches),
			width: width, height: 40}
		live.ed, live.running = e, true
		e.setText("typing while it streams")
		e.draw()
		defer func() { live.ed, live.running = nil, false }()
	}
	u.BeginAssistant()
	i, k := 0, 0
	for i < len(doc) {
		n := len(doc) - i
		if len(chunks) > 0 {
			n = min(n, chunks[k%len(chunks)])
			k++
		}
		u.Text(doc[i : i+n])
		i += n
	}
	u.EndAssistant()
	if afterStream != nil {
		afterStream()
	}
	os.Stdout = stdout
	w.Close()
	out := <-done
	if v == nil {
		v = &vt{t: t, width: width}
		v.Write(out)
	} else if len(out) > 0 {
		t.Errorf("output bypassed the input box: %q", out)
	}
	if v.autoWraps != 0 && !wrapOK {
		t.Errorf("output reached the last column %d times", v.autoWraps)
	}
	return v.screen()
}

var afterStream func() // test hook: runs right after the reply ends

// However a reply ends, the next output starts on its own line, with no blank line before it.
func TestReplyEndings(t *testing.T) {
	afterStream = func() { uiOut("[stats]\n") }
	defer func() { afterStream = nil }()
	for doc, want := range map[string]string{
		"abc":                     "abc|[stats]",
		"abc\n":                   "abc|[stats]",
		"- item":                  "• item|[stats]",
		"| a |\n|---|\n| 1 |":     "┌───┐|│ a │|├───┤|│ 1 │|└───┘|[stats]",
		"| a |\n|---|\n| 1 |\n":   "┌───┐|│ a │|├───┤|│ 1 │|└───┘|[stats]",
		"text\n| a |\n|---|\n| 1": "text|┌───┐|│ a │|├───┤|│ 1 │|└───┘|[stats]",
		"```\ncode":               "  code|[stats]",
		"  | x":                   "  | x|[stats]",
		"| only one row |":        "| only one row ||[stats]",
		"   ":                     "|[stats]",
	} {
		for _, chunks := range [][]int{nil, {1}, {2, 5}} {
			if got := strings.Join(streamScreen(t, doc, 40, chunks), "|"); got != want {
				t.Errorf("%q chunks %v: %q, want %q", doc, chunks, got, want)
			}
		}
	}
}

var docParts = []string{
	"# Heading one\n", "## Sub **heading** `code`\n", "plain paragraph line\n",
	"A long paragraph with **bold words**, `inline code`, *italics* and a [link](https://example.com/path) that wraps several times across the terminal width.\n",
	"- item one\n", "- item with `code` and **bold** that is long enough to wrap onto another row\n",
	"  - nested item\n", "1. first\n", "2. second\n", "> a quote with *style*\n", "---\n", "\n", "\n",
	"| Col A | Col B |\n|---|---|\n| one | two **bold** |\n| three | a longer cell value here |\n",
	"| not | a table |\nplain after pipes\n", "```python\ndef f(x):\n\treturn x * 2  # comment\n```\n",
	"emoji ✅ and 字 wide 🚀 text\n", "trailing text without newline",
	"`unclosed code and **unclosed bold\n", "|starts with pipe but alone\n",
	"字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字字\n",
	"edge 🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀🚀 done\n",
	"averyveryveryveryveryveryveryveryveryveryveryveryveryverylongwordwithoutbreaks end\n",
	"~~~\n| in | code |\n|---|---|\n~~~\n", "    indented four spaces\n", "* star list **b**\n",
	"| a | b | c | d | e | f | g |\n|-|-|-|-|-|-|-|\n| 1 | 2 | 3 | 4 | 5 | 6 | 7 |\n",
	"   \n", "> quote line one\n> quote line two with `code`\n",
	"> ## quoted heading\n> - quoted item that is long enough to wrap onto a second row inside the quote\n> ```\n> quoted *code*\n> ```\n",
	"- [ ] task to do\n- [x] task done\n", "1. step\n   ```bash\n   echo hi\n   ```\n", "status ✅ ok ❌ bad ⚠️ warn 🚀\n",
	"| s | t |\n|---|---|\n| ✅ | 完成 |\n| ❌ | 失败 text |\n", "> > nested quote\n", "      ```\n      deep code\n      ```\n",
}

func TestStreamingMatchesWholeText(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	iters := 300
	if os.Getenv("MD_FUZZ") != "" {
		iters = 5000
	}
	for n := 0; n < iters; n++ {
		var b strings.Builder
		for p := rng.Intn(8) + 1; p > 0; p-- {
			b.WriteString(docParts[rng.Intn(len(docParts))])
		}
		doc := b.String()
		width := 20 + rng.Intn(70)
		whole := streamScreen(t, doc, width, nil)
		chunks := make([]int, 5)
		for i := range chunks {
			chunks[i] = 1 + rng.Intn(12)
		}
		parts := streamScreen(t, doc, width, chunks)
		if strings.Join(whole, "\n") != strings.Join(parts, "\n") {
			t.Fatalf("doc %q width %d chunks %v:\nwhole:\n%s\nstreamed:\n%s", doc, width, chunks,
				strings.Join(whole, "\n"), strings.Join(parts, "\n"))
		}
		ref := streamWith(t, doc, width, nil, false, true, nil)
		if strings.Join(ref, "\n") != strings.Join(parts, "\n") {
			t.Fatalf("doc %q width %d: streamed screen differs from the rendered reference:\nref:\n%s\nstreamed:\n%s",
				doc, width, strings.Join(ref, "\n"), strings.Join(parts, "\n"))
		}
		boxed := streamWith(t, doc, width, chunks, false, false, &vt{t: t, width: width})
		above := boxed
		for len(above) > 0 && strings.HasPrefix(above[len(above)-1], "▌") {
			above = above[:len(above)-1]
		}
		if len(above) == len(boxed) || !strings.Contains(strings.Join(boxed[len(above):], ""), "typing while it") ||
			strings.TrimRight(strings.Join(above, "\n"), "\n") != strings.TrimRight(strings.Join(ref, "\n"), "\n") {
			t.Fatalf("doc %q width %d chunks %v: with the input box open:\n%s\nref:\n%s", doc, width, chunks,
				strings.Join(boxed, "\n"), strings.Join(ref, "\n"))
		}
	}
}

func TestStreamedDocument(t *testing.T) {
	doc := "## Result\n\nThe **fix** is in `main.go`:\n\n| File | Change |\n|---|---|\n| main.go | added `x` |\n\n- done\n- next: [docs](https://ex.com/d)\n\n```sh\ngo test\n```\nend"
	got := strings.Join(streamScreen(t, doc, 50, []int{3}), "\n")
	want := `Result

The fix is in main.go:

┌─────────┬─────────┐
│ File    │ Change  │
├─────────┼─────────┤
│ main.go │ added x │
└─────────┴─────────┘

• done
• next: docs (https://ex.com/d)

  sh
  go test
end`
	if got != want {
		t.Errorf("screen:\n%s\nwant:\n%s", got, want)
	}
}

func TestHugeLineFallsBackToPlain(t *testing.T) {
	long := strings.Repeat("word **x** ", mdLineMax/10+100)
	got := strings.Join(streamScreenWrap(t, "before\n"+long+"\nafter **b**\n", 80, []int{4096}, true), "")
	if !strings.Contains(got, "before") || !strings.Contains(got, "word **x** word") || !strings.Contains(got, "after b") {
		t.Errorf("huge line: lost text or wrong fallback (%d chars on screen)", len(got))
	}
	_ = fmt.Sprint
}

// A typical reply (~60 lines with lists, a table, code and inline styles), streamed in 6-byte
// chunks to /dev/null, vs the same text printed raw.
var benchDoc = strings.Repeat("## Section\n\nSome **bold** text with `code`, *italics* and a [link](https://example.com).\n\n- first item with a few words\n- second item, a bit longer, so that it wraps on narrow terminals\n\n| Name | Value |\n|---|---|\n| alpha | 1 |\n| beta | `two` |\n\n```go\nfunc main() {\n    fmt.Println(\"hi\")\n}\n```\n", 4)

func benchStream(b *testing.B, md bool) {
	devnull, _ := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	stdout := os.Stdout
	os.Stdout = devnull
	defer func() { os.Stdout = stdout }()
	resetLive()
	live.width, live.height = 100, 40
	defer resetLive()
	u := &UI{color: true, markdown: md}
	b.ReportAllocs()
	b.SetBytes(int64(len(benchDoc)))
	for i := 0; i < b.N; i++ {
		u.BeginAssistant()
		for j := 0; j < len(benchDoc); j += 6 {
			u.Text(benchDoc[j:min(j+6, len(benchDoc))])
		}
		u.EndAssistant()
	}
}

func BenchmarkStreamMarkdown(b *testing.B) { benchStream(b, true) }
func BenchmarkStreamRaw(b *testing.B)      { benchStream(b, false) }

// A line just under the cap with thousands of words renders (wrapped), twice in a row.
func TestLongLineManyWords(t *testing.T) {
	line := strings.Repeat("a **b** ", (mdLineMax-100)/8)
	doc := line + "\n" + line + "\nend\n"
	got := streamScreen(t, doc, 80, []int{1000})
	if len(got) < 100 || got[len(got)-1] != "end" || strings.Contains(strings.Join(got, ""), "**") {
		t.Errorf("long line: %d rows, last %q", len(got), got[len(got)-1])
	}
}

// Pathological input stays cheap: a table of thousands of tiny rows, and lines built to make
// the inline parser rescan (unclosed emphasis, code and link openers).
func TestPathologicalInput(t *testing.T) {
	doc := "|a|b|\n|-|-|\n" + strings.Repeat("|1|2|\n", 20000) + "end\n"
	got := streamScreenWrap(t, doc, 80, []int{4096}, true)
	if got[len(got)-1] != "end" || len(got) < 20000 {
		t.Errorf("big table: %d rows on screen, last %q", len(got), got[len(got)-1])
	}
	if strings.Count(strings.Join(got, ""), "1") != 20000 {
		t.Errorf("big table lost rows")
	}
	got = nil
	// The renderer's own memory for it (output to /dev/null, so nothing else is counted): the
	// peak heap while it streams, sampled after every chunk, and what it keeps afterwards.
	devnull, _ := os.OpenFile(os.DevNull, os.O_WRONLY, 0)
	stdout := os.Stdout
	os.Stdout = devnull
	resetLive()
	live.width, live.height = 80, 40
	u := &UI{color: true, markdown: true}
	var ms runtime.MemStats
	runtime.GC()
	runtime.ReadMemStats(&ms)
	base, peak := ms.HeapAlloc, uint64(0)
	u.BeginAssistant()
	for i := 0; i < len(doc); i += 512 {
		u.Text(doc[i:min(i+512, len(doc))])
		runtime.ReadMemStats(&ms)
		peak = max(peak, ms.HeapAlloc)
	}
	u.EndAssistant()
	runtime.GC()
	runtime.ReadMemStats(&ms)
	os.Stdout = stdout
	devnull.Close()
	resetLive()
	kept := int64(ms.HeapAlloc) - int64(base)
	t.Logf("140 KB table of 20000 rows: peak heap +%d KB while streaming, %d KB kept afterwards", (int64(peak)-int64(base))>>10, kept>>10)
	if int64(peak)-int64(base) > 2<<20 {
		t.Errorf("big table: peak heap +%d KB, want under 2 MB", (int64(peak)-int64(base))>>10)
	}
	if kept > 256<<10 {
		t.Errorf("big table: %d KB kept after the reply", kept>>10)
	}
	m := &mdStream{}
	for _, unit := range []string{"*a ", "[", "`a ``b ", "**x ", "_a ", "<https://x "} {
		line := strings.Repeat(unit, (mdLineMax-10)/len(unit))
		start := time.Now()
		m.out = m.appendLine(m.out[:0], line, 100)
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%q x%d took %v", unit, len(line)/len(unit), d)
		}
	}
	doc = "| a |\n|---|\n| 1 |\n" + strings.Repeat(" ", mdLineMax+50) + "x\nlast\n"
	got = streamScreenWrap(t, doc, 60, []int{1000}, true)
	if strings.Join(got[:5], "|") != "┌───┐|│ a │|├───┤|│ 1 │|└───┘" || got[len(got)-1] != "last" {
		t.Errorf("table then a huge blank-led line: order wrong: %q ... %q", got[:5], got[len(got)-1])
	}
}

func TestNoHyperlinkCodes(t *testing.T) {
	runs := parseInline(nil, "[site](https://ex.com/a)", 0, "")
	if out := string(appendRuns(nil, runs)); !strings.Contains(out, "\x1b]8;;https://ex.com/a\x07") {
		t.Errorf("links should carry OSC 8 codes: %q", out)
	}
	noHyperlinks = true
	defer func() { noHyperlinks = false }()
	if out := string(appendRuns(nil, runs)); strings.Contains(out, "\x1b]") || !strings.Contains(out, "site") {
		t.Errorf("no OSC codes expected: %q", out)
	}
}
