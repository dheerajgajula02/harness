package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

// Hard caps keep tool output (and therefore memory and context) bounded.
const (
	maxToolOutput = 32 << 10 // bytes returned to the model per tool call
	maxLineLen    = 2000
	maxEditSize   = 8 << 20
	maxGrepFile   = 2 << 20
	maxResults    = 200
)

type Tool struct {
	Name   string
	Schema json.RawMessage
	Run    func(ctx context.Context, args json.RawMessage) (string, error)
}

func toolSchema(name, desc, params string) json.RawMessage {
	return appendToolSchema(nil, name, desc, params)
}

// appendToolSchema appends a tool's function schema; params must be valid compact JSON.
func appendToolSchema(dst []byte, name, desc, params string) []byte {
	dst = append(dst, `{"type":"function","function":{"name":"`...)
	dst = append(dst, name...)
	dst = append(dst, `","description":`...)
	dst = append(dst, strconvQuote(desc)...)
	dst = append(dst, `,"parameters":`...)
	dst = append(dst, params...)
	return append(dst, `}}`...)
}

func strconvQuote(s string) string { b, _ := json.Marshal(s); return string(b) }

var tools = []Tool{
	{"bash", toolSchema("bash", "Run a shell command with bash -c in the current directory. Output (stdout+stderr) is truncated to the first and last 16KB. Non-interactive only.",
		`{"type":"object","properties":{"command":{"type":"string"},"timeout":{"type":"integer","description":"seconds, default 120, max 600"}},"required":["command"]}`), runBash},
	{"read", toolSchema("read", "Read a text file with line numbers, or list a directory. Use offset/limit for large files.",
		`{"type":"object","properties":{"path":{"type":"string"},"offset":{"type":"integer","description":"1-based start line"},"limit":{"type":"integer","description":"max lines, default 2000"}},"required":["path"]}`), runRead},
	{"write", toolSchema("write", "Create or overwrite a file with the given content. Creates parent directories.",
		`{"type":"object","properties":{"path":{"type":"string"},"content":{"type":"string"}},"required":["path","content"]}`), runWrite},
	{"edit", toolSchema("edit", "Replace exact text in a file. old_string must match exactly once unless replace_all is true. Read the file first.",
		`{"type":"object","properties":{"path":{"type":"string"},"old_string":{"type":"string"},"new_string":{"type":"string"},"replace_all":{"type":"boolean"}},"required":["path","old_string","new_string"]}`), runEdit},
	{"grep", toolSchema("grep", "Search file contents with a regular expression (Go RE2 syntax). Skips .git, node_modules, binary and large files. Returns path:line: text.",
		`{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string","description":"directory or file, default ."},"include":{"type":"string","description":"filename glob, e.g. *.go"},"ignore_case":{"type":"boolean"}},"required":["pattern"]}`), runGrep},
	{"glob", toolSchema("glob", "Find files by glob pattern relative to path, e.g. **/*.go or src/*.ts. Supports **, *, ?, {a,b}.",
		`{"type":"object","properties":{"pattern":{"type":"string"},"path":{"type":"string","description":"default ."}},"required":["pattern"]}`), runGlob},
}

var allSchemas []json.RawMessage

// builtinNames are the built-in tools --tools can choose from.
var builtinNames = []string{"bash", "read", "write", "edit", "grep", "glob", "websearch"}

// toolFilter limits the built-in tools offered (--tools, --readonly); nil offers all.
var toolFilter map[string]bool

func builtinOn(name string) bool { return toolFilter == nil || toolFilter[name] }

// setToolFilter applies --tools (comma-separated, "" = all) and --readonly (only tools that
// can't change anything: read, grep, glob, websearch).
func setToolFilter(list string, readonly bool) error {
	if list == "" && !readonly {
		toolFilter = nil
		return nil
	}
	toolFilter = map[string]bool{}
	if list == "" {
		list = strings.Join(builtinNames, ",")
	}
	for _, n := range strings.Split(list, ",") {
		n = strings.TrimSpace(n)
		if n == "" {
			continue
		}
		if !slices.Contains(builtinNames, n) {
			return fmt.Errorf("unknown tool %q (built-in tools: %s)", n, strings.Join(builtinNames, ", "))
		}
		if readonly && (n == "bash" || n == "write" || n == "edit") {
			continue
		}
		toolFilter[n] = true
	}
	return nil
}

