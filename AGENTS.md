# Harness development

Harness is a standard-library-only Go coding agent distributed as a single static Linux binary.

- Keep the Harness process under 14 MB proportional set size (PSS), idle and busy. Measure external MCP processes separately. Start them on first use and stop them when idle.
- Run `scripts/memcheck.sh` after changes. The 360-call long-session test must stay under 8 MB peak Go heap.
- Benchmark features against HEAD with `scripts/bench.py "feature name"`. Run benchmarks and tests that execute model-issued shell commands on an isolated machine you control. Review measured costs before committing.
- Bound tool output and history growth. Stream encoded messages and session records. Avoid new dependencies and idle background work.
- Preserve the JSON CLI contract advertised by `harness version --json`. Keep the first `start` and last `done` events, stable field names, session locking, and cache-stable requests across processes.
- Keep tool and MCP processes detached from the terminal. The interactive `!cmd` escape deliberately uses the terminal. Project `.env` and `.mcp.json` files are never auto-loaded.
- Use `go test -race ./...` for MCP changes and `MD_FUZZ=1 go test ./internal/cli -run Streaming` for streaming Markdown changes.
