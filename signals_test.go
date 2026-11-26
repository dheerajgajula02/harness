package main

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// waitFile waits until path exists and has content.
func waitFile(t *testing.T, path string) string {
	t.Helper()
	for range 500 {
		if b, err := os.ReadFile(path); err == nil && len(bytes.TrimSpace(b)) > 0 {
			return strings.TrimSpace(string(b))
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("%s never appeared", path)
	return ""
}

func exitCode(err error) int {
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ee.ExitCode()
	}
	if err != nil {
		return -1
	}
	return 0
}

// Cancel during a tool call: done "cancelled", exit 130 (143 for SIGTERM), the session still
// loads, and the tool's whole process group is gone.
func TestCancelDuringTool(t *testing.T) {
	for _, c := range []struct {
		sig  syscall.Signal
		code int
	}{{syscall.SIGINT, 130}, {syscall.SIGTERM, 143}} {
		t.Run(c.sig.String(), func(t *testing.T) {
			h := newHarnessEnv(t, "")
			pidFile := filepath.Join(h.home, "tool.pid")
			srv, _ := scriptedModel(t, fakeReply{text: "running", bash: "echo $$ > " + pidFile + "; sleep 60 & sleep 60; wait"})
			h.env = append(h.env, "HARNESS_BASE_URL="+srv.URL)
			var out bytes.Buffer
			cmd := h.command("--json", "--session-id", "c1", "-p", "go")
			cmd.Stdout = &out
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			pgid, _ := strconv.Atoi(waitFile(t, pidFile))
			cmd.Process.Signal(c.sig)
			done := make(chan error)
			go func() { done <- cmd.Wait() }()
			var err error
			select {
			case err = <-done:
			case <-time.After(10 * time.Second):
				cmd.Process.Kill()
				t.Fatal("harness didn't stop")
			}
			if code := exitCode(err); code != c.code {
				t.Errorf("exit %d, want %d", code, c.code)
			}
			evs := parseEvents(t, out.Bytes())
			if d := evs[len(evs)-1]; d["status"] != "cancelled" {
				t.Errorf("done: %v", d)
			}
			if err := syscall.Kill(-pgid, 0); err != syscall.ESRCH {
				t.Errorf("the tool's process group %d is still there (%v)", pgid, err)
			}
			cfg := Config{DataDir: filepath.Join(h.home, "data/harness")}
			_, hist, err := loadSession(&cfg, "c1")
			if err != nil || len(hist) < 1 || hist[0].Content != "go" {
				t.Errorf("session after cancel: %v %d msgs", err, len(hist))
			}
		})
	}
}

// A detached run (no terminal, its own session) ignores SIGHUP and finishes with "done".
func TestDetachedRunIgnoresHUP(t *testing.T) {
	srv, release, started := blockingModel(t)
	h := newHarnessEnv(t, srv.URL)
	outPath := filepath.Join(h.home, "out.jsonl")
	f, _ := os.Create(outPath)
	defer f.Close()
	devnull, _ := os.Open(os.DevNull)
	defer devnull.Close()
	cmd := h.command("--json", "-p", "go")
	cmd.Stdout, cmd.Stdin = f, devnull
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer cmd.Process.Kill()
	select {
	case <-started:
	case <-time.After(10 * time.Second):
		t.Fatal("never asked the model")
	}
	syscall.Kill(-cmd.Process.Pid, syscall.SIGHUP) // what a dropped connection sends
	time.Sleep(100 * time.Millisecond)
	release <- struct{}{}
	if err := cmd.Wait(); err != nil {
		t.Fatalf("exit: %v", err)
	}
	b, _ := os.ReadFile(outPath)
	evs := parseEvents(t, b)
	if d := evs[len(evs)-1]; d["status"] != "completed" {
		t.Errorf("done: %v", d)
	}
}
