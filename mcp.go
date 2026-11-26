package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// MCP tools over stdio or HTTP (mcp_http.go), in the mcp.json format jcode and Claude Code use:
//   ~/.config/harness/mcp.json  {"mcpServers": {"name": {"command": "...", "args": [...], "env": {...}}}}
//                               {"mcpServers": {"name": {"url": "https://...", "headers": {...}}}}
// MCP servers are separate programs (often 20-50 MB each), so none run unless needed:
//   - Tool lists are cached in ~/.cache/harness/mcp/<name>.json, keyed by a hash of the server
//     config. A server is started only to discover tools when that cache is missing or stale,
//     then stopped again.
//   - A server starts on the first call to one of its tools and stops after idle_secs (default 60)
//     without calls, on Ctrl-C during a call, and when harness exits (Pdeathsig covers crashes).
// A project's own .mcp.json is deliberately not read: it would let a cloned repo start programs.

const (
	mcpProtocol    = "2025-06-18"
	mcpMsgMax      = 8 << 20
	mcpDescMax     = 1024
	mcpDefaultIdle = 60
	mcpDefaultTime = 30
)

type mcpServerConf struct {
	Command     string            `json:"command,omitempty"`
	Args        []string          `json:"args,omitempty"`
	Env         map[string]string `json:"env,omitempty"`
	Type        string            `json:"type,omitempty"`    // "http" for url servers; informational
	URL         string            `json:"url,omitempty"`     // a remote server (Streamable HTTP) instead of a command
	Headers     map[string]string `json:"headers,omitempty"` // sent with every request to url, e.g. Authorization
	TimeoutSecs int               `json:"timeout_secs,omitempty"`
	IdleSecs    int               `json:"idle_secs,omitempty"`
	Disabled    bool              `json:"disabled,omitempty"`
}

type mcpFile struct {
	MCPServers map[string]mcpServerConf `json:"mcpServers"`
	Servers    map[string]mcpServerConf `json:"servers,omitempty"` // jcode's older key
}

type mcpTool struct {
	Name        string          `json:"name"`
	Description string          `json:"description,omitempty"`
	InputSchema json.RawMessage `json:"inputSchema,omitempty"`
}

type mcpServer struct {
	name  string
	conf  mcpServerConf
	tools []mcpTool
	err   string // discovery problem shown by /tools

	mu      sync.Mutex // one request at a time; guards the fields below
	cmd     *exec.Cmd
	in      io.WriteCloser
	wmu     sync.Mutex // writes from the caller and from the reader (replies to server requests)
	resp    chan rpcMsg
	nextID  int
	stderr  *headTail
	idle    *time.Timer
	started time.Time

	// url servers: no process; "running" means a session is open (up)
	up      bool
	session string // Mcp-Session-Id from the server, if it uses sessions
	proto   string // protocol version agreed at initialize
}

type rpcMsg struct {
	ID     *json.RawMessage `json:"id,omitempty"`
	Method string           `json:"method,omitempty"`
	Result json.RawMessage  `json:"result,omitempty"`
	Error  *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
}

// mcpToolRef maps an exposed tool name (mcp__server__tool) to its server and original name.
type mcpToolRef struct {
	server  *mcpServer
	exposed string
	tool    string
	schema  json.RawMessage
}

var (
	mcpServers []*mcpServer
	mcpTools   []mcpToolRef
)

func mcpConfigPath(cfg *Config) string { return filepath.Join(cfg.ConfigDir, "mcp.json") }

func mcpCacheDir() string {
	d := os.Getenv("XDG_CACHE_HOME")
	if d == "" {
		home, _ := os.UserHomeDir()
		d = filepath.Join(home, ".cache")
	}
	return filepath.Join(d, "harness", "mcp")
}

