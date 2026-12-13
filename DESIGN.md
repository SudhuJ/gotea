# gotea design

This document explains how gotea is built and why. The README covers usage
and results.

## Goals

1. **A real tool-calling agent.** It should read, search, edit and run code,
   and call tools from any MCP server, finding them at runtime rather than at
   compile time.
2. **Cheap to run.** Instant startup, low memory and fast rendering, measured
   against a TypeScript agent CLI (OpenCode) rather than claimed.
3. **Measurably correct.** Agent changes are judged by an eval suite that
   reports accuracy, latency, tokens and tool errors, not by trying a few
   prompts.
4. **Works on a laptop.** The default is a 4B local model on a 4 GB GPU
   through Ollama. Any OpenAI-compatible endpoint also works.

Out of scope for now: RAG over a codebase, sandboxing, saving sessions, and
multiple agents.

## Overview

```
              ┌───────────── cmd/ (Cobra) ─────────────┐
              │  gotea   run   mcp list   eval          │
              └────┬──────────┬───────────────┬────────┘
                   │          │               │
            internal/tui      │         internal/eval
            (Bubble Tea)      │      (fixtures, checks, reports)
                   │ events   │ events        │ clones per attempt
                   ▼          ▼               ▼
              ┌──────────── internal/agent ────────────┐
              │ stream → tool calls → run concurrently │
              │ → results → repeat; context budgeting  │
              └───────┬──────────────────────┬─────────┘
                      │ OpenAI-compatible    │ tools.Registry
                      ▼ chat completions     ▼
              Ollama / OpenAI /        ┌─────┴──────────────┐
              any compatible server    │ built-ins │ MCP     │
                                       │ (tools)   │ (mcp)   │
                                       └───────────┴────┬────┘
                                                        │ stdio
                                                   MCP servers
```

| package | responsibility |
|---|---|
| `cmd` | flags, config, wiring a session together; no logic of its own |
| `internal/agent` | the loop; knows nothing about terminals |
| `internal/tools` | `Tool` type, registry, built-in tools |
| `internal/mcp` | connect to MCP servers, adapt their tools to `tools.Tool` |
| `internal/tui` | Bubble Tea UI |
| `internal/eval` | task suite, runners, grading, reports |
| `internal/config` | config file, environment, defaults |
| `bench` | runtime benchmark against other agent CLIs |

The dependencies point one way: `cmd` → `tui`/`eval` → `agent` → `tools`
← `mcp`. The agent reports what it is doing as **events** (`TextDelta`,
`ToolCallStart`, `ToolCallEnd`, `StepDone`, `ContextTrimmed`, …) through a
callback. The TUI, the `run --json` mode and the eval harness are all just
different consumers of those events.

## The agent loop

`Agent.Send(ctx, input, emit)`:

1. Append the user message.
2. **Fit the context** (see below).
3. Stream a chat completion. Text goes out as it arrives. Tool-call
   fragments are put back together by index, since OpenAI streams arguments
   in pieces and Ollama sends whole calls. `<think>…</think>` is split into
   reasoning events, including tags cut across chunk boundaries.
4. Use the reported token usage to calibrate the token estimate.
5. If there are no tool calls, stop. Otherwise run them and go back to 2,
   stopping after `MaxSteps` (default 25).

Decisions in the loop:

- **Tool calls in one reply run concurrently.** There is one goroutine per
  call (`sync.WaitGroup.Go`), each with its own timeout (default 2 min).
  Results go into a slice by index, so the model gets them back in the order
  it asked, however the goroutines finish. The prompt tells the model to
  batch independent lookups so that this parallelism gets used.
- **Approval comes before execution, one call at a time.** Running approvals
  in parallel would show several prompts at once, and approving halfway
  through a batch would let some writes run before you had seen the rest.
- **Every tool call gets a reply.** OpenAI-style APIs reject a conversation
  where a tool call has no matching tool message. A denial, unknown tool,
  invalid JSON, timeout, panic (recovered in `safeRun`) or Ctrl-C each
  becomes an error *result* the model can read and react to, never a crash
  or a broken history.
- **No framework.** The loop is about 300 lines over `openai-go`. An agent
  framework would hide exactly the parts this project is meant to show and
  tune: streaming, concurrency, context handling and error recovery.

### Context budgeting

Ollama defaults to a 4096-token context. When a prompt is too long it
**silently drops the beginning**, which is the system prompt and the task.
The eval found this: the model would forget what it was asked to do halfway
through a task.

Before each request the agent estimates the prompt size as JSON bytes divided
by a bytes-per-token ratio. The ratio starts at a conservative 3 and is
recalibrated from each response's `prompt_tokens`. If the estimate is over
budget (the context size minus 1024 tokens kept for the reply), the oldest
tool outputs are replaced with a placeholder that tells the model to call
the tool again if it needs that output. The system prompt, the task, the
model's own messages and the newest tool results are never removed.