// toolsNote tells the model which tools a restricted run has (the base prompt names them all).
func toolsNote(readonly bool) string {
	if toolFilter == nil {
		return ""
	}
	var on []string
	for _, n := range builtinNames {
		if toolFilter[n] && (n != "websearch" || searxURL != "") {
			on = append(on, n)
		}
	}
	note := "\n\n## Tools in this run\nOnly these built-in tools are available: " + strings.Join(on, ", ") + "."
	if readonly {
		note += " This run is read-only: you can't change files or run commands, so don't plan to."
	}
	return note
}

// buildToolSchemas runs once after skills and MCP tool lists are loaded.
func buildToolSchemas() {
	allSchemas = allSchemas[:0]
	for _, t := range tools {
		if builtinOn(t.Name) {
			allSchemas = append(allSchemas, t.Schema)
		}
	}
	if len(skills) > 0 {
		allSchemas = append(allSchemas, skillToolSchema)
	}
	if searxURL != "" && builtinOn("websearch") {
		allSchemas = append(allSchemas, webSearchSchema)
	}
	for _, t := range mcpTools {
		allSchemas = append(allSchemas, t.schema)
	}
}

func toolSchemas() []json.RawMessage {
	if allSchemas == nil {
		buildToolSchemas()
	}
	return allSchemas
}

// runTool runs a tool call; isErr when the tool itself failed (a command's non-zero exit is not that).
func runTool(ctx context.Context, name string, args string) (out string, isErr bool) {
	if args == "" {
		args = "{}"
	}
	out, err := dispatchTool(ctx, name, json.RawMessage(args))
	if err != nil {
		if out != "" {
			return out + "\nerror: " + err.Error(), true
		}
		return "error: " + err.Error(), true
	}
	return out, false
}

func dispatchTool(ctx context.Context, name string, args json.RawMessage) (string, error) {
	if slices.Contains(builtinNames, name) && !builtinOn(name) {
		return "", fmt.Errorf("tool %s is not available in this run", name)
	}
	for _, t := range tools {
		if t.Name == name {
			return t.Run(ctx, args)
		}
	}
	if name == "skill" && len(skills) > 0 {
		return runSkillTool(args)
	}
	if name == "websearch" && searxURL != "" {
		return runWebSearch(ctx, args)
	}
	if ref := findMCPTool(name); ref != nil {
		return ref.server.call(ctx, ref.tool, args)
	}
	return "", fmt.Errorf("unknown tool %s", name)
}

// headTail keeps the first and last half of a stream and counts what it dropped.
type headTail struct {
	head, tail []byte
	limit      int
	dropped    int
}

func (h *headTail) Write(p []byte) (int, error) {
	n := len(p)
	half := h.limit / 2
	if room := half - len(h.head); room > 0 {
		k := min(room, len(p))
		h.head = append(h.head, p[:k]...)
		p = p[k:]
	}
	if len(p) > 0 {
		h.tail = append(h.tail, p...)
		if over := len(h.tail) - half; over > 0 {
			h.dropped += over
			h.tail = append(h.tail[:0], h.tail[over:]...)
		}
	}
	return n, nil
}

func (h *headTail) String() string {
	if h.dropped == 0 {
		return string(h.head) + string(h.tail)
	}
	return fmt.Sprintf("%s\n... [%d bytes truncated] ...\n%s", h.head, h.dropped, h.tail)
}