func readMCPFile(cfg *Config) (mcpFile, error) {
	f := mcpFile{MCPServers: map[string]mcpServerConf{}}
	b, err := os.ReadFile(mcpConfigPath(cfg))
	if err != nil {
		if os.IsNotExist(err) {
			return f, nil
		}
		return f, err
	}
	if err := json.Unmarshal(b, &f); err != nil {
		return f, fmt.Errorf("%s: %w", mcpConfigPath(cfg), err)
	}
	if f.MCPServers == nil {
		f.MCPServers = map[string]mcpServerConf{}
	}
	for k, v := range f.Servers {
		if _, ok := f.MCPServers[k]; !ok {
			f.MCPServers[k] = v
		}
	}
	f.Servers = nil
	return f, nil
}

func writeMCPFile(cfg *Config, f mcpFile) error {
	if err := os.MkdirAll(cfg.ConfigDir, 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(f, "", "  ")
	if err != nil {
		return err
	}
	tmp := mcpConfigPath(cfg) + ".tmp"
	if err := os.WriteFile(tmp, append(b, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, mcpConfigPath(cfg))
}

func confHash(c mcpServerConf) string {
	var v any = struct {
		C string
		A []string
		E map[string]string
	}{c.Command, c.Args, c.Env}
	if c.URL != "" {
		v = struct {
			U string
			H map[string]string
		}{c.URL, c.Headers}
	}
	b, _ := json.Marshal(v)
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:8])
}

// A server's cache is two files. <name>.json: the config hash, tool names with short
// descriptions (for /tools) and Ends. <name>.schemas: the tools' function schemas exactly as
// requests send them, back to back; tool i's ends at Ends[i]. Loading reads the schemas as one
// block without parsing them: parsing 59 tools' JSON at every start left ~1 MB of garbage and
// runtime metadata behind for good. An older cache (full tools, no Ends) is converted once.
type mcpCache struct {
	Hash  string    `json:"hash"`
	Tools []mcpTool `json:"tools"`
	Ends  []int     `json:"ends,omitempty"`
}

// loadMCP reads the config and cached tool lists; servers are started only to fill a missing cache.
// refresh names one server to re-discover anyway ("*" = all, "" = none).
func loadMCP(cfg *Config, ui *UI, refresh string) {
	f, err := readMCPFile(cfg)
	if err != nil {
		ui.Warn("mcp: " + err.Error())
		return
	}
	names := make([]string, 0, len(f.MCPServers))
	for n := range f.MCPServers {
		names = append(names, n)
	}
	sort.Strings(names)
	mcpServers, mcpTools = mcpServers[:0], mcpTools[:0]
	parsed := false // whether full tool lists were parsed (garbage to hand back)
	for _, n := range names {
		c := f.MCPServers[n]
		if c.Disabled || c.Command == "" && c.URL == "" {
			continue
		}
		s := &mcpServer{name: n, conf: c}
		mcpServers = append(mcpServers, s)
		base := filepath.Join(mcpCacheDir(), sanitizeName(n))
		var cache mcpCache
		cached := false
		if refresh != "*" && refresh != n {
			b, err := os.ReadFile(base + ".json")
			cached = err == nil && json.Unmarshal(b, &cache) == nil && cache.Hash == confHash(c)
		}
		var buf []byte
		if cached && len(cache.Ends) == len(cache.Tools) {
			if buf = readSchemas(base+".schemas", cache.Ends); buf == nil && len(cache.Tools) > 0 {
				cached = false // the schemas file is missing or damaged: discover again
			}
		} else if cached && len(cache.Ends) > 0 {
			cached = false
		}
		tools := cache.Tools
		if !cached {
			ui.Info("mcp: discovering tools of " + n + " (cached afterwards)")
			if tools, err = s.discover(); err != nil {
				s.err = err.Error()
				ui.Warn("mcp " + n + ": " + s.err)
				continue
			}
		}
		if !cached || len(cache.Ends) != len(tools) { // new list, or an older cache: build and save
			parsed = true
			var ends []int
			buf, ends = buildSchemas(n, tools)
			os.MkdirAll(mcpCacheDir(), 0o755)
			if os.WriteFile(base+".schemas", buf, 0o644) == nil {
				if b, err := json.Marshal(mcpCache{confHash(c), tools, ends}); err == nil {
					os.WriteFile(base+".json", b, 0o644)
				}
			}
			cache.Ends = ends
		}
		s.tools = tools
		start := 0
		for i := range tools {
			end := cache.Ends[i]
			mcpTools = append(mcpTools, mcpToolRef{s, mcpExposedName(n, tools[i].Name), tools[i].Name, buf[start:end:end]})
			start = end
		}
	}
	if parsed {
		// Parsing full tool lists leaves several times their size in garbage, which the runtime
		// would keep for good. Hand it back once, now.
		debug.FreeOSMemory()
	}
}

