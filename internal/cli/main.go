package cli

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"harness/internal/slash"
)

const version = "0.3.1"

// features lists what programs can rely on (harness version --json); Bottie checks it before
// using a flag.
var features = []string{"json", "json-reasoning", "stdin-prompt", "session-id", "cwd", "lock", "fork",
	"tools", "readonly", "no-mcp", "no-skills", "max-steps", "sessions-json",
	"cache-stable", "cache-markers", "input-jsonl", "events-v2", "sessions-v2", "auth-json", "effort", "compact"}

func runVersion(args []string) int {
	if len(args) == 1 && args[0] == "--json" || len(args) == 1 && args[0] == "-json" {
		path, _ := os.Executable()
		b, _ := json.Marshal(struct {
			Version  string   `json:"version"`
			Path     string   `json:"path"` // this binary, so a program sees which build it runs
			Features []string `json:"features"`
		}{version, path, features})
		os.Stdout.Write(append(b, '\n'))
		return 0
	}
	if len(args) > 0 {
		fmt.Fprintln(os.Stderr, "usage: harness version [--json]")
		return 1
	}
	fmt.Println("harness", version)
	return 0
}

// Run starts Harness with the current process arguments.
func Run() {
	tuneMemory()
	cfg := loadConfig()
	if len(os.Args) > 1 {
		switch os.Args[1] {
		case "auth":
			os.Exit(runAuth(&cfg, os.Args[2:]))
		case "models":
			os.Exit(runModels(&cfg, os.Args[2:]))
		case "mcp":
			os.Exit(runMCPCommand(&cfg, os.Args[2:]))
		case "skills":
			os.Exit(runSkillsCommand(&cfg, os.Args[2:]))
		case "sessions":
			os.Exit(runSessionsCommand(&cfg, os.Args[2:]))
		case "version":
			os.Exit(runVersion(os.Args[2:]))
		}
	}
	compactOnly := false // harness compact -s ID: /compact for a session that isn't running
	if len(os.Args) > 1 && os.Args[1] == "compact" {
		compactOnly = true
		os.Args = append(os.Args[:1:1], os.Args[2:]...)
	}
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "usage: harness [flags]\n       harness auth login|add|list|default|logout\n       harness models [--json]\n       harness mcp add|list|remove|refresh\n       harness skills [add <dir>]\n       harness sessions [--json] [show ID | rename ID TITLE]\n       harness compact -s ID [--json]\n       harness version [--json]\n\nflags:\n")
		flag.PrintDefaults()
	}
	model := flag.String("m", "", "model: name or provider/model")
	cont := flag.Bool("c", false, "continue the latest session in this directory")
	resume := flag.String("s", "", "resume session by id")
	prompt := flag.String("p", "", "run a single prompt non-interactively and exit (- reads it from stdin)")
	cwdFlag := flag.String("cwd", "", "folder to run in (default: the current one; with -s, the session's own)")
	sessionID := flag.String("session-id", "", "start a new session with this id (refused if it exists)")
	forkID := flag.String("fork", "", "copy session `ID` so far into a new session and continue there")
	title := flag.String("title", "", "the session's title (a new session's, or renames it)")
	toolsFlag := flag.String("tools", "", "offer only these built-in tools, comma-separated: "+strings.Join(builtinNames, ","))
	readonly := flag.Bool("readonly", false, "only tools that change nothing: read, grep, glob, websearch (no MCP)")
	noMCP := flag.Bool("no-mcp", false, "don't offer MCP tools in this run")
	noSkills := flag.Bool("no-skills", false, "don't offer skills in this run")
	maxRounds := flag.Int("max-steps", 0, "stop a turn after `N` tool rounds (done status step_limit)")
	effortFlag := flag.String("effort", "", "reasoning effort for this run (`LEVEL`, or default), not saved")
	memFlag := flag.Bool("mem", false, "print memory usage after every turn")
	jsonOut := flag.Bool("json", false, "with -p: JSON events on stdout, one per line, for programs (no terminal use)")
	jsonReasoning := flag.Bool("json-reasoning", false, "with --json: also emit reasoning deltas")
	input := flag.String("input", "", "with --json: jsonl reads user lines, cancel and compact from stdin (one process per session)")
	idleExit := flag.Duration("idle-exit", 0, "with --input jsonl: end after this long with no input (e.g. 30m; 0 never)")
	ver := flag.Bool("version", false, "print version")
	flag.Parse()
	if *ver {
		fmt.Println("harness", version)
		return
	}
	cwd, _ := os.Getwd()
	var ev *events
	sig := make(chan os.Signal, 1)
	if *jsonOut {
		ev = newEvents(os.Stdout)
		ev.reasoning = *jsonReasoning
		// From the start: a signal during startup still ends with "done". An SSH connection
		// dropping (SIGHUP) must not stop a run.
		signal.Ignore(syscall.SIGHUP)
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	}
	sid := "" // the session, once known (for fail)
	// fail reports an error before the run starts: in --json mode as start + done.
	fail := func(code int, msg, errCode string, pid int) {
		if ev == nil {
			fmt.Fprintln(os.Stderr, msg)
		} else {
			os.Stderr.WriteString("error: " + msg + "\n")
			ev.start(startInfo{sessionID: sid, cwd: cwd, model: cfg.modelRef()})
			ev.done(endInfo{sessionID: sid, status: "error", err: msg, errCode: errCode, pid: pid})
		}
		os.Exit(code)
	}
	usage := func(msg string) { fail(1, msg, "usage", 0) }
	jsonl := false
	switch *input {
	case "":
	case "jsonl":
		jsonl = true
	default:
		usage("--input: only jsonl")
	}
	switch {
	case jsonl && ev == nil:
		usage("--input jsonl needs --json")
	case compactOnly && *resume == "" && !*cont:
		usage("harness compact needs -s ID")
	case compactOnly && (*prompt != "" || jsonl):
		usage("harness compact runs no prompt")
	case ev != nil && *prompt == "" && !jsonl && !compactOnly:
		usage("--json needs -p (or --input jsonl)")
	case *idleExit < 0:
		usage("--idle-exit must be positive")
	}
	if *prompt == "-" { // the whole of stdin: no shell quoting or argument limits over SSH
		if jsonl {
			usage("-p - can't be used with --input jsonl (stdin carries the input lines)")
		}
		b, err := io.ReadAll(os.Stdin)
		if err != nil {
			usage("reading the prompt from stdin: " + err.Error())
		}
		if *prompt = string(b); strings.TrimSpace(*prompt) == "" {
			usage("empty prompt on stdin")
		}
	}
	if err := setToolFilter(*toolsFlag, *readonly); err != nil {
		usage("--tools: " + err.Error())
	}
	if *maxRounds < 0 {
		usage("--max-steps must be 1 or more")
	}
	if *model != "" {
		cfg.setModel(*model)
	}
	if cfg.APIKey == "" || cfg.BaseURL == "" || cfg.Model == "" {
		fail(2, "no provider configured. run: harness auth login", "no_provider", 0)
	}

	var ui *UI
	if ev != nil {
		ui = &UI{ev: ev} // the terminal is never touched: no colour, size or raw mode
	} else {
		ui = NewUI()
		ui.showThink = cfg.Settings.ShowThinking
		ui.markdown = !cfg.Settings.PlainText
	}

	switch {
	case btoi(*resume != "")+btoi(*cont)+btoi(*forkID != "") > 1:
		usage("-s, -c and --fork can't be used together")
	case *sessionID != "" && (*resume != "" || *cont):
		usage("--session-id names a new session; it can't be used with -s or -c")
	case *sessionID != "" && !validSessionID(*sessionID):
		usage("invalid session id (letters, digits, - _ . only)")
	}
	if *cwdFlag != "" {
		dir, err := filepath.Abs(*cwdFlag)
		if err == nil {
			err = os.Chdir(dir)
		}
		if err != nil {
			usage("--cwd: " + err.Error())
		}
		cwd = dir
	}
	inUse := func(err error) {
		var iu *inUseError
		if errors.As(err, &iu) {
			fail(3, "session in use", "session_in_use", iu.pid)
		}
		fail(1, err.Error(), "internal", 0)
	}
	var sess *Session
	var hist []Message
	id := *resume
	switch {
	case *cont:
		if list := listSessions(&cfg, cwd, 1); len(list) > 0 {
			id = list[0].ID
		}
	case *forkID != "":
		sid = *forkID
		forkCwd := ""
		if *cwdFlag != "" {
			forkCwd = cwd
		}
		nid, err := forkSession(&cfg, *forkID, *sessionID, forkCwd)
		if err != nil {
			fail(1, err.Error(), "session", 0)
		}
		id = nid
	}
	if compactOnly && id == "" {
		usage("no session to compact")
	}
	if id != "" {
		sid = id
		s, h, err := loadSession(&cfg, id)
		if err != nil {
			fail(1, err.Error(), "session", 0)
		}
		if err := s.Lock(); err != nil {
			inUse(err)
		}
		// -s works from anywhere: it runs in the session's folder unless --cwd says otherwise.
		if *cwdFlag == "" && s.Meta.Cwd != "" && s.Meta.Cwd != cwd {
			if err := os.Chdir(s.Meta.Cwd); err != nil {
				s.Release()
				fail(1, "the session's folder: "+err.Error(), "session", 0)
			}
			cwd = s.Meta.Cwd
		}
		if *title != "" {
			if err := setSessionTitle(&cfg, id, *title); err != nil {
				s.Release()
				fail(1, "--title: "+err.Error(), "internal", 0)
			}
		}
		sess, hist = s, h
	}
	resumed := sess != nil
	modelFrom := "default"
	if *model != "" {
		modelFrom = "flag"
	}
	if sess == nil {
		sess = newSession(&cfg, *sessionID)
		sid = sess.Meta.ID
		if err := sess.Lock(); err != nil {
			inUse(err)
		}
		if _, err := os.Stat(sess.path); err == nil {
			sess.Release()
			fail(1, "session "+sid+" already exists", "session", 0)
		}
		if t := strings.Join(strings.Fields(*title), " "); t != "" {
			sess.Meta.Title, sess.Meta.TitleSet = clipRunes(t, titleMax), true
		}
	} else if *model == "" {
		// The model the session last used (12a); switching breaks the provider's cache.
		if m := cmp.Or(sess.stat.Model, sess.Meta.Model); m != "" {
			cfg.setModel(m)
			modelFrom = "session"
		}
	}
	cfg.effortFlag = *effortFlag

	if !*noSkills {
		loadSkills(&cfg)
	}
	if !*noMCP && !*readonly { // MCP tools may change things; a read-only run can't vouch for them
		loadMCP(&cfg, ui, "")
	}
	setupWebSearch(&cfg, ui)
	buildToolSchemas()
	defer stopAllMCP()
	a := &Agent{cfg: &cfg, client: NewClient(&cfg), ui: ui, session: sess, history: hist, maxRounds: *maxRounds,
		readonly: *readonly}
	a.resumeState()
	a.buildSystem()
	defer func() { a.session.Release() }()
	prefix := a.prefixHashes()
	if ev != nil {
		ev.start(startInfo{sessionID: sess.Meta.ID, resumed: resumed, cwd: cwd, model: cfg.modelRef(),
			forkedFrom: sess.Meta.ForkedFrom, modelFrom: modelFrom, contextLimit: a.ctxLimit(),
			contextTokens: a.tokens(a.contextBytes()), prefixHash: prefixHash(prefix, cfg.modelRef())})
		if what := prefixChanges(sess.stat.Prefix, sess.stat.Model, prefix, cfg.modelRef()); len(what) > 0 {
			ui.WarnCode("what comes before the conversation changed since the last run ("+strings.Join(what, ", ")+
				"): the provider can't serve this turn from its cache", "prefix_changed", what)
		}
	}
	ui.Pruned(sess.pruned)

	// Ctrl-C (SIGINT while the terminal is in normal mode) cancels the current turn; otherwise it
	// exits. In the prompt editor Ctrl-C is a key and the editor does the same. With --json,
	// SIGINT and SIGTERM both cancel the run, which then ends with "done" (exit 130 or 143).
	if ev == nil {
		signal.Notify(sig, os.Interrupt, syscall.SIGTERM, syscall.SIGWINCH)
	}
	go func() {
		for s := range sig {
			code := 130
			if s == syscall.SIGTERM {
				code = 143
			}
			switch {
			case s == syscall.SIGWINCH:
				winched.Store(true)
				continue
			case ev != nil:
				cancelCode.CompareAndSwap(0, int32(code))
				if cancelTurn() {
					continue // the turn's runner writes "done"
				}
			case s == os.Interrupt && (shellRunning.Load() || cancelTurn()):
				continue // the !command gets Ctrl-C itself
			}
			a.session.Release()
			stopAllMCP()
			if ev != nil {
				ev.done(endInfo{sessionID: a.session.Meta.ID, status: "cancelled"})
			} else {
				fmt.Println()
			}
			os.Exit(code)
		}
	}()

	switch {
	case jsonl:
		code := a.runInputJSONL(*prompt, *idleExit)
		stopAllMCP()
		os.Exit(code)
	case compactOnly:
		code := a.runOnce(a.compactNow)
		stopAllMCP()
		os.Exit(code)
	case ev != nil:
		code := a.runOnce(func(ctx context.Context) error { return a.Turn(ctx, *prompt) })
		stopAllMCP()
		os.Exit(code)
	}
	if *prompt != "" {
		a.startTurn(*prompt, "", false, *memFlag)
		return
	}

	active := cfg.modelRef()
	if e := cfg.effort(); e != "" {
		active += " (effort " + e + ")"
	}
	ui.Info(fmt.Sprintf("harness %s | %s | session %s (%d msgs) | /help", version, active, a.session.Meta.ID, len(a.history)))
	ed := newEditor(ui)
	ed.steerDefault = cfg.Settings.Steer
	a.ed = ed
	async := ed.tty // with a terminal, the prompt stays open while the model works
	for {
		ed.prefill, a.prefill = a.prefill, ""
		text, err := ed.readLine()
		if err != nil {
			if err == errInterrupt {
				a.session.Release()
				stopAllMCP()
				os.Exit(130)
			}
			if turnRunning() { // stdin closed: let the turn finish
				for turnRunning() {
					time.Sleep(50 * time.Millisecond)
				}
			}
			return
		}
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		if strings.HasPrefix(text, "!") {
			shellRunning.Store(true) // Ctrl-C belongs to the command, not harness
			a.shell(text[1:])
			shellRunning.Store(false)
			continue
		}
		if strings.HasPrefix(text, "/") {
			if quit := a.command(text); quit {
				return
			}
			if t := a.pendingTurn; t != "" {
				a.pendingTurn = ""
				a.startTurn(t, "", async, *memFlag)
			}
			if a.pendingCompact {
				a.pendingCompact = false
				a.startJob(a.compactNow, async, *memFlag)
			}
			continue
		}
		if enqueue(text, cfg.Settings.Steer != ed.alt) {
			continue // a turn is running: steer it or queue for after
		}
		a.startTurn(text, text, async, *memFlag)
	}
}

