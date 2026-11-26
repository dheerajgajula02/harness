package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Sessions are JSONL files: first line is meta, then one message per line (system prompt not stored).
type SessionMeta struct {
	ID         string `json:"id"`
	Cwd        string `json:"cwd"`
	Model      string `json:"model"`
	Created    string `json:"created"`
	Title      string `json:"title,omitempty"`
	ForkedFrom string `json:"forked_from,omitempty"`
	Date       string `json:"date,omitempty"`      // local day it started: the system prompt's date, so the prompt stays cacheable
	TitleSet   bool   `json:"title_set,omitempty"` // the title was given (--title), not taken from the first prompt
}

// A compaction is recorded as {"compact":true,"msg":<summary>} followed by the kept recent
// messages again (kept says how many), so loading replaces everything before it with the
// summary; the full conversation stays in the file. ts is when the record was written (older
// files have none).
//
// {"prune":N} records that old tool outputs before message N (counted from the last compaction)
// were replaced by prunedStub; loading replays these instead of deciding again, so the next
// process sends the same bytes as the last one and the provider's prompt cache keeps working.
// {"stat":{...}} is written after every turn (see sessionStat).
type sessionRecord struct {
	Compact bool         `json:"compact,omitempty"` // first, so a compaction shows at the line's start
	Kept    int          `json:"kept,omitempty"`
	Prune   *int         `json:"prune,omitempty"`
	Stat    *sessionStat `json:"stat,omitempty"`
	Meta    *SessionMeta `json:"meta,omitempty"`
	Msg     *Message     `json:"msg,omitempty"`
	TS      string       `json:"ts,omitempty"` // last, so the time of the last record is at the file's end
}

// sessionStat is the state after a turn: what a listing shows without reading the whole file, and
// what the next process needs to send the same request bytes.
type sessionStat struct {
	Messages      int          `json:"messages"`         // message records in the file so far
	Status        string       `json:"status,omitempty"` // how the turn ended (done's status)
	Model         string       `json:"model,omitempty"`  // in use at the end (-s picks it up again)
	ContextTokens int          `json:"context_tokens,omitempty"`
	Ratio         float64      `json:"ratio,omitempty"`         // learned tokens per request byte
	ModelContext  int          `json:"model_context,omitempty"` // the model's maximum, from /models
	LearnedLimit  int          `json:"learned_limit,omitempty"` // a maximum the provider stated when it refused a request
	Prefix        *prefixParts `json:"prefix,omitempty"`        // hashes of what precedes the conversation
	LastUser      string       `json:"last_user,omitempty"`
}

// prefixParts are hashes of the parts of a request that come before the conversation; when one
// changes, the provider can't serve the conversation from its cache.
type prefixParts struct {
	System   string `json:"system"` // base prompt, environment, tool notes
	AgentsMD string `json:"agents_md"`
	Skills   string `json:"skills"`
	Tools    string `json:"tools"` // tool schemas, MCP included
}

type Session struct {
	Meta SessionMeta
	path string
	f    *os.File
	lock *os.File // held while this process has the session open (see lockSession)

	count     int             // message records in the file (the index of the next one)
	stat      sessionStat     // the last stat record
	pending   []sessionRecord // decided while loading; written before the next record
	lastUser  string          // the last user message, cut to lastUserMax characters
	dateKnown string          // the last date the model was told (YYYY-MM-DD), "" = the session's
	pruned    int             // tool outputs stubbed while loading, not yet reported
	needNL    bool            // the file ends in an unfinished line
}

// timeNow is the clock (tests set it).
var timeNow = time.Now

const lastUserMax = 200

func sessionsDir(cfg *Config) string { return filepath.Join(cfg.DataDir, "sessions") }

const tsFormat = "2006-01-02T15:04:05.000Z07:00" // RFC 3339 with milliseconds, UTC

