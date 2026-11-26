#!/usr/bin/env bash
# Build and install harness to ~/.local/bin (override with PREFIX=/some/bin).
set -euo pipefail
cd "$(dirname "$0")"
PREFIX=${PREFIX:-$HOME/.local/bin}
./build.sh
mkdir -p "$PREFIX"
install -m 755 harness "$PREFIX/harness"
echo "installed $PREFIX/harness"
case ":$PATH:" in *":$PREFIX:"*) ;; *) echo "note: $PREFIX is not on your PATH" ;; esac
[ -f "${XDG_DATA_HOME:-$HOME/.local/share}/harness/auth.json" ] || echo "next: harness auth login"
