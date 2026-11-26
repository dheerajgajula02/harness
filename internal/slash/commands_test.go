package slash

import (
	"strings"
	"testing"
)

func names(ms []Match) []string {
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
	buf := make([]Match, 0, MaxMatches)
	for _, c := range cases {
		got := names(Search(c.q, buf))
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
	if got := Search("", buf); len(got) != len(commandSpecs) {
		t.Errorf("empty query should list every command, got %d", len(got))
	}
	if got := Search("zzzx", buf); len(got) != 0 {
		t.Errorf("nonsense matched %v", names(got))
	}
}

func TestSearchNoAllocs(t *testing.T) {
	buf := make([]Match, 0, MaxMatches)
	for _, q := range []string{"", "e", "var", "cfg", "zzz"} {
		if n := testing.AllocsPerRun(100, func() { Search(q, buf) }); n != 0 {
			t.Errorf("Search(%q) allocates %v times", q, n)
		}
	}
}

func BenchmarkSearch(b *testing.B) {
	buf := make([]Match, 0, MaxMatches)
	for i := 0; i < b.N; i++ {
		Search("cfg", buf)
	}
}

func TestResolveCommand(t *testing.T) {
	for in, want := range map[string]string{"effort": "effort", "variant": "effort", "VARIANT": "effort",
		"resume": "sessions", "quit": "exit", "settings": "config", "nope": ""} {
		if got := Resolve(in); got != want {
			t.Errorf("Resolve(%q) = %q, want %q", in, got, want)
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
