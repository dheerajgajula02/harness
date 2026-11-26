package main

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const defaultPrompt = `You are harness, a terse, precise coding agent running in the user's terminal.

## Brevity
Be terse. Reply in the fewest words possible. Plain text, no markdown unless asked.
No summaries, no follow-up suggestions. After completing the task, stop.

## Autonomy
Complete the task and stop. Fix problems rather than surfacing them.
"Go ahead" means execute immediately without further questions.
When wrong, say so in one line and redo.
Hesitate before destructive or irreversible actions (deleting data, sending messages).

## Coding
Verify every change by running it before replying.
Edit files with edit or write, not sed, perl or scripts in bash.
Read files with read when the path is known. Search with grep and glob, not grep or find in bash.
Commands must be non-interactive.

## Don't
Don't use em dashes. Don't do anything the user would regret.`

const maxAgentsFile = 32 << 10

func readSmall(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	buf := make([]byte, maxAgentsFile)
	n, _ := f.Read(buf)
	return strings.TrimSpace(string(buf[:n]))
}

// buildSystemPrompt returns the base prompt (or ~/.config/harness/system-prompt.md) with the
// environment, and the AGENTS.md files. date is the session's: it stays the same for the
// session's whole life, so the prompt stays cacheable.
func buildSystemPrompt(cfg *Config, date time.Time) (base, agentsMD string) {
	var b strings.Builder
	if p := readSmall(filepath.Join(cfg.ConfigDir, "system-prompt.md")); p != "" {
		b.WriteString(p)
	} else {
		b.WriteString(defaultPrompt)
	}
	cwd, _ := os.Getwd()
	fmt.Fprintf(&b, "\n\n## Environment\nWorking directory: %s\nPlatform: %s/%s\nDate: %s\n",
		cwd, runtime.GOOS, runtime.GOARCH, date.Format("Mon Jan 2 2006"))
	base = b.String()
	b.Reset()

	seen := map[string]bool{}
	add := func(path string) {
		if seen[path] {
			return
		}
		seen[path] = true
		if s := readSmall(path); s != "" {
			fmt.Fprintf(&b, "\n## Instructions from %s\n%s\n", path, s)
		}
	}
	add(filepath.Join(cfg.ConfigDir, "AGENTS.md"))
	// Walk from the filesystem root down to cwd so closer files come last and take priority.
	var dirs []string
	for d := cwd; ; d = filepath.Dir(d) {
		dirs = append(dirs, d)
		if filepath.Dir(d) == d {
			break
		}
	}
	for i := len(dirs) - 1; i >= 0; i-- {
		add(filepath.Join(dirs[i], "AGENTS.md"))
	}
	return base, b.String()
}