// newSessionID is the time to the second plus a random suffix, so ids sort by time and two
// sessions started in the same second don't collide.
func newSessionID() string {
	var b [3]byte
	rand.Read(b[:])
	return timeNow().Format("20060102-150405") + "-" + hex.EncodeToString(b[:])
}

// validSessionID keeps ids to safe file names (they come from the command line too).
func validSessionID(id string) bool {
	if id == "" || len(id) > 100 || id[0] == '.' || id[0] == '-' {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_' || c == '.') {
			return false
		}
	}
	return true
}

// newSession starts a session in the current directory; id "" picks one.
func newSession(cfg *Config, id string) *Session {
	cwd, _ := os.Getwd()
	if id == "" {
		id = newSessionID()
	}
	return &Session{
		Meta: SessionMeta{ID: id, Cwd: cwd, Model: cfg.modelRef(), Created: timeNow().UTC().Format(tsFormat),
			Date: timeNow().Format(time.DateOnly)},
		path: filepath.Join(sessionsDir(cfg), id+".jsonl"),
	}
}

func sessionPath(cfg *Config, id string) string { return filepath.Join(sessionsDir(cfg), id+".jsonl") }

// errSessionInUse: another process has the session open; inUseError carries its pid.
var errSessionInUse = errors.New("session in use")

type inUseError struct{ pid int }

func (e *inUseError) Error() string {
	if e.pid > 0 {
		return fmt.Sprintf("session in use by pid %d", e.pid)
	}
	return "session in use"
}
func (e *inUseError) Unwrap() error { return errSessionInUse }

// Lock takes the session's lock: a POSIX write lock on <id>.lock, held until Release or the
// process ends (the kernel frees it on exit or crash, so a killed run never leaves the session
// locked). POSIX locks, unlike flock, can be tested without taking them (sessionInUse) and name
// the holder's pid. The file is removed on Release.
func (s *Session) Lock() error {
	if s.lock != nil {
		return nil
	}
	path := strings.TrimSuffix(s.path, ".jsonl") + ".lock"
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	for range 5 {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600) // close-on-exec: tools don't inherit it
		if err != nil {
			return err
		}
		lk := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart}
		if syscall.FcntlFlock(f.Fd(), syscall.F_SETLK, &lk) != nil {
			pid := lockHolder(f)
			f.Close()
			return &inUseError{pid}
		}
		// The holder before us removes the file when it lets go; if it did that after we opened
		// it, our lock is on a file nobody else will open. Only the file at path counts.
		var a, b syscall.Stat_t
		if syscall.Fstat(int(f.Fd()), &a) == nil && syscall.Stat(path, &b) == nil && a.Ino == b.Ino && a.Dev == b.Dev {
			f.Truncate(0)
			f.WriteAt([]byte(strconv.Itoa(os.Getpid())+"\n"), 0)
			s.lock = f
			return nil
		}
		f.Close()
	}
	return errors.New("could not lock the session")
}

// lockHolder returns the pid holding a lock on f, 0 if none.
func lockHolder(f *os.File) int {
	lk := syscall.Flock_t{Type: syscall.F_WRLCK, Whence: io.SeekStart}
	if syscall.FcntlFlock(f.Fd(), syscall.F_GETLK, &lk) != nil || lk.Type == syscall.F_UNLCK {
		return 0
	}
	return int(lk.Pid)
}

// sessionInUse reports whether another process holds the session's lock, and its pid. It only
// tests the lock, so it never makes a run that starts at the same moment fail. (Not for the
// session this process holds: closing any descriptor of a POSIX-locked file drops the lock.)
func sessionInUse(cfg *Config, id string) (bool, int) {
	f, err := os.Open(filepath.Join(sessionsDir(cfg), id+".lock"))
	if err != nil {
		return false, 0 // no file: never used, or released
	}
	defer f.Close()
	pid := lockHolder(f)
	return pid != 0, pid
}