// buildSchemas makes server n's request schemas, back to back in one exact-size buffer, and
// shortens the tools to what /tools shows (name and a 70-character description).
func buildSchemas(n string, tools []mcpTool) ([]byte, []int) {
	var arena []byte
	ends := make([]int, len(tools))
	for i := range tools {
		t := &tools[i]
		arena = appendToolSchema(arena, mcpExposedName(n, t.Name), truncate(t.Description, mcpDescMax), compactSchema(t.InputSchema))
		ends[i] = len(arena)
		t.Description, t.InputSchema = truncate(t.Description, 70), nil
	}
	return append([]byte(nil), arena...), ends
}

// readSchemas reads a schemas file and checks it against ends: every schema must be a JSON
// object, as a damaged one would make every request fail.
func readSchemas(path string, ends []int) []byte {
	b, err := os.ReadFile(path)
	if err != nil || len(ends) == 0 || ends[len(ends)-1] != len(b) {
		return nil
	}
	start := 0
	for _, end := range ends {
		if end <= start || end > len(b) || b[start] != '{' || !json.Valid(b[start:end]) {
			return nil
		}
		start = end
	}
	return b
}

// compactSchema returns a server's input schema as compact JSON (servers often indent it,
// which would cost tokens in every request), or an empty object schema if it's missing or bad.
func compactSchema(raw json.RawMessage) string {
	var b bytes.Buffer
	if len(raw) == 0 || json.Compact(&b, raw) != nil || b.Len() == 0 || b.Bytes()[0] != '{' {
		return `{"type":"object","properties":{}}`
	}
	return b.String()
}

func sanitizeName(s string) string {
	b := []byte(s)
	for i, c := range b {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			b[i] = '_'
		}
	}
	return string(b)
}

func mcpExposedName(server, tool string) string {
	n := "mcp__" + sanitizeName(server) + "__" + sanitizeName(tool)
	if len(n) > 64 {
		n = n[:64]
	}
	return n
}

func (s *mcpServer) discover() ([]mcpTool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	defer s.stopLocked()
	ctx, cancel := context.WithTimeout(context.Background(), s.timeout())
	defer cancel()
	if err := s.startLocked(ctx); err != nil {
		return nil, err
	}
	var tools []mcpTool
	cursor := ""
	for page := 0; page < 20; page++ {
		params := map[string]any{}
		if cursor != "" {
			params["cursor"] = cursor
		}
		raw, err := s.requestLocked(ctx, "tools/list", params)
		if err != nil {
			return nil, err
		}
		var r struct {
			Tools      []mcpTool `json:"tools"`
			NextCursor string    `json:"nextCursor"`
		}
		if err := json.Unmarshal(raw, &r); err != nil {
			return nil, err
		}
		tools = append(tools, r.Tools...)
		if cursor = r.NextCursor; cursor == "" {
			break
		}
	}
	return tools, nil
}

func (s *mcpServer) timeout() time.Duration {
	if s.conf.TimeoutSecs > 0 {
		return time.Duration(s.conf.TimeoutSecs) * time.Second
	}
	return mcpDefaultTime * time.Second
}

func (s *mcpServer) idleAfter() time.Duration {
	if s.conf.IdleSecs > 0 {
		return time.Duration(s.conf.IdleSecs) * time.Second
	}
	return mcpDefaultIdle * time.Second
}

func (s *mcpServer) pid() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.cmd == nil {
		return 0
	}
	return s.cmd.Process.Pid
}

func (s *mcpServer) running() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.liveLocked()
}

func (s *mcpServer) liveLocked() bool { return s.cmd != nil || s.up }

func (s *mcpServer) remote() bool { return s.conf.URL != "" }

