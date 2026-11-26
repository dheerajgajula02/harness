#!/usr/bin/env bash
# Memory gate. Run after every feature: builds, runs the long-session heap test,
# then measures idle PSS of the real binary in a pseudo-terminal and fails if over budget.
set -euo pipefail
cd "$(dirname "$0")/.."
BUDGET_MB=${BUDGET_MB:-14}

./build.sh
go test -count=1 -run 'TestLongSessionMemory' -v ./internal/cli | grep -E 'peak heap|^(ok|FAIL|---)'

pss=$(python3 -u scripts/measure_pty.py --times 3,10 ./harness | sed -nE 's/^RESULT pss_mb=([0-9.]+).*/\1/p')
echo "idle pss: ${pss} MB (budget ${BUDGET_MB} MB; jcode idle on this machine: 70.7 MB)"
awk -v p="$pss" -v b="$BUDGET_MB" 'BEGIN { exit !(p != "" && p+0 < b+0) }' || { echo "FAIL: over budget"; exit 1; }
echo "PASS"