// Release closes the session and lets go of its lock.
func (s *Session) Release() {
	s.Close()
	if s.lock != nil {
		os.Remove(s.lock.Name()) // while still holding it; see Lock
		s.lock.Close()
		s.lock = nil
	}
}

// Append writes a message, creating the file lazily so empty sessions leave nothing behind.
func (s *Session) Append(m Message) error {
	if err := s.open(&m); err != nil {
		return err
	}
	m.ReasoningContent = ""
	s.count++
	if m.Role == "user" {
		s.lastUser = clipRunes(stripDateNote(m.Content), lastUserMax)
	}
	return writeRecord(s.f, sessionRecord{Msg: &m})
}

// record writes a state record (prune, stat). A session with no file yet gets none: there is
// nothing to describe.
func (s *Session) record(r sessionRecord) error {
	if s.f == nil {
		if _, err := os.Stat(s.path); err != nil {
			return nil
		}
		if err := s.open(nil); err != nil {
			return err
		}
	}
	return writeRecord(s.f, r)
}

// Compact records a compaction: h is the new history, the summary first.
func (s *Session) Compact(h []Message) error {
	if err := s.open(&h[0]); err != nil {
		return err
	}
	s.count += len(h)
	if err := writeRecord(s.f, sessionRecord{Msg: &h[0], Compact: true, Kept: len(h) - 1}); err != nil {
		return err
	}
	for _, m := range h[1:] {
		m.ReasoningContent = ""
		if err := writeRecord(s.f, sessionRecord{Msg: &m}); err != nil {
			return err
		}
	}
	return nil
}

