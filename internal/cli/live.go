package cli

import (
	"context"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unicode/utf8"
	"unsafe"

	"harness/internal/termwidth"
)

// Typing while the model works. The prompt editor keeps running during a turn and stays drawn
// below the output. Every output write goes through liveWrite, which (in one write) erases the
// input block, puts the cursor back where the output left off, writes, and redraws the block.
// One mutex guards the terminal, the editor and the steer/queue lists. Nothing runs in the
// background: the turn runs in a goroutine while the main goroutine reads keys.

var live struct {
	mu sync.Mutex
	ed *editor // the prompt editor while readLine runs (its block may be on screen)

	// Output position, to return there after erasing the input block: the column on the current
	// row, plus a small parser so escape sequences and multi-byte runes are counted right.
	col       int
	wraps     int   // rows the current output line has wrapped onto (markdown replaces the line)
	lineWidth int   // terminal width when the current line started
	esc       uint8 // 0 text, 1 after ESC, 2 in CSI, 3 in OSC/string, 4 after ESC inside one
	utf       [4]byte
	nutf      int
	width     int
	height    int

	buf  []byte
	rbuf []byte

	// Turn control.
	running bool
	cancel  context.CancelFunc
	steer   []string // sent to the model after the current tool call
	queue   []string // sent as one message when the turn ends
	ended   time.Time

	leftover string // messages put back after a cancel when no editor was reading

	wakeR, wakeW int // pipe that wakes the key reader when a turn ends (a held command runs)
}

func init() { live.wakeR, live.wakeW = -1, -1 }

// wakeEditorLocked makes a held command run now that the turn has ended.
func wakeEditorLocked() {
	if e := live.ed; e != nil && e.held && live.wakeW >= 0 {
		syscall.Write(live.wakeW, []byte{1})
	}
}

func wakePipe() {
	if live.wakeR >= 0 {
		return
	}
	var p [2]int
	if syscall.Pipe2(p[:], syscall.O_CLOEXEC|syscall.O_NONBLOCK) == nil {
		live.wakeR, live.wakeW = p[0], p[1]
	}
}

var winched atomic.Bool // set on SIGWINCH; the next draw re-reads the terminal size

// refreshSizeLocked re-reads the terminal size after a SIGWINCH.
func refreshSizeLocked() {
	if winched.Swap(false) {
		live.width, live.height = termSize()
		if e := live.ed; e != nil {
			e.width, e.height = live.width, live.height
		}
	}
}

// outWidth is the terminal width for rendering output (80 if unknown).
func outWidth() int {
	live.mu.Lock()
	defer live.mu.Unlock()
	refreshSizeLocked()
	if live.width <= 0 {
		return 80
	}
	return live.width
}

// liveReplaceLine replaces the output row being written (raw text of a streaming line, which
// markdown keeps to one row) with out, which ends with a newline. If the terminal was resized
// since the row started (it may have rewrapped it) or the row count looks wrong, the raw text is
// left and out goes below it: never lost, at worst shown twice.
func liveReplaceLine(out []byte) {
	live.mu.Lock()
	defer live.mu.Unlock()
	refreshSizeLocked()
	h := live.height
	if h <= 0 {
		h = 24
	}
	block := 0
	if e := live.ed; e != nil && e.shown {
		block = e.drawn + 1
	}
	w := live.rbuf[:0]
	if raw := live.col > 0 || live.wraps > 0; raw && (live.width != live.lineWidth || live.wraps > h-3-block) {
		w = append(w, "\r\n"...)
	} else {
		w = append(w, '\r')
		w = appendMove(w, live.wraps, 'A')
		w = append(w, "\x1b[J"...)
	}
	w = append(w, out...)
	writeLocked(os.Stdout, unsafe.String(unsafe.SliceData(w), len(w)))
	if cap(w) <= 64<<10 {
		live.rbuf = w[:0]
	} else {
		live.rbuf = nil
	}
}

// liveWrite writes output from the agent (model text, tool lines, notices) to f.
func liveWrite(f *os.File, s string) {
	live.mu.Lock()
	defer live.mu.Unlock()
	writeLocked(f, s)
}

func writeLocked(f *os.File, s string) {
	e := live.ed
	if e == nil || !e.shown {
		trackOutput(s)
		io.WriteString(f, s)
		return
	}
	w := e.appendErase(live.buf[:0])
	if f == os.Stdout {
		w = append(w, s...)
	} else { // stderr: same terminal, written in order between the erase and the redraw
		e.out.Write(w)
		io.WriteString(f, s)
		w = w[:0]
	}
	trackOutput(s)
	w = e.appendDraw(w)
	e.out.Write(w)
	keepBuf(w)
}

func keepBuf(w []byte) {
	if cap(w) <= 64<<10 {
		live.buf = w[:0]
	} else {
		live.buf = nil
	}
}

