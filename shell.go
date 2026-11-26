package main

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

// "!cmd" at the prompt runs cmd in a shell on the terminal itself; "!" alone opens an interactive
// shell until it exits. The child inherits stdin/stdout/stderr, so harness copies and buffers
// nothing: output costs no memory, and pagers, editors and colours work. Ctrl-C goes to the
// command (harness ignores it while the command runs). The output is not sent to the model.
//
// Each "!cmd" starts a fresh shell, but its final directory is reported back over a pipe, so
// "!cd sub" carries over to the next "!cmd". The model's own tools keep the project directory.

func shellPath() string {
	for _, s := range []string{"bash", "sh"} {
		if p, err := exec.LookPath(s); err == nil {
			return p
		}
	}
	return "/bin/sh"
}

func (a *Agent) shell(line string) {
	line = strings.TrimSpace(line)
	if a.shellDir == "" {
		a.shellDir, _ = os.Getwd()
	}
	if _, err := os.Stat(a.shellDir); err != nil { // removed by an earlier command
		a.shellDir, _ = os.Getwd()
	}

	var cmd *exec.Cmd
	dirFd := -1 // read end of the pipe the shell reports its final directory on
	if line == "" {
		sh := os.Getenv("SHELL")
		if sh == "" {
			sh = shellPath()
		}
		a.ui.Info("shell in " + a.shellDir + " (exit or Ctrl-D returns to harness)")
		cmd = exec.Command(sh)
	} else {
		var p [2]int
		if err := syscall.Pipe2(p[:], syscall.O_CLOEXEC); err != nil {
			a.ui.Error(err.Error())
			return
		}
		// Non-blocking read end: a background job that inherited fd 3 can't make us wait.
		syscall.SetNonblock(p[0], true)
		dirFd = p[0]
		defer syscall.Close(dirFd)
		w := os.NewFile(uintptr(p[1]), "dirpipe")
		defer w.Close()
		cmd = exec.Command(shellPath(), "-c", "trap 'pwd >&3' EXIT\n"+line)
		cmd.ExtraFiles = []*os.File{w} // fd 3 in the shell
	}
	cmd.Dir = a.shellDir
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr

	saved, haveTerm := termState()
	err := cmd.Run()
	if haveTerm { // a killed full-screen program can leave the terminal raw
		ioctl(os.Stdin.Fd(), syscall.TCSETS, unsafe.Pointer(&saved))
	}
	if dirFd >= 0 {
		var b [4096]byte
		n, _ := syscall.Read(dirFd, b[:])
		if d := strings.TrimSpace(string(b[:max(n, 0)])); d != "" && filepath.IsAbs(d) && d != a.shellDir {
			a.shellDir = d
			a.ui.Info("(! commands now run in " + d + ")")
		}
	}
	var ee *exec.ExitError
	switch {
	case errors.As(err, &ee) && ee.ExitCode() >= 0:
		a.ui.Warn("exit " + strconv.Itoa(ee.ExitCode()))
	case errors.As(err, &ee):
		a.ui.Warn("stopped (" + ee.String() + ")")
	case err != nil:
		a.ui.Error(err.Error())
	}
}

func termState() (syscall.Termios, bool) {
	var t syscall.Termios
	if !isTerminal(os.Stdin) {
		return t, false
	}
	return t, ioctl(os.Stdin.Fd(), syscall.TCGETS, unsafe.Pointer(&t)) == nil
}
