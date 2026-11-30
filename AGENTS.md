# Development rules (inkwell)

inkwell is a demand-sensing harness: a local model watches a project's signals and writes proposals that coding
agents work on after the owner picks them. It does not do the coding itself.

## Style

- Short, direct technical prose. No emojis or filler in code, commits or comments.
- Explain a non-trivial design as: problem, concrete example, solution, and why the solution is needed.
- When the user asks a question, answer it before editing.

## Code

- Go standard library only. Adding a dependency needs the user's approval.
- Read a file in full before changing it.
- Tag kinds of values with a field and switch on it; do not guess types from shape.
- Validate input only at trust boundaries: config files, the model's tool arguments, server responses.
- Keep comments on why, not what.

## Cache invariants

The local server (oMLX on an M4 Pro: ~500 tok/s prefill, ~50 tok/s decode) is only usable for long sessions because
of its prefix cache. Every change must keep:

- **Append-only transcript.** Never edit, reorder or drop earlier messages. The only rewrite is compaction
  (`internal/agent/agent.go`), which replaces the whole transcript at once.
- **Stable head.** System prompt, tools and reasoning level are fixed for a session; `agent.HeadHash` starts a new
  session when they change. Nothing time-dependent goes into the system prompt (`sense.SystemPrompt`).
- **Replay what the server saw.** Reasoning goes back as `reasoning_content` exactly as received; a message is always
  serialized the same way.
- **Compaction on the warm prefix.** The summary request is the current transcript plus one user message, with the
  same tools.
- **Small tool results.** `tools.CapHead`/`CapTail`; bash spills full output to a file.
- **Follow the model's preferences.** Shape tools and formats to what the model does on its own (Inkling 2 Mini
  ignores a structured edit tool, but calls bash and read; it writes markdown well). Check changes with a live run.
- **Measure.** Every request's prompt, cached tokens, TTFT and decode rate go to `~/.inkwell/metrics.jsonl`.

## Commands

- `go vet ./... && go test ./...` after every code change; fix everything before committing.
- `gofmt -l .` must print nothing.
- Tests use `internal/testserver` (a scripted streaming server), never a real model server.
- Live check on Jarvis: cross-compile with `GOOS=darwin GOARCH=arm64 go build ./cmd/inkwell` and run `inkwell sense`
  against a desk there (oMLX on 127.0.0.1:8000).

## Git

- Stage explicit paths; never `git add -A` when other sessions may share the tree.
- Message format: `{feat,fix,docs,chore}[(scope)]: <message>`.
- Never `git reset --hard`, `git clean -fd`, `git stash`, `git commit --no-verify` or force push.