func runBash(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Command string `json:"command"`
		Timeout int    `json:"timeout"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", err
	}
	if a.Timeout <= 0 {
		a.Timeout = 120
	}
	a.Timeout = min(a.Timeout, 600)
	ctx, cancel := context.WithTimeout(ctx, time.Duration(a.Timeout)*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", a.Command)
	cmd.Stdin = nil
	// A new session has no controlling terminal: sudo, ssh, git and the like can't open /dev/tty to
	// ask for a password (they'd hang, and what the user types would land in harness's input box).
	// They fail at once instead. It is also its own process group, killed as one below.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = 2 * time.Second
	out := &headTail{limit: maxToolOutput}
	cmd.Stdout, cmd.Stderr = out, out
	err := cmd.Run()
	res := out.String()
	if ctx.Err() == context.DeadlineExceeded {
		return res, fmt.Errorf("timed out after %ds", a.Timeout)
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return noTerminalNote(res+fmt.Sprintf("\n[exit code %d]", ee.ExitCode()), a.Command), nil
	}
	if err != nil {
		return res, err
	}
	if res == "" {
		res = "(no output)"
	}
	return noTerminalNote(res, a.Command), nil
}

// noTerminalNote tells the model what to do when a command failed for lack of a terminal: the
// user can run it on their own terminal with "!command", where it can ask for a password.
func noTerminalNote(out, command string) string {
	if !wantsTerminal(out) {
		return out
	}
	if len(command) > 300 || strings.Contains(command, "\n") {
		command = "<the command>"
	}
	return out + noTerminalHead + command + "]"
}

const noTerminalHead = "\n[harness: this command needs a terminal (to ask for a password or other input) and tool " +
	"commands have none. Don't work around it. Tell the user to run it themselves by typing this at the " +
	"harness prompt: !"

// terminalHint returns the command to suggest to the user if out carries the no-terminal note.
func terminalHint(out string) (string, bool) {
	i := strings.LastIndex(out, noTerminalHead)
	if i < 0 || !strings.HasSuffix(out, "]") {
		return "", false
	}
	return out[i+len(noTerminalHead) : len(out)-1], true
}

// wantsTerminal reports output of a program that failed because it needed to prompt on a terminal.
func wantsTerminal(out string) bool {
	for _, s := range []string{"terminal is required", "no tty present", "a password is required",
		"can't open /dev/tty", "/dev/tty: No such device or address"} {
		if strings.Contains(out, s) {
			return true
		}
	}
	return false
}

func isBinary(f *os.File) bool {
	buf := make([]byte, 4096)
	n, _ := f.Read(buf)
	f.Seek(0, io.SeekStart)
	return bytes.IndexByte(buf[:n], 0) >= 0
}

func runRead(_ context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Path   string `json:"path"`
		Offset int    `json:"offset"`
		Limit  int    `json:"limit"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", err
	}
	f, err := os.Open(a.Path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return "", err
	}
	if st.IsDir() {
		ents, err := f.ReadDir(-1)
		if err != nil {
			return "", err
		}
		var b strings.Builder
		for i, e := range ents {
			if i >= 1000 || b.Len() > maxToolOutput {
				fmt.Fprintf(&b, "... %d more entries\n", len(ents)-i)
				break
			}
			b.WriteString(e.Name())
			if e.IsDir() {
				b.WriteByte('/')
			}
			b.WriteByte('\n')
		}
		return b.String(), nil
	}
	if isBinary(f) {
		return fmt.Sprintf("(binary file, %d bytes)", st.Size()), nil
	}
	if a.Offset < 1 {
		a.Offset = 1
	}
	if a.Limit <= 0 {
		a.Limit = 2000
	}
	var b strings.Builder
	rd := bufio.NewReaderSize(f, 32<<10)
	line, shown := 0, 0
	for {
		s, err := rd.ReadString('\n')
		if s == "" && err != nil {
			break
		}
		line++
		if line < a.Offset {
			continue
		}
		if shown >= a.Limit || b.Len() > maxToolOutput {
			fmt.Fprintf(&b, "... (truncated at line %d; use offset to read more)\n", line-1)
			break
		}
		s = strings.TrimRight(s, "\r\n")
		if len(s) > maxLineLen {
			s = s[:maxLineLen] + "..."
		}
		fmt.Fprintf(&b, "%d: %s\n", line, s)
		shown++
		if err != nil {
			break
		}
	}
	if line == 0 {
		return "(empty file)", nil
	}
	return b.String(), nil
}

func runWrite(_ context.Context, raw json.RawMessage) (string, error) {
	var a struct{ Path, Content string }
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", err
	}
	if err := os.MkdirAll(filepath.Dir(a.Path), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(a.Path, []byte(a.Content), 0o644); err != nil {
		return "", err
	}
	return fmt.Sprintf("wrote %d bytes to %s", len(a.Content), a.Path), nil
}