Why this approach: tool outputs are most of the history and can always be
fetched again. Summarising with the model would cost an extra call on a slow
local model, and a real tokenizer would tie gotea to one model family. A
`ContextTrimmed` event makes the trimming visible.

The budget is 4096 automatically for Ollama URLs (or `OLLAMA_CONTEXT_LENGTH`
if set) and unlimited otherwise. `--context` overrides it.

### System prompt

The system prompt is kept short on purpose: a 4B model follows a few
concrete rules better than a long policy, and every token is paid on every
request. Each rule exists because the eval showed a specific failure:

- Read before answering or editing, so the model doesn't answer from memory.
- Use a short `old_string` copied from the file. Whole-file `old_string`
  values were the main cause of failed edits.
- Don't repeat a failing call.
- Act in the same reply instead of announcing what you will do.
- Batch independent lookups.
- Verify changes, running tests on whole packages and never on single test
  files.
- Grep the whole project before and after renaming a name.

## Tools

```go
type Tool struct {
    Name, Description string
    Schema   map[string]any            // JSON Schema for the arguments
    Mutating bool                      // needs approval
    Source   string                    // "builtin" or the MCP server name
    Run      func(ctx context.Context, args json.RawMessage) (string, error)
}
```

**One shape for every tool.** Built-in tools and MCP tools are the same type
in the same `Registry`, so the agent never knows where a tool came from.
Built-in schemas are generated from Go structs (`SchemaFor[T]`) and decoded
by a generic adapter (`typed[T]`), so a schema always matches what its tool
decodes.

Built-in tools and their main choices:

| tool | notes |
|---|---|
| `read_file` | offset and limit for large files; refuses binary files |
| `list_dir` | depth-limited, skips `.git` and `node_modules`, capped at 500 entries |
| `grep` | Go regexp, one worker per CPU, sorted results, capped at 200 hits; accepts several globs (`*.go,*.py`) |
| `edit_file` | exact match, else a unique whitespace-insensitive match (see below); an empty `old_string` only creates new files |
| `bash` | runs in the workspace in its own process group, so a timeout kills the whole pipeline; reports the exit code and hints for known command mistakes |

All file tools resolve paths inside the workspace root and refuse to leave
it. Output is capped at 24 KiB, keeping the start and the end (where errors
and summaries usually are).

**Forgiving edits.** In the first eval run, every failed edit had the same
cause: the model copied a large `old_string` with one slip, such as spaces
for tabs or a dropped blank line, and then retried the same call after a
bare "not found". `edit_file` now:

1. tries an exact match, which must be unique;
2. otherwise tries a line-by-line match that ignores whitespace, which must
   also be unique, and re-indents the new text to match the file;
