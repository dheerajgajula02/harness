package main

import (
	"fmt"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// Interactive session picker. Raw terminal mode via ioctl (no dependencies); falls back to a
// numbered prompt when stdin/stdout is not a terminal.

const (
	pickerRows = 10
	pickerMax  = 200 // newest sessions offered; older ones stay resumable with /resume <id>
)

func ioctl(fd uintptr, req uintptr, arg unsafe.Pointer) error {
	if _, _, e := syscall.Syscall(syscall.SYS_IOCTL, fd, req, uintptr(arg)); e != 0 {
		return e
	}
	return nil
}

func isTerminal(f *os.File) bool {
	var t syscall.Termios
	return ioctl(f.Fd(), syscall.TCGETS, unsafe.Pointer(&t)) == nil
}

func termWidth() int {
	w, _ := termSize()
	return w
}

// termSize returns columns and rows (rows 0 if unknown).
func termSize() (int, int) {
	var ws [4]uint16 // rows, cols, xpixel, ypixel
	if ioctl(os.Stdout.Fd(), syscall.TIOCGWINSZ, unsafe.Pointer(&ws)) != nil || ws[1] == 0 {
		return 80, 0
	}
	return int(ws[1]), int(ws[0])
}

// waitInput reports whether stdin has data within d. Used to tell a lone Esc key from the start
// of an escape sequence (arrow keys), whose bytes can arrive split up, e.g. over ssh.
func waitInput(d time.Duration) bool {
	if stdin.Buffered() > 0 {
		return true
	}
	var fds syscall.FdSet
	fd := int(os.Stdin.Fd())
	bits := 8 * int(unsafe.Sizeof(fds.Bits[0]))
	fds.Bits[fd/bits] |= 1 << uint(fd%bits)
	tv := syscall.NsecToTimeval(d.Nanoseconds())
	n, err := syscall.Select(fd+1, &fds, nil, nil, &tv)
	return err == nil && n > 0
}

// waitKeyOrWake blocks until stdin has data (false) or wakeFd becomes readable (true, drained).
func waitKeyOrWake(wakeFd int) bool {
	fd := int(os.Stdin.Fd())
	bits := 8 * int(unsafe.Sizeof(syscall.FdSet{}.Bits[0]))
	for {
		var fds syscall.FdSet
		fds.Bits[fd/bits] |= 1 << uint(fd%bits)
		fds.Bits[wakeFd/bits] |= 1 << uint(wakeFd%bits)
		n, err := syscall.Select(max(fd, wakeFd)+1, &fds, nil, nil, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil || n <= 0 || fds.Bits[wakeFd/bits]&(1<<uint(wakeFd%bits)) == 0 {
			return false
		}
		var b [16]byte
		for {
			if n, _ := syscall.Read(wakeFd, b[:]); n <= 0 {
				break
			}
		}
		return true
	}
}

// discardInput drops unread keystrokes so nothing typed into the picker leaks into the prompt.
func discardInput() {
	stdin.Discard(stdin.Buffered())
	flushTerminalInput()
}

// rawMode turns off line buffering, echo and signal keys; the returned func restores the terminal.
func rawMode() (func(), error) {
	fd := os.Stdin.Fd()
	var old syscall.Termios
	if err := ioctl(fd, syscall.TCGETS, unsafe.Pointer(&old)); err != nil {
		return nil, err
	}
	raw := old
	raw.Lflag &^= syscall.ICANON | syscall.ECHO | syscall.ISIG | syscall.IEXTEN
	raw.Iflag &^= syscall.ICRNL | syscall.IXON
	raw.Cc[syscall.VMIN], raw.Cc[syscall.VTIME] = 1, 0
	if err := ioctl(fd, syscall.TCSETS, unsafe.Pointer(&raw)); err != nil {
		return nil, err
	}
	return func() { ioctl(fd, syscall.TCSETS, unsafe.Pointer(&old)) }, nil
}

func ago(rfc string) string {
	t, err := time.Parse(time.RFC3339, rfc)
	if err != nil {
		return "?"
	}
	switch d := time.Since(t); {
	case d < time.Minute:
		return "just now"
	case d < time.Hour:
		return fmt.Sprintf("%dm ago", int(d.Minutes()))
	case d < 24*time.Hour:
		return fmt.Sprintf("%dh ago", int(d.Hours()))
	case d < 7*24*time.Hour:
		return fmt.Sprintf("%dd ago", int(d.Hours()/24))
	}
	return t.Format("Jan 02")
}

func sessionLine(i int, m SessionMeta, current string) string {
	mark := " "
	if m.ID == current {
		mark = "*"
	}
	title := m.Title
	if title == "" {
		title = "(empty)"
	}
	return fmt.Sprintf("%s%2d. %-9s %s", mark, i+1, ago(m.Created), title)
}

// pickSession returns the chosen session id, or "" if cancelled.
func pickSession(ui *UI, list []SessionMeta, current string, more bool) string {
	if len(list) == 0 {
		ui.Info("no sessions in this directory")
		return ""
	}
	title := "sessions here"
	if more {
		title += ", newest only"
	}
	i := selectList(ui, title, "enter resume", len(list), 0,
		func(i int) string { return sessionLine(i, list[i], current) })
	if i < 0 {
		return ""
	}
	return list[i].ID
}

// selectList shows n rows (line(i) renders row i) and returns the chosen index, or -1 if cancelled.
// Keys: up/down or j/k, PgUp/PgDn, enter, 1-9 jump, q/Esc/Ctrl-C cancel. Without a terminal it
// falls back to a numbered prompt.
func selectList(ui *UI, title, action string, n, start int, line func(int) string) int {
	if n == 0 {
		return -1
	}
	if !isTerminal(os.Stdin) || !isTerminal(os.Stdout) {
		return selectNumbered(title, n, line)
	}
	restore, err := rawMode()
	if err != nil {
		return selectNumbered(title, n, line)
	}
	defer restore()
	defer discardInput()

	width := termWidth() - 1
	rows := min(pickerRows, n)
	sel, top, drawn := 0, 0, 0
	move := func(d int) {
		sel = max(0, min(n-1, sel+d))
		if sel < top {
			top = sel
		} else if sel >= top+rows {
			top = sel - rows + 1
		}
	}
	move(start)
	draw := func() {
		var b strings.Builder
		if drawn > 0 {
			fmt.Fprintf(&b, "\x1b[%dA", drawn)
		}
		header := fmt.Sprintf("%s (%d/%d)  up/down, %s, q cancel", title, sel+1, n, action)
		b.WriteString("\r\x1b[2K" + ui.dim(truncateRunes(header, width)) + "\n")
		for i := top; i < top+rows; i++ {
			l := truncateRunes(line(i), width)
			if i == sel {
				l = ui.c("7", l)
			}
			b.WriteString("\r\x1b[2K" + l + "\n")
		}
		drawn = rows + 1
		os.Stdout.WriteString(b.String())
	}
	done := func(i int) int {
		fmt.Printf("\x1b[%dA\r\x1b[J", drawn)
		return i
	}

	draw()
	for {
		k, err := stdin.ReadByte()
		if err != nil {
			return done(-1)
		}
		switch {
		case k == '\r' || k == '\n':
			return done(sel)
		case k == 'q' || k == 3 || k == 4: // q, Ctrl-C, Ctrl-D
			return done(-1)
		case k == 'k':
			move(-1)
		case k == 'j':
			move(1)
		case k >= '1' && k <= '9' && int(k-'1') < n:
			return done(int(k - '1'))
		case k == 27: // Esc alone cancels; arrow keys are ESC [ A/B, possibly split across reads
			if !waitInput(50 * time.Millisecond) {
				return done(-1)
			}
			if b, _ := stdin.ReadByte(); b != '[' && b != 'O' {
				continue
			}
			switch b, _ := stdin.ReadByte(); b {
			case 'A':
				move(-1)
			case 'B':
				move(1)
			case '5', '6': // PgUp / PgDn: ESC [ 5 ~
				stdin.ReadByte()
				move(map[byte]int{'5': -rows, '6': rows}[b])
			}
		default:
			continue
		}
		draw()
	}
}

func selectNumbered(title string, n int, line func(int) string) int {
	fmt.Println(title + ":")
	shown := min(n, 50)
	for i := 0; i < shown; i++ {
		fmt.Println(line(i))
	}
	choice := ask("number (enter to cancel)", "")
	if i, err := strconv.Atoi(choice); err == nil && i >= 1 && i <= shown {
		return i - 1
	}
	return -1
}

func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n-1]) + "…"
}