func runEdit(_ context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Path       string `json:"path"`
		Old        string `json:"old_string"`
		New        string `json:"new_string"`
		ReplaceAll bool   `json:"replace_all"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", err
	}
	if a.Old == "" {
		return "", errors.New("old_string is empty; use write to create files")
	}
	st, err := os.Stat(a.Path)
	if err != nil {
		return "", err
	}
	if st.Size() > maxEditSize {
		return "", fmt.Errorf("file too large to edit (%d bytes)", st.Size())
	}
	data, err := os.ReadFile(a.Path)
	if err != nil {
		return "", err
	}
	s := string(data)
	n := strings.Count(s, a.Old)
	switch {
	case n == 0:
		return "", errors.New("old_string not found")
	case n > 1 && !a.ReplaceAll:
		return "", fmt.Errorf("old_string found %d times; add context or set replace_all", n)
	}
	if !a.ReplaceAll {
		n = 1
	}
	s = strings.Replace(s, a.Old, a.New, n)
	if err := os.WriteFile(a.Path, []byte(s), st.Mode().Perm()); err != nil {
		return "", err
	}
	return fmt.Sprintf("edited %s (%d replacement(s))", a.Path, n), nil
}

var skipDirs = map[string]bool{".git": true, "node_modules": true, "target": true, "vendor": true,
	".venv": true, "venv": true, "__pycache__": true, ".cache": true, "dist": true, ".next": true}

// walkFiles visits regular files under root, skipping heavy or hidden directories.
func walkFiles(root string, fn func(path string, d fs.DirEntry) bool) error {
	return filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if d.IsDir() {
			if p != root && (skipDirs[d.Name()] || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		if !fn(p, d) {
			return filepath.SkipAll
		}
		return nil
	})
}

func runGrep(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct {
		Pattern    string `json:"pattern"`
		Path       string `json:"path"`
		Include    string `json:"include"`
		IgnoreCase bool   `json:"ignore_case"`
	}
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", err
	}
	if a.Path == "" {
		a.Path = "."
	}
	pat := a.Pattern
	if a.IgnoreCase {
		pat = "(?i)" + pat
	}
	re, err := regexp.Compile(pat)
	if err != nil {
		return "", err
	}
	var incl *regexp.Regexp
	if a.Include != "" {
		if incl, err = globToRegexp(a.Include); err != nil {
			return "", err
		}
	}
	var b strings.Builder
	count := 0
	buf := make([]byte, 64<<10)
	walkFiles(a.Path, func(p string, d fs.DirEntry) bool {
		if ctx.Err() != nil {
			return false
		}
		if incl != nil && !incl.MatchString(d.Name()) {
			return true
		}
		if info, err := d.Info(); err != nil || info.Size() > maxGrepFile {
			return true
		}
		f, err := os.Open(p)
		if err != nil {
			return true
		}
		defer f.Close()
		if isBinary(f) {
			return true
		}
		sc := bufio.NewScanner(f)
		sc.Buffer(buf, maxGrepFile)
		ln := 0
		for sc.Scan() {
			ln++
			line := sc.Bytes()
			if re.Match(line) {
				if len(line) > 300 {
					line = append(line[:300:300], "..."...)
				}
				fmt.Fprintf(&b, "%s:%d: %s\n", p, ln, line)
				if count++; count >= maxResults || b.Len() > maxToolOutput {
					return false
				}
			}
		}
		return true
	})
	if count == 0 {
		return "no matches", nil
	}
	if count >= maxResults || b.Len() > maxToolOutput {
		b.WriteString("... (results truncated; narrow the search)\n")
	}
	return b.String(), nil
}

func globToRegexp(g string) (*regexp.Regexp, error) {
	var b strings.Builder
	b.WriteString("^")
	inBrace := false
	for i := 0; i < len(g); i++ {
		c := g[i]
		switch {
		case c == '*' && i+1 < len(g) && g[i+1] == '*':
			i++
			if i+1 < len(g) && g[i+1] == '/' {
				i++
				b.WriteString("(?:.*/)?")
			} else {
				b.WriteString(".*")
			}
		case c == '*':
			b.WriteString("[^/]*")
		case c == '?':
			b.WriteString("[^/]")
		case c == '{':
			inBrace = true
			b.WriteString("(?:")
		case c == '}' && inBrace:
			inBrace = false
			b.WriteString(")")
		case c == ',' && inBrace:
			b.WriteString("|")
		default:
			b.WriteString(regexp.QuoteMeta(string(c)))
		}
	}
	b.WriteString("$")
	return regexp.Compile(b.String())
}

func runGlob(ctx context.Context, raw json.RawMessage) (string, error) {
	var a struct{ Pattern, Path string }
	if err := json.Unmarshal(raw, &a); err != nil {
		return "", err
	}
	if a.Path == "" {
		a.Path = "."
	}
	re, err := globToRegexp(a.Pattern)
	if err != nil {
		return "", err
	}
	var out []string
	truncated := false
	walkFiles(a.Path, func(p string, d fs.DirEntry) bool {
		if ctx.Err() != nil {
			return false
		}
		rel, _ := filepath.Rel(a.Path, p)
		if re.MatchString(filepath.ToSlash(rel)) {
			if len(out) >= maxResults {
				truncated = true
				return false
			}
			out = append(out, p)
		}
		return true
	})
	if len(out) == 0 {
		return "no files found", nil
	}
	sort.Strings(out)
	res := strings.Join(out, "\n")
	if truncated {
		res += "\n... (truncated; narrow the pattern)"
	}
	return res, nil
}