var shellRunning atomic.Bool

// cancelCode is the exit code of the signal that cancelled a --json run (130 SIGINT, 143 SIGTERM).
var cancelCode atomic.Int32

func btoi(b bool) int {
	if b {
		return 1
	}
	return 0
}

// runOnce runs one job (a turn, or a compaction) without the editor: with --json it writes
// "done" and returns the exit code.
func (a *Agent) runOnce(job func(context.Context) error) int {
	ctx, cancel := context.WithCancel(context.Background())
	live.mu.Lock()
	startTurnLocked(cancel) // SIGINT cancels it
	live.mu.Unlock()
	err := job(ctx)
	cancel()
	a.endTurn(err)
	info, code := a.endInfo(err)
	a.session.Release()
	if a.ui.ev != nil {
		a.ui.ev.done(info)
	}
	return code
}

// endInfo describes how a job ended for turn_done and done, and the exit code (see AGENTS.md);
// it says so on stderr too.
func (a *Agent) endInfo(err error) (endInfo, int) {
	info := endInfo{sessionID: a.session.Meta.ID, status: turnStatus(err), contextTokens: a.tokens(a.contextBytes())}
	code := 0
	switch info.status {
	case "step_limit":
		os.Stderr.WriteString(err.Error() + "\n")
	case "cancelled":
		if code = int(cancelCode.Load()); code == 0 {
			code = 130
		}
	case "error":
		info.err, code = err.Error(), 1
		info.errCode, info.httpStatus = errorCode(err)
		os.Stderr.WriteString("error: " + info.err + "\n")
	}
	return info, code
}