// trackOutput advances live.col over s the way a terminal would. col == width means the row is
// full and the next printable character wraps.
func trackOutput(s string) {
	width := live.width
	if width <= 0 {
		width = 80
	}
	for i := 0; i < len(s); i++ {
		b := s[i]
		switch live.esc {
		case 1:
			switch b {
			case '[':
				live.esc = 2
			case ']', 'P', '_', '^':
				live.esc = 3
			default:
				live.esc = 0
			}
			continue
		case 2:
			if b >= 0x40 && b <= 0x7e {
				live.esc = 0
			}
			continue
		case 3: // OSC/string: ends at BEL or ESC \\
			if b == 7 {
				live.esc = 0
			} else if b == 0x1b {
				live.esc = 4
			}
			continue
		case 4:
			live.esc = 0
			continue
		}
		if b >= 0x80 {
			if live.nutf == 0 && b < 0xc0 {
				continue // stray continuation byte
			}
			live.utf[live.nutf] = b
			live.nutf++
			if utf8.FullRune(live.utf[:live.nutf]) || live.nutf == 4 {
				r, _ := utf8.DecodeRune(live.utf[:live.nutf])
				live.nutf = 0
				advance(termwidth.Rune(r), width)
			}
			continue
		}
		live.nutf = 0
		switch {
		case b == 0x1b:
			live.esc = 1
		case b == '\r' || b == '\n':
			live.col, live.wraps = 0, 0
		case b == '\t': // a tab never wraps; it stops at the last column
			live.col = max(live.col, min((live.col/8+1)*8, width-1))
		case b == '\b':
			live.col = max(0, live.col-1)
		case b >= 0x20 && b != 0x7f:
			advance(1, width)
		}
	}
}

func advance(w, width int) {
	if live.col == 0 && live.wraps == 0 {
		live.lineWidth = width
	}
	if live.col+w > width {
		live.col = 0
		live.wraps++
	}
	live.col += w
}

func redrawLocked() {
	if e := live.ed; e != nil && e.shown {
		w := e.appendDraw(e.appendErase(live.buf[:0]))
		e.out.Write(w)
		keepBuf(w)
	}
}

// Turn control: the main loop starts turns and adds messages typed during one; the turn
// goroutine takes steering messages after each tool call and the queue when it ends.

func turnRunning() bool {
	live.mu.Lock()
	defer live.mu.Unlock()
	return live.running
}

func startTurnLocked(cancel context.CancelFunc) {
	live.running, live.cancel = true, cancel
}

// cancelTurn cancels the running turn; false if none is running.
func cancelTurn() bool {
	live.mu.Lock()
	defer live.mu.Unlock()
	if live.cancel == nil {
		return false
	}
	live.cancel()
	return true
}

// takeSteer returns the steering messages typed since the last check, joined, or "".
func takeSteer() string {
	live.mu.Lock()
	defer live.mu.Unlock()
	if len(live.steer) == 0 {
		return ""
	}
	s := strings.Join(live.steer, "\n\n")
	live.steer = live.steer[:0]
	redrawLocked()
	return s
}

// enqueue adds a message typed during a turn. False if no turn is running (start one instead).
func enqueue(text string, steer bool) bool {
	live.mu.Lock()
	defer live.mu.Unlock()
	if !live.running {
		return false
	}
	if steer {
		live.steer = append(live.steer, text)
	} else {
		live.queue = append(live.queue, text)
	}
	return true
}

// nextQueued ends the turn if nothing is waiting; otherwise it returns everything waiting as one
// message and the turn goes on. Checked under the lock, so nothing typed at the last moment is lost.
func nextQueued() string {
	live.mu.Lock()
	defer live.mu.Unlock()
	if len(live.steer)+len(live.queue) == 0 {
		live.running, live.cancel, live.ended = false, nil, time.Now()
		redrawLocked() // drop the "type to queue" hint
		wakeEditorLocked()
		return ""
	}
	s := strings.Join(append(live.steer, live.queue...), "\n\n")
	live.steer, live.queue = live.steer[:0], nil
	redrawLocked()
	return s
}

// abortTurn ends the turn after a cancel or an error. Anything still waiting goes back into the
// input box, so nothing is lost and nothing runs unexpectedly.
func abortTurn() {
	live.mu.Lock()
	defer live.mu.Unlock()
	all := append(live.steer, live.queue...)
	live.steer, live.queue = live.steer[:0], nil
	live.running, live.cancel, live.ended = false, nil, time.Now()
	if len(all) == 0 {
		redrawLocked()
		wakeEditorLocked()
		return
	}
	if e := live.ed; e != nil && !e.field {
		if len(e.buf) > 0 {
			all = append(all, string(e.buf))
		}
		e.setText(strings.Join(all, "\n"))
		redrawLocked()
	} else {
		live.leftover = strings.Join(all, "\n")
	}
}