3. otherwise reports where the snippet stops matching ("matches for 3 lines,
   then old_string has X but the file has Y") and suggests a smaller
   snippet;
4. if the snippet matches more than once, lists each match with the line
   above it (`line 4, below "func Add(a, b int) int {"`). A bare "matches 2
   places" made the model retry the same edit.

Together with the prompt rule, this cut the tool error rate from 20% to 8%.
An empty `old_string` on an existing file is refused, because the eval
caught the model wiping `go.mod` that way.

**Errors that say what to do next.** The same idea applies to the other
tools. Two failures that happened every run were caused by tool output that
was technically correct but misleading:

- *Renames that missed callers.* The model searched for the old name with a
  wrong or too-narrow glob (`*.go` in a Python project, or a single file),
  got "no matches", and decided there were no other callers. When a glob
  hides files, `grep` now says how many it skipped and suggests searching
  without the glob.
- *Fixing code that wasn't broken.* `go test pkg/x_test.go` compiles only
  that file, so it fails with `undefined: Add` even when the code is
  correct, and the model kept "fixing" it until it ran out of steps. When a
  command fails, `bash` checks for this mistake (and for a relative package
  path without `./`) and adds a one-line hint.

Prompt rules for both cases helped only some of the time. Making the tool
output itself point to the fix was more reliable.

## MCP

Built on the official `modelcontextprotocol/go-sdk`, over stdio.

- **Discovery at runtime.** Each configured server is started as a
  subprocess. The client initialises a session, lists the server's tools and
  wraps each one as a `tools.Tool` whose `Run` calls `CallTool`. Nothing
  about a server's tools is known at compile time.
- **Concurrent startup with partial failure.** Servers connect in parallel
  under one timeout, so startup takes as long as the slowest server, not the
  sum of all of them. A server that fails is reported (`mcp list` shows
  `FAILED`) and the rest are still used.
- **Naming.** Tools are named `server__tool`, cleaned up to the characters
  OpenAI accepts and limited to 64 characters, so two servers can each have
  a `search` tool.
- **Safe by default.** An MCP tool needs approval unless the server marks it
  `readOnlyHint`.
- **Defensive schemas.** Missing `type` or `properties` are filled in,
  because some OpenAI-compatible servers reject them.
- Each server's stderr goes to `~/.cache/gotea/mcp-<name>.log` rather than
  over the UI.

`examples/talentmcp` is a small demo server with two read-only tools over
sample candidate data, used by the MCP eval.

## Terminal UI

Bubble Tea v1, Bubbles (viewport, textarea, spinner) and Lip Gloss.

- **The UI never blocks.** The agent runs in its own goroutine and sends
  events into the program with `Program.Send`. `Update` only changes state.
  An approval is a message carrying a reply channel, so the agent goroutine
  waits on the channel and the UI keeps running.
- **Rendering is cached.** Each message block caches its rendered and
  wrapped string, and is re-rendered only when it changes or the terminal
  width changes. While a reply streams, only that one block is re-wrapped.
  A 200-exchange conversation renders a frame in 0.74 ms at p50 and 1.13 ms
  at p99.
- **Instrumented.** Every frame's render time is recorded. `/stats` and the
  status bar show it, and `GOTEA_FRAME_LOG` writes the timings to a file.
- **Interruptible.** Esc cancels the current turn's context. Pending tool
  calls still get error results, so the conversation can continue.

## Evals

The eval suite is how agent changes are judged.

- **Tasks** (`eval/tasks.yaml`): 15 tasks in four categories. *read* tasks
  answer questions from the files, *edit* tasks change code, *verify* tasks
  must run code, and *trap* tasks ask about things that don't exist, to catch
  made-up answers. There are 3 more MCP tasks in `eval/mcp/`.
- **Isolation.** Every attempt runs in a fresh temporary copy of a fixture
  repository, with a fresh agent and registry.
- **Grading is deterministic, with no LLM judge.** Checks look for
  substrings or regexes in the answer, check file contents, or run a shell
  command (such as `go test ./...`) that must succeed. Some checks guard
  against shortcuts, for example by requiring that the test file is
  unchanged.
- **Testing the suite itself.** An oracle runner that applies known
  solutions must pass every task, and a runner that does nothing must fail
  every one. This catches checks that are too strict or too loose.
- **Metrics.** The report gives the pass rate overall, by category and by
  task over N runs, the tool error rate, p50 and p95 latency, time to first
  token, tokens, and cost if prices are given. It is written as JSON and
  Markdown to `eval/results/`.
- **Any agent.** `--agent-cmd` runs an external CLI (for example OpenCode)
  on the same tasks and checks.

## Performance

| choice | effect |
|---|---|
| Go, `CGO_ENABLED=0`, `-trimpath -s -w` | one 12 MB static binary with nothing to install |
| no runtime start-up work beyond flag parsing | 2 ms cold start |
| no JS runtime, no bundled UI framework | 23 MB idle memory, against 522 MB for OpenCode |
| cached block rendering | sub-2 ms frames on long conversations |
| goroutines for tools, MCP startup and grep | wall time is the slowest task, not the sum |

`bench/` measures these against another binary: size, cold start (p50 of
20), peak memory, TUI first paint in a pseudo-terminal, and idle memory of
the whole process tree. A first measurement showed a 5 s first paint. The
cause was Bubble Tea v1 querying the terminal's background colour at start
and waiting for a reply that the test terminal never sent. The benchmark's
pseudo-terminal now answers the colour and cursor queries the way a real
terminal does.

## Model choice

The default model is `qwen3:4b-instruct` on Ollama. The `qwen3:4b` tag always
reasons before answering, even with thinking disabled. That took minutes per
task and used up the context window, while the instruct variant answers an
MCP query in about 15 s. Any OpenAI-compatible endpoint can be used
(`--base-url`, `-m`, `LLM_*` environment variables). `--think` keeps
reasoning visible for models that produce it.

## Safety

- File tools can't leave the workspace root (`-C`).
- `edit_file`, `bash` and non-read-only MCP tools ask for approval unless
  `--yes` is set. Without a terminal, `run` denies them.
- `bash` is **not sandboxed**: it runs with your user's permissions. A
  container or namespace sandbox is the obvious next step.
- API keys come from the config file or environment and are never logged.

## Known limitations and next steps

- No retrieval over large codebases. The agent explores with
  `grep`/`list_dir`, which works for small repositories but uses a lot of
  context on large ones.
- The token estimate is approximate. It is calibrated per session but can be
  off for the first request.
- Only stdio MCP; no HTTP or SSE transport yet.
- No session persistence or resume.
- The eval suite is small (18 tasks), so pass rates are noisy. Report
  results over several runs.
- No fair accuracy comparison with OpenCode yet. Its system prompt doesn't
  fit in a 4096-token context, so a fair run needs a bigger context for both
  agents.
