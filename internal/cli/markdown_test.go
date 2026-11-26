package cli

import (
	"fmt"
	"io"
	"math/rand"
	"os"
	"runtime"
	"strings"
	"testing"

	"harness/internal/markdown"
	"harness/internal/slash"
)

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
	u.md.SuppressPreview = noRaw
	if v != nil {
		e := &editor{ui: &UI{color: true}, out: v, prompt: "> ", matches: make([]slash.Match, 0, slash.MaxMatches),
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
	long := strings.Repeat("word **x** ", markdown.LineLimit/10+100)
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
	line := strings.Repeat("a **b** ", (markdown.LineLimit-100)/8)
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
	doc = "| a |\n|---|\n| 1 |\n" + strings.Repeat(" ", markdown.LineLimit+50) + "x\nlast\n"
	got = streamScreenWrap(t, doc, 60, []int{1000}, true)
	if strings.Join(got[:5], "|") != "┌───┐|│ a │|├───┤|│ 1 │|└───┘" || got[len(got)-1] != "last" {
		t.Errorf("table then a huge blank-led line: order wrong: %q ... %q", got[:5], got[len(got)-1])
	}
}