func (s *Session) open(first *Message) error {
	if s.f != nil {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	_, statErr := os.Stat(s.path)
	f, err := os.OpenFile(s.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	s.f = f
	if os.IsNotExist(statErr) {
		if s.Meta.Title == "" && first != nil && first.Role == "user" {
			s.Meta.Title = truncate(first.Content, 60)
		}
		if err := writeRecord(f, sessionRecord{Meta: &s.Meta}); err != nil {
			return err
		}
	}
	if s.needNL {
		s.needNL = false
		if _, err := f.Write([]byte{'\n'}); err != nil {
			return err
		}
	}
	for _, r := range s.pending {
		if err := writeRecord(f, r); err != nil {
			return err
		}
	}
	s.pending = nil
	return nil
}

func writeRecord(f *os.File, r sessionRecord) error {
	var tb [32]byte
	r.TS = string(time.Now().UTC().AppendFormat(tb[:0], tsFormat))
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	return err
}

func (s *Session) Close() {
	if s.f != nil {
		s.f.Close()
		s.f = nil
	}
}

func loadSession(cfg *Config, id string) (*Session, []Message, error) {
	if !validSessionID(id) {
		return nil, nil, fmt.Errorf("invalid session id %q", id)
	}
	path := sessionPath(cfg, id)
	f, err := os.Open(path)
	if os.IsNotExist(err) {
		return nil, nil, fmt.Errorf("no session %s", id)
	}
	if err != nil {
		return nil, nil, err
	}
	defer f.Close()
	s := &Session{path: path}
	var msgs []Message
	// Files from before prune records (no meta date, no prune record yet) are pruned as they load,
	// as before; from the first prune record on, only the recorded decisions are replayed.
	recorded := false
	oldAbove := pruneLimit(cfg.Settings.contextLimit(), defaultTokRatio)
	rd := bufio.NewReaderSize(f, 64<<10)
	for {
		line, err := rd.ReadBytes('\n')
		if err == nil && isMsgLine(line) {
			s.count++ // as sessions show counts them (see scanSession)
		}
		if len(line) > 1 {
			var r sessionRecord
			if json.Unmarshal(line, &r) == nil {
				switch {
				case r.Meta != nil:
					s.Meta = *r.Meta
					recorded = recorded || r.Meta.Date != ""
				case r.Prune != nil:
					recorded = true
					msgs = repairHistory(msgs) // as the live run had it (see the note at repairHistory)
					stubBefore(msgs, *r.Prune)
				case r.Stat != nil:
					s.stat = *r.Stat
				case r.Msg != nil && r.Compact: // everything before is replaced by the summary
					clear(msgs)
					msgs = append(msgs[:0], *r.Msg)
				case r.Msg != nil:
					if r.Msg.Role == "user" {
						s.lastUser = r.Msg.Content
						s.noteDate(r.Msg.Content)
					}
					msgs = append(msgs, *r.Msg)
					if !recorded && len(msgs)%64 == 0 {
						pruneToolOutputs(msgs, oldAbove, oldAbove/2)
					}
				}
			}
		}
		if err != nil {
			if len(line) > 0 { // killed mid-write: that line is ended before appending, and counts then
				s.needNL = true
				if isMsgLine(line) {
					s.count++
				}
			}
			break
		}
	}
	s.lastUser = clipRunes(stripDateNote(s.lastUser), lastUserMax)
	msgs = repairHistory(msgs)
	// Prune as the live run would; with the same ratio and limit that changes nothing. Whatever
	// it does change is recorded with the next write, so the next load replays it.
	above := pruneLimit(cfg.Settings.contextLimit(), s.ratio())
	n, from := pruneToolOutputs(msgs, above, above/2)
	s.pruned = n
	switch {
	case !recorded: // say what is stubbed now; later loads replay it instead of recomputing
		t := 0
		for i := len(msgs) - 1; i >= 0; i-- {
			if msgs[i].Role == "tool" && msgs[i].Content == prunedStub {
				t = i + 1
				break
			}
		}
		s.pending = append(s.pending, sessionRecord{Prune: &t})
	case n > 0:
		s.pending = append(s.pending, sessionRecord{Prune: &from})
	}
	return s, msgs, nil
}

// ratio is the learned tokens per byte saved with the session (the default if none).
func (s *Session) ratio() float64 {
	if s.stat.Ratio > 0 {
		return s.stat.Ratio
	}
	return defaultTokRatio
}

// stubBefore replays a prune record: tool outputs before message n become prunedStub.
func stubBefore(msgs []Message, n int) {
	for i := 0; i < n && i < len(msgs); i++ {
		if msgs[i].Role == "tool" && len(msgs[i].Content) > len(prunedStub) {
			msgs[i].Content = prunedStub
		}
	}
}

// date is the session's day, used in its system prompt for its whole life (a new date every day
// would make the provider's cached prompt useless). Old sessions: the day they were created.
func (s *Session) date() time.Time {
	for _, v := range []string{s.Meta.Date, s.Meta.Created} {
		if len(v) >= 10 {
			if t, err := time.ParseInLocation(time.DateOnly, v[:10], time.Local); err == nil {
				return t
			}
		}
	}
	return timeNow()
}

// The model learns a later date from a note at the start of the first user message that day.
const dateNoteHead, dateNoteFormat = "[Today is ", "Mon Jan 2 2006"

// withDate adds the note when the model doesn't know today's date yet.
func (s *Session) withDate(text string) string {
	now := timeNow()
	day := now.Format(time.DateOnly)
	known := s.dateKnown
	if known == "" {
		known = s.date().Format(time.DateOnly)
	}
	if day == known {
		return text
	}
	s.dateKnown = day
	return dateNoteHead + now.Format(dateNoteFormat) + "]\n\n" + text
}

// noteDate remembers the date in a user message's note, if it has one.
func (s *Session) noteDate(text string) {
	if inner, _, ok := strings.Cut(strings.TrimPrefix(text, dateNoteHead), "]"); ok && len(inner) < len(text) {
		if t, err := time.Parse(dateNoteFormat, inner); err == nil {
			s.dateKnown = t.Format(time.DateOnly)
		}
	}
}

// stripDateNote returns a user message without its date note (for showing it).
func stripDateNote(text string) string {
	if !strings.HasPrefix(text, dateNoteHead) {
		return text
	}
	inner, rest, ok := strings.Cut(text[len(dateNoteHead):], "]\n\n")
	if !ok || len(inner) > 20 {
		return text
	}
	if _, err := time.Parse(dateNoteFormat, inner); err != nil {
		return text
	}
	return rest
}

// clipRunes cuts s to at most n characters.
func clipRunes(s string, n int) string {
	if len(s) <= n {
		return s
	}
	for i := range s {
		if n == 0 {
			return s[:i]
		}
		n--
	}
	return s
}

// forkSession copies session src so far into a new session (id "" picks one; cwd "" keeps src's
// folder) and returns the new id. The copy is streamed line by line; an unfinished last line (src
// is being written) is left out.
func forkSession(cfg *Config, src, id, cwd string) (string, error) {
	if !validSessionID(src) {
		return "", fmt.Errorf("invalid session id %q", src)
	}
	in, err := os.Open(sessionPath(cfg, src))
	if os.IsNotExist(err) {
		return "", fmt.Errorf("no session %s", src)
	}
	if err != nil {
		return "", err
	}
	defer in.Close()
	rd := bufio.NewReaderSize(in, 64<<10)
	first, err := rd.ReadBytes('\n')
	var r sessionRecord
	if err != nil || json.Unmarshal(first, &r) != nil || r.Meta == nil {
		return "", fmt.Errorf("session %s has no header", src)
	}
	if id == "" {
		id = newSessionID()
	}
	dst := sessionPath(cfg, id)
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return "", fmt.Errorf("session %s already exists", id)
		}
		return "", err
	}
	meta := *r.Meta // the same date as the source too: same system prompt, so the fork shares its cache
	meta.ID, meta.ForkedFrom, meta.Created, meta.TitleSet = id, src, timeNow().UTC().Format(tsFormat), false
	if cwd != "" {
		meta.Cwd = cwd
	}
	if err = writeRecord(out, sessionRecord{Meta: &meta}); err == nil {
		bw := bufio.NewWriterSize(out, 64<<10)
		for {
			line, rerr := rd.ReadSlice('\n')
			if rerr == bufio.ErrBufferFull { // a long line: copy it whole, if it is complete
				long := append([]byte(nil), line...)
				for rerr == bufio.ErrBufferFull {
					line, rerr = rd.ReadSlice('\n')
					long = append(long, line...)
				}
				line = long
			}
			if rerr != nil {
				break // EOF: an unfinished line is dropped
			}
			if _, err = bw.Write(line); err != nil {
				break
			}
		}
		if err == nil {
			err = bw.Flush()
		}
	}
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		os.Remove(dst)
		return "", err
	}
	return id, nil
}