// startTurn runs a turn for text (shown is what to print as the prompt, "" for none). Messages
// queued meanwhile run as one more turn when it ends. async runs it in a goroutine, so the
// prompt stays open; cancel and errors put anything still queued back into the input.
func (a *Agent) startTurn(text, shown string, async, mem bool) {
	a.startJob(func(ctx context.Context) error {
		if shown != "" {
			a.showPrompt(shown)
		}
		return a.Turn(ctx, text)
	}, async, mem)
}

// startJob runs job like a turn (cancel with Ctrl-C, typing queues), then anything queued.
func (a *Agent) startJob(job func(context.Context) error, async, mem bool) {
	ctx, cancel := context.WithCancel(context.Background())
	live.mu.Lock()
	startTurnLocked(cancel)
	live.mu.Unlock()
	run := func() {
		defer cancel()
		for {
			err := job(ctx)
			a.endTurn(err)
			if errors.Is(err, context.Canceled) {
				a.ui.Warn("cancelled")
			} else if err != nil {
				a.ui.Error(err.Error())
			}
			if mem {
				a.ui.Info(memReport())
			}
			if err != nil {
				abortTurn()
				return
			}
			text := nextQueued()
			if text == "" {
				return
			}
			job = func(ctx context.Context) error {
				a.showPrompt(text)
				return a.Turn(ctx, text)
			}
		}
	}
	if async {
		go run()
	} else {
		run()
	}
}