func (s *mcpServer) startLocked(ctx context.Context) error {
	if s.remote() {
		return s.httpStartLocked(ctx)
	}
	cmd := exec.Command(s.conf.Command, s.conf.Args...)
	cmd.Env = os.Environ()
	for k, v := range s.conf.Env {
		cmd.Env = append(cmd.Env, k+"="+v)
	}
	// Own session: no controlling terminal to prompt on or take keys from (see runBash).
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Pdeathsig: syscall.SIGKILL}
	s.stderr = &headTail{limit: 4 << 10}
	cmd.Stderr = s.stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start %s: %w", s.conf.Command, err)
	}
	s.cmd, s.in, s.started = cmd, in, time.Now()
	s.resp = make(chan rpcMsg, 1)
	go s.readLoop(bufio.NewReaderSize(out, 16<<10), s.resp, in)
	_, err = s.requestLocked(ctx, "initialize", map[string]any{
		"protocolVersion": mcpProtocol,
		"capabilities":    map[string]any{},
		"clientInfo":      map[string]string{"name": "harness", "version": version},
	})
	if err != nil {
		s.stopLocked()
		return fmt.Errorf("initialize: %w", err)
	}
	return s.writeLocked(map[string]any{"jsonrpc": "2.0", "method": "notifications/initialized"})
}

// readLoop delivers responses to resp and refuses requests from the server (sampling, roots...).
func (s *mcpServer) readLoop(r *bufio.Reader, resp chan<- rpcMsg, in io.Writer) {
	defer close(resp)
	for {
		line, err := readLimitedLine(r, mcpMsgMax)
		if err != nil {
			return
		}
		var m rpcMsg
		if json.Unmarshal(line, &m) != nil {
			continue
		}
		switch {
		case m.Method != "" && m.ID != nil: // server -> client request: not supported
			s.wmu.Lock()
			b, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID,
				"error": map[string]any{"code": -32601, "message": "not supported by harness"}})
			in.Write(append(b, '\n'))
			s.wmu.Unlock()
		case m.Method != "": // notification
		default:
			resp <- m
		}
	}
}

// readLimitedLine reads one newline-terminated message, discarding (not buffering) oversized ones.
func readLimitedLine(r *bufio.Reader, limit int) ([]byte, error) {
	var buf []byte
	for {
		chunk, err := r.ReadSlice('\n')
		if len(buf)+len(chunk) <= limit {
			buf = append(buf, chunk...)
		} else {
			buf = buf[:0]
			limit = -1 // too big: drop the rest of this line
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return nil, err
		}
		if limit < 0 {
			return []byte("{}"), nil
		}
		return buf, nil
	}
}

func (s *mcpServer) writeLocked(v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_, err = s.in.Write(append(b, '\n'))
	return err
}

func (s *mcpServer) requestLocked(ctx context.Context, method string, params any) (json.RawMessage, error) {
	if s.remote() {
		return s.httpRequestLocked(ctx, method, params)
	}
	s.nextID++
	id := s.nextID
	if err := s.writeLocked(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}); err != nil {
		return nil, s.died(err)
	}
	timer := time.NewTimer(s.timeout())
	defer timer.Stop()
	for {
		select {
		case m, ok := <-s.resp:
			if !ok {
				return nil, s.died(errors.New("server exited"))
			}
			var got int
			if m.ID == nil || json.Unmarshal(*m.ID, &got) != nil || got != id {
				continue // stale response from an abandoned request
			}
			if m.Error != nil {
				return nil, fmt.Errorf("%s: %s", method, m.Error.Message)
			}
			return m.Result, nil
		case <-timer.C:
			s.stopLocked()
			return nil, fmt.Errorf("%s timed out after %s", method, s.timeout())
		case <-ctx.Done():
			s.stopLocked()
			return nil, ctx.Err()
		}
	}
}

func (s *mcpServer) died(err error) error {
	s.stopLocked() // waits for the process, so stderr is complete and no longer written
	msg := strings.TrimSpace(s.stderr.String())
	if msg != "" {
		return fmt.Errorf("%v; stderr: %s", err, truncate(msg, 500))
	}
	return err
}

