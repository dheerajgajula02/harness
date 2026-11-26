package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"time"
)

// --input jsonl (with --json): one process per open session, so MCP servers, the learned token
// ratio and the HTTP connection stay warm between turns. Stdin carries one command per line:
//
//	{"type":"user","text":"...","mode":"queue|steer"}  a turn; steer adds it to the running turn
//	{"type":"cancel"}                                    cancel the running turn (the process stays)
//	{"type":"compact"}                                   compact now, like /compact
//
// Each turn ends with "turn_done" (that turn's counts). "done" (the whole run's) comes when stdin
// closes, which cancels a running turn, or after --idle-exit with no input.

type inputCmd struct {
	Type string `json:"type"`
	Text string `json:"text"`
	Mode string `json:"mode"`
}

const maxInputLine = 16 << 20 // a longer line is skipped with a warning

func (a *Agent) runInputJSONL(first string, idle time.Duration) int {
	ev := a.ui.ev
	cmds := make(chan inputCmd)
	go readCommands(os.Stdin, cmds, a.ui)

	var queue []inputCmd
	if first != "" {
		queue = append(queue, inputCmd{Type: "user", Text: first})
	}
	var running chan error // the turn's result, while one runs
	var idleT *time.Timer
	var idleC <-chan time.Time
	stdinOpen := true
	end := func(status, reason string) int {
		a.session.Release()
		ev.done(endInfo{sessionID: a.session.Meta.ID, status: status, contextTokens: a.tokens(a.contextBytes())})
		if reason != "" {
			os.Stderr.WriteString("ending: " + reason + "\n")
		}
		return 0
	}
	for {
		if running == nil {
			switch {
			case len(queue) > 0:
				c := queue[0]
				queue = queue[1:]
				running = a.startInputJob(c)
				if idleT != nil {
					idleT.Stop()
					idleC = nil
				}
			case !stdinOpen:
				return end("completed", "stdin closed")
			case idle > 0:
				if idleT == nil {
					idleT = time.NewTimer(idle)
				} else {
					idleT.Reset(idle)
				}
				idleC = idleT.C
			}
		}
		select {
		case c, ok := <-cmds:
			if !ok {
				stdinOpen, cmds, queue = false, nil, nil
				cancelTurn() // nobody is left to read the rest
				continue
			}
			switch c.Type {
			case "user":
				if strings.TrimSpace(c.Text) == "" {
					a.ui.WarnCode("empty user line ignored", "bad_input", nil)
				} else if c.Mode != "steer" || !enqueue(c.Text, true) {
					queue = append(queue, c)
				}
			case "cancel":
				cancelTurn()
			case "compact":
				queue = append(queue, c)
			default:
				a.ui.WarnCode("unknown input type "+c.Type+"; ignored", "bad_input", nil)
			}
		case err := <-running:
			running = nil
			live.mu.Lock()
			late := live.steer // steering that came after the turn's last check
			live.steer, live.running, live.cancel = nil, false, nil
			live.mu.Unlock()
			if len(late) > 0 {
				if err == nil {
					queue = append([]inputCmd{{Type: "user", Text: strings.Join(late, "\n\n")}}, queue...)
				} else {
					a.ui.WarnCode("steering for a turn that ended early was dropped: "+truncate(strings.Join(late, " "), 200),
						"steer_dropped", nil)
				}
			}
			a.endTurn(err)
			info, _ := a.endInfo(err)
			ev.turnDone(info)
			if code := int(cancelCode.Load()); code != 0 { // SIGINT or SIGTERM: the run ends
				end("cancelled", "")
				return code
			}
			if !stdinOpen {
				return end(info.status, "stdin closed")
			}
		case <-idleC:
			idleC = nil
			if running == nil && len(queue) == 0 {
				return end("completed", "idle for "+idle.String())
			}
		}
	}
}

// startInputJob runs a turn or a compaction in the background; its result arrives on the channel.
func (a *Agent) startInputJob(c inputCmd) chan error {
	ctx, cancel := context.WithCancel(context.Background())
	live.mu.Lock()
	startTurnLocked(cancel)
	live.mu.Unlock()
	done := make(chan error, 1)
	go func() {
		defer cancel()
		if c.Type == "compact" {
			done <- a.compactNow(ctx)
			return
		}
		done <- a.Turn(ctx, c.Text)
	}()
	return done
}

// readCommands decodes stdin's lines; the channel closes at the end of input.
func readCommands(r io.Reader, out chan<- inputCmd, ui *UI) {
	defer close(out)
	br := bufio.NewReaderSize(r, 64<<10)
	var line []byte
	tooLong := false
	for {
		chunk, err := br.ReadSlice('\n')
		if !tooLong {
			if len(line)+len(chunk) > maxInputLine {
				tooLong, line = true, line[:0]
			} else {
				line = append(line, chunk...)
			}
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if tooLong {
			ui.WarnCode("input line over 16 MB skipped", "bad_input", nil)
		} else if b := bytes.TrimSpace(line); len(b) > 0 {
			var c inputCmd
			if json.Unmarshal(b, &c) != nil {
				ui.WarnCode("input line is not JSON; ignored", "bad_input", nil)
			} else {
				out <- c
			}
		}
		tooLong = false
		if cap(line) > 1<<20 {
			line = nil // don't keep a big buffer for the small lines that follow
		} else {
			line = line[:0]
		}
		if err != nil {
			return
		}
	}
}