// repairHistory drops assistant tool-call messages whose results were never all recorded (e.g.
// the process was killed mid-tool), with their partial results, since the API rejects unanswered
// tool calls. That can be anywhere: a resumed session goes on after the unanswered call.
// It only looks ahead over consecutive tool results, so repairing a file's messages up to any
// point where a turn began gives what the live run had there (prune records rely on that).
func repairHistory(msgs []Message) []Message {
	out := msgs[:0]
	for i := 0; i < len(msgs); i++ {
		m := &msgs[i]
		if m.Role == "tool" {
			continue // a result without its call (dropped below, or never recorded)
		}
		if m.Role == "assistant" && len(m.ToolCalls) > 0 {
			j := i + 1
			for j < len(msgs) && msgs[j].Role == "tool" {
				j++
			}
			if j-(i+1) >= len(m.ToolCalls) { // extra results after these are dropped as orphans
				out = append(out, msgs[i:i+1+len(m.ToolCalls)]...)
			}
			i = j - 1
			continue
		}
		out = append(out, *m)
	}
	clear(msgs[len(out):])
	return out
}

// listSessions returns up to limit sessions for cwd (all directories if cwd is ""), newest first.
func listSessions(cfg *Config, cwd string, limit int) []SessionMeta {
	var out []SessionMeta
	walkSessions(cfg, cwd, limit, func(m *SessionMeta, _ *os.File, _ sessionEntry) { out = append(out, *m) })
	return out
}

