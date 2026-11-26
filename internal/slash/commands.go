package slash

import (
	"fmt"
	"strings"
)

// Slash commands: one table drives dispatch (aliases), /help and the live search menu.
// Every key is lowercase ASCII, so matching needs no allocation or Unicode folding.

type cmdSpec struct {
	name    string
	aliases []string
	args    string
	desc    string
}

var commandSpecs = []cmdSpec{
	{"help", []string{"commands", "?"}, "", "show commands"},
	{"model", []string{"switch", "use"}, "[name]", "switch model: picker, or a name / provider/model"},
	{"models", []string{"list-models"}, "", "pick a model from every saved provider"},
	{"effort", []string{"variant", "reasoning", "think", "thinking"}, "[level]", "reasoning effort for this model"},
	{"config", []string{"settings", "preferences", "options"}, "", "settings: default model, providers, effort, context limit"},
	{"compact", []string{"summarize", "compress", "condense"}, "", "summarize the conversation to free context (automatic near the limit)"},
	{"context", []string{"ctx", "tokens", "window"}, "", "show how much context is used and free, by part"},
	{"providers", []string{"provider", "auth", "login", "endpoints", "keys"}, "", "add, edit, use or remove model providers"},
	{"sessions", []string{"resume", "history", "open"}, "[id]", "pick a session in this directory and resume it"},
	{"new", []string{"clear", "reset"}, "", "start a new session"},
	{"skills", []string{"skill"}, "[name] [task]", "list skills, or run a task with one"},
	{"tools", []string{"mcp", "servers"}, "", "list tools, skills and MCP servers"},
	{"mem", []string{"memory", "stats", "usage"}, "", "show memory usage"},
	{"exit", []string{"quit", "q", "bye"}, "", "quit (also Ctrl-D)"},
}

// Resolve maps a typed word (without "/") to its canonical command name, or "".
func Resolve(word string) string {
	w := strings.ToLower(word)
	for _, c := range commandSpecs {
		if c.name == w {
			return c.name
		}
		for _, a := range c.aliases {
			if a == w {
				return c.name
			}
		}
	}
	return ""
}

// Match is one search hit: command index, matched alias (-1 = the name itself), score (lower = better).
type Match struct {
	cmd, alias, score int
}

const MaxMatches = 32 // kept in a fixed buffer; the menu shows menuRows at a time and scrolls

// matchScore ranks key against query q (both lowercase): exact < prefix < substring < subsequence.
// Returns -1 when q is not even a subsequence of key.
func matchScore(key, q string) int {
	switch {
	case q == "":
		return 100
	case key == q:
		return 0
	case strings.HasPrefix(key, q):
		return 10 + len(key) - len(q)
	}
	if i := strings.Index(key, q); i >= 0 {
		return 40 + i
	}
	j, gaps, last := 0, 0, -1
	for i := 0; i < len(key) && j < len(q); i++ {
		if key[i] == q[j] {
			if last >= 0 && i != last+1 {
				gaps++
			}
			last = i
			j++
		}
	}
	if j < len(q) {
		return -1
	}
	return 70 + 3*gaps + len(key) - len(q)
}

// Search fills out (reused, cap MaxMatches) with the best matches for q, best first.
// q must already be lowercase ASCII-folded by the caller. No allocation.
func Search(q string, out []Match) []Match {
	out = out[:0]
	for ci, c := range commandSpecs {
		best := Match{ci, -1, matchScore(c.name, q)}
		for ai, a := range c.aliases {
			// +1: on a tie the command's own name wins over an alias
			if s := matchScore(a, q); s >= 0 && (best.score < 0 || s+1 < best.score) {
				best = Match{ci, ai, s + 1}
			}
		}
		if best.score < 0 {
			continue
		}
		// insert keeping out sorted by score, then table order
		pos := len(out)
		for pos > 0 && out[pos-1].score > best.score {
			pos--
		}
		if pos >= MaxMatches {
			continue
		}
		if len(out) < MaxMatches {
			out = append(out, Match{})
		}
		copy(out[pos+1:], out[pos:len(out)-1])
		out[pos] = best
	}
	return out
}

// Name returns the canonical command name.
func (m Match) Name() string { return commandSpecs[m.cmd].name }

// Args returns the command's argument hint.
func (m Match) Args() string { return commandSpecs[m.cmd].args }

// Description returns the short help text.
func (m Match) Description() string { return commandSpecs[m.cmd].desc }

// Alias returns the matched alias, when there is one.
func (m Match) Alias() string {
	if m.alias < 0 {
		return ""
	}
	return commandSpecs[m.cmd].aliases[m.alias]
}

// Label formats the command and its arguments.
func (m Match) Label() string {
	c := commandSpecs[m.cmd]
	s := "/" + c.name
	if c.args != "" {
		s += " " + c.args
	}
	return s
}

func Help() string {
	var b strings.Builder
	b.WriteString("commands (type / to search; aliases in brackets):\n")
	for _, c := range commandSpecs {
		usage := "/" + c.name
		if c.args != "" {
			usage += " " + c.args
		}
		alias := ""
		if len(c.aliases) > 0 {
			alias = "  [/" + strings.Join(c.aliases, ", /") + "]"
		}
		fmt.Fprintf(&b, "  %-18s %s%s\n", usage, c.desc, alias)
	}
	b.WriteString("keys: Tab completes, up/down move in the menu or history, Ctrl-C clears the line or cancels a turn.\n")
	b.WriteString("End a line with \\ to continue on the next line; pasted text keeps its newlines.\n")
	b.WriteString("!cmd runs a shell command on your terminal (not sent to the model); ! alone opens a shell.")
	return b.String()
}
