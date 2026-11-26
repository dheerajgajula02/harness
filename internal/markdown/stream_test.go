package markdown

import (
	"regexp"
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
	m := &Stream{}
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
	m := &Stream{table: strings.Split(doc, "\n")}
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

// Unclosed markup should remain cheap to parse at the line limit.
func TestPathologicalInline(t *testing.T) {
	m := &Stream{}
	for _, unit := range []string{"*a ", "[", "`a ``b ", "**x ", "_a ", "<https://x "} {
		line := strings.Repeat(unit, (LineLimit-10)/len(unit))
		start := time.Now()
		m.out = m.appendLine(m.out[:0], line, 100)
		if d := time.Since(start); d > 2*time.Second {
			t.Errorf("%q x%d took %v", unit, len(line)/len(unit), d)
		}
	}
}