func (s *mcpServer) stopLocked() {
	if s.idle != nil {
		s.idle.Stop()
		s.idle = nil
	}
	if s.up {
		s.httpCloseLocked(true)
	}
	if s.cmd == nil {
		return
	}
	s.in.Close()
	syscall.Kill(-s.cmd.Process.Pid, syscall.SIGKILL)
	s.cmd.Wait()
	s.cmd = nil
}

func (s *mcpServer) stop() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopLocked()
}

func stopAllMCP() {
	for _, s := range mcpServers {
		s.stop()
	}
}

// call runs one tool, starting the server if needed and scheduling its idle shutdown.
func (s *mcpServer) call(ctx context.Context, tool string, args json.RawMessage) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.liveLocked() {
		sctx, cancel := context.WithTimeout(ctx, s.timeout())
		err := s.startLocked(sctx)
		cancel()
		if err != nil {
			return "", err
		}
	}
	if len(args) == 0 {
		args = json.RawMessage("{}")
	}
	raw, err := s.requestLocked(ctx, "tools/call", map[string]any{"name": tool, "arguments": args})
	if s.liveLocked() {
		if s.idle != nil {
			s.idle.Stop()
		}
		s.idle = time.AfterFunc(s.idleAfter(), s.stop)
	}
	if err != nil {
		return "", err
	}
	var r struct {
		Content []struct {
			Type     string `json:"type"`
			Text     string `json:"text"`
			Resource *struct {
				Text string `json:"text"`
			} `json:"resource"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return "", err
	}
	out := &headTail{limit: maxToolOutput}
	for i, c := range r.Content {
		if i > 0 {
			out.Write([]byte("\n"))
		}
		switch {
		case c.Type == "text":
			out.Write([]byte(c.Text))
		case c.Resource != nil:
			out.Write([]byte(c.Resource.Text))
		default:
			fmt.Fprintf(out, "[%s content omitted]", c.Type)
		}
	}
	if r.IsError {
		return out.String(), errors.New("tool reported an error")
	}
	if res := out.String(); res != "" {
		return res, nil
	}
	return "(no output)", nil
}

func findMCPTool(exposed string) *mcpToolRef {
	if !strings.HasPrefix(exposed, "mcp__") {
		return nil
	}
	for i := range mcpTools {
		if mcpTools[i].exposed == exposed {
			return &mcpTools[i]
		}
	}
	return nil
}

// showTools is /tools: built-in tools, skills, and MCP servers with their state.
func (a *Agent) showTools() {
	var b strings.Builder
	b.WriteString("built-in: ")
	for i, t := range tools {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(t.Name)
	}
	if searxURL != "" {
		fmt.Fprintf(&b, "\nwebsearch: SearXNG at %s", searxURL)
	} else {
		b.WriteString("\nwebsearch: off (set searxng_url in " + settingsPath(a.cfg) + ")")
	}
	fmt.Fprintf(&b, "\nskills: %d (/skills)\n", len(skills))
	if len(mcpServers) == 0 {
		fmt.Fprintf(&b, "mcp: none (add with: harness mcp add <name> -- <command> [args], or <name> <url>)")
	}
	for _, s := range mcpServers {
		state := "stopped (starts on first use)"
		switch {
		case s.remote() && s.running():
			state = fmt.Sprintf("%s, connected, disconnects after %s idle", s.conf.URL, s.idleAfter())
		case s.remote():
			state = s.conf.URL + ", connects on first use"
		case s.running():
			state = fmt.Sprintf("running, stops after %s idle", s.idleAfter())
		}
		if s.err != "" {
			state = "error: " + s.err
		}
		fmt.Fprintf(&b, "mcp %s: %d tools, %s\n", s.name, len(s.tools), state)
		for _, t := range s.tools {
			fmt.Fprintf(&b, "  %s  %s\n", mcpExposedName(s.name, t.Name), t.Description) // cut to 70 at load
		}
	}
	fmt.Println(strings.TrimRight(b.String(), "\n"))
}

const mcpHelp = `usage:
  harness mcp add <name> [-e KEY=VALUE]... -- <command> [args...]
  harness mcp add <name> [-H 'Name: value']... <url>     a remote server (Streamable HTTP)
  harness mcp list
  harness mcp remove <name>
  harness mcp refresh [name]     re-discover tools (also happens automatically when a server's config changes)
config: ~/.config/harness/mcp.json ({"mcpServers": {...}}, same format as jcode and Claude Code)`

func runMCPCommand(cfg *Config, args []string) int {
	if len(args) == 0 {
		fmt.Println(mcpHelp)
		return 2
	}
	f, err := readMCPFile(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	switch args[0] {
	case "add":
		if len(args) < 3 {
			fmt.Println(mcpHelp)
			return 2
		}
		name, conf := args[1], mcpServerConf{Env: map[string]string{}, Headers: map[string]string{}}
		rest := args[2:]
		isURL := func(s string) bool { return strings.HasPrefix(s, "http://") || strings.HasPrefix(s, "https://") }
		for len(rest) > 0 && rest[0] != "--" && !isURL(rest[0]) {
			switch {
			case rest[0] == "-e" && len(rest) > 1:
				k, v, _ := strings.Cut(rest[1], "=")
				conf.Env[k] = v
			case rest[0] == "-H" && len(rest) > 1 && strings.Contains(rest[1], ":"):
				k, v, _ := strings.Cut(rest[1], ":")
				conf.Headers[strings.TrimSpace(k)] = strings.TrimSpace(v)
			default:
				fmt.Println(mcpHelp)
				return 2
			}
			rest = rest[2:]
		}
		switch {
		case len(rest) == 1 && isURL(rest[0]) && len(conf.Env) == 0:
			conf.URL, conf.Type = rest[0], "http"
		case len(rest) >= 2 && rest[0] == "--" && len(conf.Headers) == 0:
			conf.Command, conf.Args = rest[1], rest[2:]
		default:
			fmt.Println(mcpHelp)
			return 2
		}
		if len(conf.Env) == 0 {
			conf.Env = nil
		}
		if len(conf.Headers) == 0 {
			conf.Headers = nil
		}
		f.MCPServers[name] = conf
		if err := writeMCPFile(cfg, f); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		loadMCP(cfg, NewUI(), name)
		for _, s := range mcpServers {
			if s.name == name {
				if s.err != "" {
					fmt.Printf("saved %s, but it failed: %s\n", name, s.err)
					return 1
				}
				fmt.Printf("added %s: %d tools\n", name, len(s.tools))
			}
		}
	case "list", "ls":
		loadMCP(cfg, NewUI(), "")
		if len(mcpServers) == 0 {
			fmt.Println("no MCP servers")
		}
		for _, s := range mcpServers {
			status := fmt.Sprintf("%d tools", len(s.tools))
			if s.err != "" {
				status = "error: " + s.err
			}
			where := s.conf.Command + " " + strings.Join(s.conf.Args, " ")
			if s.remote() {
				where = s.conf.URL
			}
			fmt.Printf("%-16s %s  (%s)\n", s.name, status, strings.TrimSpace(where))
		}
	case "remove", "rm":
		if len(args) < 2 {
			fmt.Println(mcpHelp)
			return 2
		}
		if _, ok := f.MCPServers[args[1]]; !ok {
			fmt.Fprintln(os.Stderr, "no MCP server "+args[1])
			return 1
		}
		delete(f.MCPServers, args[1])
		if err := writeMCPFile(cfg, f); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		os.Remove(filepath.Join(mcpCacheDir(), sanitizeName(args[1])+".json"))
		os.Remove(filepath.Join(mcpCacheDir(), sanitizeName(args[1])+".schemas"))
		fmt.Println("removed", args[1])
	case "refresh":
		which := "*"
		if len(args) > 1 {
			which = args[1]
		}
		loadMCP(cfg, NewUI(), which)
		for _, s := range mcpServers {
			fmt.Printf("%-16s %d tools %s\n", s.name, len(s.tools), s.err)
		}
	default:
		fmt.Println(mcpHelp)
		return 2
	}
	return 0
}
