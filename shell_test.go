package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestShellBang(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	os.Mkdir(sub, 0o755)
	a := &Agent{ui: &UI{}, shellDir: dir}

	a.shell("cd sub && echo hi > made.txt")
	if a.shellDir != sub {
		t.Fatalf("cd should carry over: shellDir %q, want %q", a.shellDir, sub)
	}
	if _, err := os.Stat(filepath.Join(sub, "made.txt")); err != nil {
		t.Fatalf("command did not run in the right place: %v", err)
	}
	out := filepath.Join(dir, "pwd.txt")
	a.shell("pwd > " + out)
	if b, _ := os.ReadFile(out); strings.TrimSpace(string(b)) != sub {
		t.Errorf("next command ran in %q, want %q", b, sub)
	}
	a.shell("cd .. ; exit 3") // exit codes still report the directory
	if a.shellDir != dir {
		t.Errorf("after exit 3: shellDir %q, want %q", a.shellDir, dir)
	}

	start := time.Now()
	a.shell("sleep 3 &") // a background job holding the pipe must not block harness
	if d := time.Since(start); d > time.Second {
		t.Errorf("background job blocked for %v", d)
	}

	os.RemoveAll(sub)
	a.shellDir = sub
	a.shell("true") // a deleted directory falls back to the process directory
	if wd, _ := os.Getwd(); a.shellDir != wd {
		t.Errorf("deleted dir: shellDir %q, want %q", a.shellDir, wd)
	}
}
