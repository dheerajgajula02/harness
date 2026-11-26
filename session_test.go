package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestListSessions(t *testing.T) {
	cfg := &Config{DataDir: t.TempDir()}
	dir := sessionsDir(cfg)
	os.MkdirAll(dir, 0o700)
	odd := `/home/me/my "quoted" dir\x`
	write := func(id, cwd string) {
		b, _ := json.Marshal(sessionRecord{Meta: &SessionMeta{ID: id, Cwd: cwd, Title: id}})
		os.WriteFile(filepath.Join(dir, id+".jsonl"), append(b, '\n'), 0o600)
	}
	for i := 0; i < 5; i++ {
		write(fmt.Sprintf("20260101-00000%d", i), "/proj")
		write(fmt.Sprintf("20260102-00000%d", i), "/other")
	}
	write("20260103-000000", odd)
	os.WriteFile(filepath.Join(dir, "20260104-000000.jsonl"), []byte("not json"), 0o600)
	os.WriteFile(filepath.Join(dir, "20260105-000000.jsonl"), nil, 0o600)
	os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x\n"), 0o600)
	// Written by another tool with spaces after separators: must still be found.
	os.WriteFile(filepath.Join(dir, "20260101-000009.jsonl"),
		[]byte(`{"meta": {"id": "20260101-000009", "cwd": "/proj", "title": "spaced"}}`+"\n"), 0o600)
	// Newest first means most recently written: here, in the order of the names.
	ents, _ := os.ReadDir(dir)
	for _, e := range ents {
		if ts, err := time.Parse("20060102-150405", strings.TrimSuffix(e.Name(), ".jsonl")); err == nil {
			os.Chtimes(filepath.Join(dir, e.Name()), ts, ts)
		}
	}

	got := listSessions(cfg, "/proj", 10)
	if len(got) != 6 || got[0].ID != "20260101-000009" || got[5].ID != "20260101-000000" {
		t.Fatalf("cwd filter / newest-first order wrong: %+v", got)
	}
	if got := listSessions(cfg, "/proj", 2); len(got) != 2 || got[1].ID != "20260101-000004" {
		t.Fatalf("limit wrong: %+v", got)
	}
	if got := listSessions(cfg, odd, 10); len(got) != 1 || got[0].Cwd != odd {
		t.Fatalf("escaped cwd not matched: %+v", got)
	}
	if got := listSessions(cfg, "", 100); len(got) != 12 || got[0].ID != "20260103-000000" {
		t.Fatalf("all-directories listing wrong: %d %+v", len(got), got)
	}
	if got := listSessions(cfg, "/proj/sub", 10); len(got) != 0 {
		t.Fatalf("prefix of another cwd matched: %+v", got)
	}
}
