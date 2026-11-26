#!/usr/bin/env bash
# Static, stripped build. Works on any Linux of the same arch with no shared libraries needed.
set -euo pipefail
cd "$(dirname "$0")"
CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o harness ./cmd/harness
ls -lh harness | awk '{print "built harness (" $5 ")"}'
