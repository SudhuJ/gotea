# gotea

A terminal coding agent in Go. It connects any OpenAI-compatible model (local
Ollama by default) to built-in coding tools and to tools it **discovers at
runtime from MCP servers**, with a Cobra CLI, a Bubble Tea UI, and a built-in
**eval harness** that measures accuracy, cost and latency.

It ships as one static ~12 MB binary.

![gotea's terminal UI: a short exchange with qwen3:4b-instruct, and a status bar showing tokens, time to first token and frame render time](examples/resources/screenshot.png)

```
gotea                         interactive UI
gotea run "fix the tests"     one-shot, scriptable (--json for machine output)
gotea mcp list                connect to MCP servers and show discovered tools
gotea eval                    run the eval suite, write JSON + markdown reports
```

## Results

Measured on one laptop (8 threads, 11 GB RAM, GTX 1650 4 GB), Linux,
2026-12-13. Raw data: `bench/results/`, `eval/results/` (git-ignored;
regenerate with the commands at the end).

### Runtime cost vs. OpenCode

`go run ./bench --a ./gotea --b ~/.opencode/bin/opencode`

| metric | gotea (Go) | OpenCode 1.18.35 (TypeScript/Bun) |
|---|---|---|
| binary size | 11.9 MB, static | 177 MB |
| cold start, `--version` (p50 of 20) | 2.1 ms | 516 ms |
| cold start peak RSS | 14.5 MB | 191 MB |
| interactive UI first paint | 22 ms | 919 ms |
| idle UI memory (process tree RSS) | 23 MB | 522 MB |

The UI runs in a pseudo-terminal that answers colour and cursor queries the
way a real terminal does. Without that, any Bubble Tea v1 program waits out
termenv's 5 s query timeout, and the benchmark would measure the harness
instead of the program.

### UI render time

`make bench-ui`: a 200-exchange conversation (about 800 rendered blocks)
with tokens streaming in. One frame is the `Update` that appends a token and
rebuilds the viewport, plus `View`: **p50 0.74 ms, p99 1.13 ms** over 500
frames, 14× under a 60 fps budget.

### Agent accuracy (local `qwen3:4b-instruct` via Ollama, 4096-token context)

`./gotea eval --runs 3 --timeout 3m --max-steps 15`: 15 coding tasks × 3 runs.

| | first version | + edit/context fixes | + error hints (current) |
|---|---|---|---|
| pass rate | 10/15 (1 run) | 34/45 (76%) | **40/45 (89%)** |
| · read / trap | | 14/15 · 3/3 | 13/15 · 3/3 |
| · edit / verify | | 11/18 · 6/9 | 15/18 · 9/9 |
| tool error rate | 20% | 8% | 8% |
| latency p50 / p95 | | 18 s / 3 m | 19 s / 1.5 m |

In the current version, 10 of the 15 tasks pass 3/3. `doc-comment`,
`create-notes` and `rename-func` pass 2/3. `module-name` passes 1/3: twice
the model listed the directory and then guessed a module path instead of
reading `go.mod`. It passed 3/3 in the previous run, so this is likely
run-to-run noise.

**MCP tool use** (`make eval-mcp`, demo server `examples/talentmcp`): 3/3,
13 s median, 1 tool call per task.

**How the eval shaped the agent.** Each change came from reading the
transcripts of failed runs, and most of them went into the tools, not the
prompt:

1. *Edits.* Every early edit failure was the model sending the whole file
   as `old_string` with one slip (spaces for tabs, a dropped line), then
   retrying the same call after a bare "not found". `edit_file` now accepts
   a unique whitespace-insensitive match that keeps the file's indentation.
   On failure it says where the snippet diverges, and for an ambiguous
   snippet it lists each match with the line above it. It also refuses to
   overwrite a file through an empty `old_string`, after the model wiped
   `go.mod` that way.
2. *Context.* Ollama was **silently truncating** prompts at 4096 tokens,
   dropping the system prompt and the task. The agent now estimates request
   size (with a bytes-per-token ratio calibrated from reported usage) and
   elides the oldest tool outputs first.
3. *Misleading tool output.* `rename-func` failed every run because the
   model searched for callers with a glob that excluded them (`*.go` in a
   Python project), got "no matches", and stopped. `grep` now says how many
   files a glob skipped. `fix-go-bug` failed every run because
   `go test pkg/x_test.go` fails with `undefined: Add` even when the code is
   right, and the model kept "fixing" it. `bash` now adds a hint for that
   mistake. Prompt rules alone fixed these only some of the time. Both tasks
   went from 0/3 to 3/3 and 2/3.

Caveats: the first figure is a single run, the suite is small (15 tasks),
and one task moved between runs with no related change, so differences of a
few tasks are within noise. See [DESIGN.md](DESIGN.md) for the reasoning
behind each change.

## Architecture

```
cmd/            Cobra commands: root (TUI), run, mcp list, eval
internal/agent  the tool-calling loop (no terminal code; emits events)
internal/tools  Tool type, registry, built-ins (read_file, list_dir, grep, edit_file, bash)
internal/mcp    stdio MCP client: connect, discover tools, adapt to tools.Tool
internal/tui    Bubble Tea UI
internal/eval   eval harness: fixtures, deterministic checks, reports
bench/          runtime benchmark vs. other agent CLIs
examples/talentmcp  demo MCP server (sample candidate data)
```

**One tool shape.** Built-in tools and MCP tools are both `tools.Tool`
(name, JSON schema, `Run(ctx, args)`). MCP tools are namespaced
`server__tool` and need approval unless the server marks them read-only. The
agent never knows where a tool came from.

**The loop** (`internal/agent`). Stream the model's reply; if it requests
tools, run them and send the results back; stop when it answers with no tool
calls or hits `--max-steps`. Details that matter:

- Tool calls in one response **run concurrently** (one goroutine each,
  per-call timeout). Results are stored by index, so they go back to the
  model in the order it asked, however the goroutines finish.
- Approval for mutating tools is asked **before** the batch starts, one call
  at a time, so the UI never shows two prompts at once.
- Every tool call always gets a reply message, even on error or Ctrl-C,
  because the API rejects a tool call without one.
- Bad arguments, unknown tools, panics and denials become error *results*
  the model can read and recover from, not crashes.
- Streaming handles both OpenAI-style fragmented tool-call arguments and
  Ollama-style whole calls; `<think>` blocks are split out of the answer.

**Concurrency elsewhere.** MCP servers start in parallel (startup costs the
slowest server, not the sum); `grep` fans files out to one goroutine per CPU;
the UI receives agent events from a background goroutine via `Program.Send`
and never blocks in `Update`.

**UI rendering.** Each message caches its rendered string; while a reply
streams in, only the streaming block is re-wrapped. The UI records each
frame's render time (see `/stats`).

**Evals** (`internal/eval`, `eval/tasks.yaml`). 15 tasks in four categories:
*read* (answer from the files), *edit*, *verify* (must run code), *trap*
(hallucination). Each attempt runs in a fresh copy of a fixture repo and is
graded by deterministic checks: answer substrings and regexes, file contents,
and shell commands such as `go test ./...`. There is no LLM judge. Two tests
keep the suite honest: an oracle that solves every task must pass all of them,
and a do-nothing agent must fail all of them. Any other agent CLI can be
evaluated on the same tasks with `--agent-cmd`.

## Usage

```sh
make build                         # static binary ./gotea
ollama pull qwen3:4b-instruct      # default model
./gotea                            # chat in the current directory
./gotea run -y "add a Max function to mathx and test it" -C path/to/repo
```

Configuration: `~/.config/gotea/config.json` (or `--config`), then the
environment variables `LLM_BASE_URL`, `LLM_MODEL` and `LLM_API_KEY`, then flags.

```json
{
  "model": "qwen3:4b-instruct",
  "base_url": "http://localhost:11434/v1",
  "mcpServers": {
    "talent": { "command": "./talentmcp" },
    "fs": { "command": "npx", "args": ["-y", "@modelcontextprotocol/server-filesystem", "."] }
  }
}
```

To use OpenAI instead: `LLM_BASE_URL=https://api.openai.com/v1 LLM_API_KEY=sk-... ./gotea -m gpt-4.1-mini`.

Safety: file tools can't leave the workspace root (`-C`). `edit_file`,
`bash` and non-read-only MCP tools ask first unless `--yes` is set. Without a
terminal, `run` denies them. `bash` is **not sandboxed**: it runs with your
user's permissions.

## Reproducing the numbers

```sh
make test       # unit tests, incl. fake-LLM loop test and in-memory MCP test
make bench-ui   # TUI frame time, 200-exchange conversation, token streaming
make bench      # binary size, cold start, TUI first paint, idle RSS vs OpenCode
make eval       # 15 coding tasks
make eval-mcp   # 3 MCP tool-use tasks against the demo server

# the same tasks with OpenCode on the same local model:
OPENCODE_CONFIG=eval/opencode-ollama.json ./gotea eval --label opencode \
  --agent-cmd 'opencode run -m ollama/qwen3:4b-instruct {prompt}'
```