// sessionEntry is a session file found by walkSessions.
type sessionEntry struct {
	name      string
	mod, size int64 // mtime (unix ns) and bytes
	titleSet  bool  // renamed (the meta's title is replaced by <id>.title's)
}

const titleMax = 200

func readTitle(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	var b [4 * titleMax]byte
	n, _ := io.ReadFull(f, b[:])
	return strings.TrimSpace(string(b[:n]))
}

// setSessionTitle renames a session: <id>.title next to its file, so a session in use can be
// renamed without touching its file. An empty title removes it (back to the first prompt's).
func setSessionTitle(cfg *Config, id, title string) error {
	if !validSessionID(id) {
		return fmt.Errorf("invalid session id %q", id)
	}
	if _, err := os.Stat(sessionPath(cfg, id)); err != nil {
		return fmt.Errorf("no session %s", id)
	}
	path := filepath.Join(sessionsDir(cfg), id+".title")
	t := clipRunes(strings.Join(strings.Fields(title), " "), titleMax)
	if t == "" {
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(t), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// walkSessions calls fn for up to limit sessions (0: all) for cwd ("" for every directory),
// most recently active first, with the file still open. Cost stays flat as history grows: one
// stat per file (no reads) to order them, then only each file's first line, into one reused
// buffer, until limit is reached; other directories' sessions are skipped with a byte search
// before decoding any JSON.
func walkSessions(cfg *Config, cwd string, limit int, fn func(*SessionMeta, *os.File, sessionEntry)) {
	dir := sessionsDir(cfg)
	ents, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	list := make([]sessionEntry, 0, len(ents))
	var titled map[string]bool // sessions with a <id>.title
	for _, e := range ents {
		if id, ok := strings.CutSuffix(e.Name(), ".title"); ok {
			if titled == nil {
				titled = map[string]bool{}
			}
			titled[id] = true
			continue
		}
		if !strings.HasSuffix(e.Name(), ".jsonl") || !e.Type().IsRegular() {
			continue
		}
		if info, err := e.Info(); err == nil {
			list = append(list, sessionEntry{name: e.Name(), mod: info.ModTime().UnixNano(), size: info.Size()})
		}
	}
	ents = nil
	sort.Slice(list, func(i, j int) bool {
		if list[i].mod != list[j].mod {
			return list[i].mod > list[j].mod
		}
		return list[i].name > list[j].name
	})
	var want []byte // the quoted cwd; a cheap prefilter, confirmed after decoding
	if cwd != "" {
		want, _ = json.Marshal(cwd)
	}
	buf := make([]byte, 8192)
	n := 0
	for _, e := range list {
		if limit > 0 && n >= limit {
			break
		}
		f, err := os.Open(filepath.Join(dir, e.name))
		if err != nil {
			continue
		}
		k, _ := io.ReadFull(f, buf)
		line := buf[:k]
		end := bytes.IndexByte(line, '\n')
		if end < 0 || want != nil && !bytes.Contains(line[:end], want) {
			f.Close()
			continue
		}
		var r sessionRecord
		if json.Unmarshal(line[:end], &r) == nil && r.Meta != nil && (cwd == "" || r.Meta.Cwd == cwd) {
			if titled[r.Meta.ID] {
				if t := readTitle(filepath.Join(dir, r.Meta.ID+".title")); t != "" {
					r.Meta.Title, e.titleSet = t, true
				}
			}
			e.titleSet = e.titleSet || r.Meta.TitleSet
			fn(r.Meta, f, e)
			n++
		}
		f.Close()
	}
}

func truncate(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= n {
		return s
	}
	return s[:n] + "..."
}