func readInput(in *bufio.Reader, ui *UI) (string, error) {
	var b strings.Builder
	prompt := ui.c("1;32", "> ")
	for {
		os.Stdout.WriteString(prompt)
		line, err := in.ReadString('\n')
		if err != nil && (err != io.EOF || line == "") {
			return "", err
		}
		line = strings.TrimRight(line, "\r\n")
		if strings.HasSuffix(line, `\`) {
			b.WriteString(strings.TrimSuffix(line, `\`) + "\n")
			prompt = ui.c("1;32", ". ")
			continue
		}
		b.WriteString(line)
		return b.String(), nil
	}
}

func (a *Agent) command(text string) (quit bool) {
	word, arg, _ := strings.Cut(strings.TrimPrefix(text, "/"), " ")
	arg = strings.TrimSpace(arg)
	switch slash.Resolve(word) {
	case "exit":
		return true
	case "help":
		fmt.Println(slash.Help())
	case "mem":
		fmt.Println(memReport())
	case "skills":
		if arg == "" {
			a.listSkills()
		} else {
			a.useSkill(arg)
		}
	case "tools":
		a.showTools()
	case "config":
		a.configMenu()
	case "compact":
		a.pendingCompact = true
	case "context":
		a.showContext()
	case "providers":
		a.providersMenu()
	case "effort":
		a.chooseEffort(arg)
	case "model":
		if arg == "" {
			a.chooseModel()
			break
		}
		a.cfg.setModel(arg)
		a.session.Meta.Model = a.cfg.modelRef()
		a.ui.Info("model: " + a.cfg.modelRef() + " (effort " + effortLabel(a.cfg) + ")")
	case "models":
		a.chooseModel()
	case "new":
		a.session.Release()
		a.session = newSession(a.cfg, "")
		a.session.Lock()
		a.history = nil
		a.newConversation()
		a.buildSystem() // today's date
		a.ui.Info("new session " + a.session.Meta.ID)
	case "sessions":
		if arg == "" {
			cwd, _ := os.Getwd()
			list := listSessions(a.cfg, cwd, pickerMax+1)
			more := len(list) > pickerMax
			if more {
				list = list[:pickerMax]
			}
			if arg = pickSession(a.ui, list, a.session.Meta.ID, more); arg == "" {
				break
			}
		}
		if arg == a.session.Meta.ID {
			a.ui.Info("already in that session")
			break
		}
		a.resume(arg)
	default:
		if m := slash.Search(strings.ToLower(word), nil); len(m) > 0 {
			a.ui.Warn("unknown command /" + word + "; did you mean " + m[0].Label() + "?")
		} else {
			a.ui.Warn("unknown command /" + word + "; /help")
		}
	}
	return false
}

func (a *Agent) resume(id string) {
	s, h, err := loadSession(a.cfg, id)
	if err == nil {
		err = s.Lock() // not while another harness (or Bottie) has it open
	}
	if err != nil {
		a.ui.Error(err.Error())
		return
	}
	a.session.Release()
	a.session, a.history = s, h
	if m := cmp.Or(s.stat.Model, s.Meta.Model); m != "" {
		a.cfg.setModel(m)
	}
	a.newConversation()
	a.resumeState()
	a.buildSystem() // the session's date: the same prompt as its last run
	a.ui.Info(fmt.Sprintf("resumed %s (%d msgs, %s)", s.Meta.ID, len(h), a.cfg.modelRef()))
	// Show where the conversation left off: the last prompt and the reply to it.
	var last []Message
	for i := len(h) - 1; i >= 0 && len(last) < 2; i-- {
		if (h[i].Role == "user" || h[i].Role == "assistant") && strings.TrimSpace(h[i].Content) != "" {
			last = append(last, h[i])
		}
	}
	for i := len(last) - 1; i >= 0; i-- {
		who := "you"
		if last[i].Role == "assistant" {
			who = "assistant"
		}
		a.ui.Info(truncateRunes(who+": "+strings.Join(strings.Fields(stripDateNote(last[i].Content)), " "), termWidth()-1))
	}
}
