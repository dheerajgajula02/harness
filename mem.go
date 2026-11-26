package main

import (
	"bufio"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strconv"
	"strings"
)

// Memory budget: under half of jcode's leanest published footprint (27.8 MB PSS, 1 session).
const memBudgetKB = 14 * 1024

// The heap profiler is never used; disabling it early avoids its bucket tables.
var _ = func() bool { runtime.MemProfileRate = 0; return true }()

func tuneMemory() {
	// One P: the harness mostly waits on the network and subprocesses. Fewer Ps means
	// fewer OS threads, per-P caches and GC workers (~1.4 MB measured).
	if os.Getenv("GOMAXPROCS") == "" {
		runtime.GOMAXPROCS(1)
	}
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(50)
	}
	if os.Getenv("GOMEMLIMIT") == "" {
		debug.SetMemoryLimit(12 << 20)
	}
}

func procKB(file string, keys ...string) map[string]int {
	out := map[string]int{}
	f, err := os.Open(file)
	if err != nil {
		return out
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		for _, want := range keys {
			if k == want {
				fs := strings.Fields(v)
				if len(fs) > 0 {
					out[k], _ = strconv.Atoi(fs[0])
				}
			}
		}
	}
	return out
}

func memReport() string {
	r := procKB("/proc/self/smaps_rollup", "Pss", "Rss")
	s := procKB("/proc/self/status", "VmHWM")
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	status := "OK"
	if r["Pss"] > memBudgetKB {
		status = "OVER BUDGET"
	}
	return fmt.Sprintf("pss %.1f MB (budget %d MB, %s) | rss %.1f MB | peak rss %.1f MB | go heap %.1f MB | go sys %.1f MB",
		float64(r["Pss"])/1024, memBudgetKB/1024, status, float64(r["Rss"])/1024,
		float64(s["VmHWM"])/1024, float64(ms.HeapInuse)/(1<<20), float64(ms.Sys)/(1<<20))
}
