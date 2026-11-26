package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestLongSessionMemory drives the real agent loop against a fake model that keeps calling bash
// with maximum-size output, and fails if the Go heap ever exceeds the budget.
func TestLongSessionMemory(t *testing.T) {
	const steps, turns = 90, 4
	const heapBudget = 8 << 20

	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		i := n.Add(1)
		if i <= steps {
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"c%d\",\"function\":{\"name\":\"bash\",\"arguments\":\"{\\\"command\\\":\\\"seq 1 100000\\\"}\"}}]}}]}\n\n", i)
		} else {
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"}}]}\n\n")
		}
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer srv.Close()

	cfg := Config{APIKey: "x", BaseURL: srv.URL, Model: "fake", MaxTokens: 100, DataDir: t.TempDir(), ConfigDir: t.TempDir()}
	devnull, _ := os.Open(os.DevNull)
	stdout := os.Stdout
	os.Stdout = devnull
	defer func() { os.Stdout = stdout }()

	a := &Agent{cfg: &cfg, client: NewClient(&cfg), ui: &UI{}, session: newSession(&cfg, ""),
		system: Message{Role: "system", Content: "test"}}
	defer a.session.Close()

	var peak atomic.Uint64
	stop := make(chan struct{})
	go func() {
		var ms runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
				runtime.ReadMemStats(&ms)
				if ms.HeapInuse > peak.Load() {
					peak.Store(ms.HeapInuse)
				}
			}
		}
	}()

	tuneMemory()
	for turn := 0; turn < turns; turn++ {
		n.Store(0)
		if err := a.Turn(context.Background(), "go"); err != nil {
			t.Fatal(err)
		}
	}
	close(stop)

	toolBytes, pruned := 0, 0
	for _, m := range a.history {
		if m.Role == "tool" {
			toolBytes += len(m.Content)
			if m.Content == prunedStub {
				pruned++
			}
		}
	}
	st, _ := os.Stat(a.session.path)
	t.Logf("steps=%d history msgs=%d tool bytes in memory=%dKB pruned=%d session file=%dKB peak heap=%.1fMB",
		turns*steps, len(a.history), toolBytes>>10, pruned, st.Size()>>10, float64(peak.Load())/(1<<20))
	if peak.Load() > heapBudget {
		t.Fatalf("peak heap %.1fMB exceeds budget %dMB", float64(peak.Load())/(1<<20), heapBudget>>20)
	}
	if !strings.Contains(a.history[len(a.history)-1].Content, "done") {
		t.Fatal("agent did not finish")
	}
}

func TestPruneKeepsLatestTurn(t *testing.T) {
	big := strings.Repeat("x", 100<<10)
	var h []Message
	for i := 0; i < 10; i++ {
		h = append(h, Message{Role: "user", Content: "q"}, Message{Role: "tool", Content: big})
	}
	pruneToolOutputs(h, 512<<10, 256<<10)
	if h[len(h)-1].Content != big {
		t.Fatal("latest turn's tool output was pruned")
	}
	if h[1].Content != prunedStub {
		t.Fatal("oldest tool output was not pruned")
	}
}

func TestGlob(t *testing.T) {
	cases := []struct {
		pat, path string
		want      bool
	}{
		{"**/*.go", "main.go", true},
		{"**/*.go", "a/b/c.go", true},
		{"*.go", "a/b.go", false},
		{"src/*.{ts,tsx}", "src/x.tsx", true},
	}
	for _, c := range cases {
		re, err := globToRegexp(c.pat)
		if err != nil || re.MatchString(c.path) != c.want {
			t.Errorf("glob %q on %q: want %v", c.pat, c.path, c.want)
		}
	}
}
