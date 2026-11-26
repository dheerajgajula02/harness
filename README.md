# Harness

Harness is a lightweight coding agent for Linux. Use it in a terminal or run it as a subprocess from your own app. It builds to one static Go binary, uses only the Go standard library, and connects to a model through an OpenAI-compatible streaming API.

## Download

Download the [Linux x86-64 binary](https://github.com/dheerajgajula02/harness/releases/latest/download/harness-linux-amd64) and the [SHA-256 checksums](https://github.com/dheerajgajula02/harness/releases/latest/download/SHA256SUMS) into the same directory, then run:

```sh
sha256sum -c SHA256SUMS
chmod +x harness-linux-amd64
./harness-linux-amd64 version
```

## Build from a specific revision

Install Git, Bash, and Go 1.26 or newer on Linux. The build uses only the Go standard library.

```sh
git clone https://github.com/dheerajgajula02/harness.git
cd harness
git checkout --detach v0.3.1
./build.sh
./harness version
```

Replace `v0.3.1` with a release tag or commit SHA to build that revision, or use `git switch main` to build the latest source. `./build.sh` writes the static binary to `./harness`. To install the revision you've checked out, run `./install.sh`. It installs to `~/.local/bin` by default, or to the directory specified by `PREFIX`.

### First run

```sh
./harness auth login
./harness
```

For a downloaded binary, use `./harness-linux-amd64` in those commands. Enter the base URL, API key, and model for an OpenAI-compatible provider with tool calling support. Login checks the provider's models endpoint and saves credentials locally with mode `0600`. Run `./harness models` to list models and `./harness --help` for CLI options.

### Working in a project

Start Harness in the project directory or pass `--cwd PATH`. Harness loads project instructions from `AGENTS.md`. The agent can read and edit files, search the project, and run shell commands. It runs with your account's permissions. Use an isolated environment for untrusted projects and `--readonly` for read-only inspection.

```sh
harness --readonly -p "Summarize the structure of this repository."
harness -c                       # Continue the latest session in this directory
harness sessions                 # List saved sessions
harness -s SESSION_ID            # Resume a particular session
harness --fork SESSION_ID        # Continue from a copy
```

In interactive mode, `/help` lists commands. Use `/models` to switch models, `/context` to inspect the next request, `/compact` to summarize older context, and `/mem` to see memory use. You can type while a turn runs and queue or steer the next input.

### Skills and tools

- Put a skill in `~/.config/harness/skills/NAME/SKILL.md` or `.harness/skills/NAME/SKILL.md` inside a project. Include a YAML header with its name and description. List skills with `harness skills`.
- Add a trusted MCP server with `harness mcp add NAME -- COMMAND ARG` for stdio or `harness mcp add NAME https://example.com/mcp` for Streamable HTTP. Use `harness mcp list` and `harness mcp refresh` to manage tool discovery. Servers connect or start on demand.
- Set `HARNESS_SEARXNG_URL` to enable web search through a SearXNG instance with JSON search enabled.

Settings and MCP definitions live under `${XDG_CONFIG_HOME:-~/.config}/harness/`. Provider credentials and JSONL session files live under `${XDG_DATA_HOME:-~/.local/share}/harness/`. Session files can contain prompts, model output, and tool results.

## Integrate Harness into an app

Run Harness as a child process, locally or over SSH. For headless provider setup, use `harness auth add NAME --base-url URL --model MODEL --key-stdin --default` and write the key to stdin. For ephemeral configuration, set `HARNESS_BASE_URL`, `HARNESS_API_KEY`, and `HARNESS_MODEL` in the child process environment.

```sh
harness version --json
printf '%s\n' 'Explain the top-level files.' |
  harness --json --readonly --session-id demo -p -
printf '%s\n' 'Which file should a new contributor read first?' |
  harness --json --readonly -s demo -p -
harness sessions --json
harness sessions show demo --json --tail 10
```

- Check `version --json` for feature flags before using optional capabilities.
- Read stdout as newline-delimited JSON. A run starts with `start` and ends with `done`. Read diagnostics from stderr. Use `done.status` and `done.error_code` for application state. A session lock prevents concurrent writers. Exit code 3 indicates that the session is in use.
- Use `--input jsonl --json` to keep one process open per session. Write one JSON object per line, such as `{"type":"user","text":"Explain this project"}`, `{"type":"cancel"}`, or `{"type":"compact"}`. Wait for `turn_done` before closing stdin. Closing stdin ends the process and cancels an active turn.
- For one-shot runs, send SIGINT to cancel. Keep the model, tools, and settings consistent across runs to help the provider reuse the prompt prefix.
- See [events.go](internal/cli/events.go), [input.go](internal/cli/input.go), and [sessions_cmd.go](internal/cli/sessions_cmd.go) for the protocol and session commands. [events_test.go](internal/cli/events_test.go) and [bottie_v2_test.go](internal/cli/bottie_v2_test.go) show how the contract is exercised.

## Performance

Recorded for the 0.3.1 release on a Linux container with one CPU and 512 MB RAM. Memory is proportional set size (PSS), which apportions shared pages across processes. External tool and MCP processes are measured separately.

| Metric | Harness | jcode baseline |
| --- | ---: | ---: |
| Idle PSS | 5.6 MB | 79.7 MB |
| Peak PSS during 60 large tool calls | 9.4 MB | 78.6 MB |
| Peak PSS during the same stress run with JSON events | 9.3 MB | — |
| Startup | 2 ms | 10 ms |
| Binary size | 5.9 MB | 163.4 MB |

A separate 360-tool-call regression test measured 2.3 MB peak Go heap against its 8 MB limit. The stress test uses a controlled model stub. Live-model timing and cache measurements for this run are unavailable because the provider rejected authentication. See [BENCHMARKS.md](BENCHMARKS.md) for the full results and measurement context.

## Contribute

Start with [AGENTS.md](AGENTS.md) for project conventions.

| Directory | Responsibility |
| --- | --- |
| [cmd/harness](cmd/harness) | Executable entry point |
| [internal/cli](internal/cli) | CLI commands, agent loop, provider requests, session storage, and integrations |
| [internal/transport](internal/transport) | Shared HTTP/1.1 client and TLS verification |
| [internal/markdown](internal/markdown) | Streaming Markdown parser and renderer |
| [internal/termwidth](internal/termwidth) | Terminal cell widths and generated Unicode tables |
| [internal/slash](internal/slash) | Slash-command definitions, help, and completion ranking |
| [scripts](scripts) and [bench](bench) | Build verification, benchmarks, and benchmark fixtures |

On an isolated Linux development machine, run `go test ./...` and `scripts/memcheck.sh`. The memory gate checks idle PSS against the 14 MB budget and runs the 360-tool-call heap test. It requires Python 3. Use `scripts/bench.py` for before-and-after measurements and set `BENCH_HOST` to an SSH sandbox you control. The harness builds on the controller and measured commands run on the sandbox.

## License

[MIT](LICENSE).
