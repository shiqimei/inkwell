# Development rules (inkwell)

inkwell is a harness that finds work for coding agents: it builds watchers, writes proposals from their events, lets
the owner accept or reject them, and runs accepted work on agent backends (Claude Code, Codex, ...). It does not do
the coding itself. Read `DESIGN.md` before changing anything; `docs/DESIGN.html` is the same design with diagrams.

## Style

- Short, direct technical prose. No emojis or filler in code, commits or comments.
- Explain a non-trivial design as: problem, concrete example, solution, and why the solution is needed.
- When the user asks a question, answer it before editing.

## Code

- Go standard library only. Adding a dependency needs the user's approval.
- Read a file in full before changing it.
- Tag kinds of values with a field and switch on it (watcher kinds, proposal kinds, event sources); do not guess types
  from shape.
- Validate input only at trust boundaries: config files, ingest requests, agent output, backend output.
- Records are append-only JSONL; never rewrite earlier lines.
- Keep comments on why, not what.

## Commands

- `go run ./cmd/inkwell dev` runs inkwell on this repo and reloads it when the source changes; your edits here go
  live in the owner's running TUI as soon as they build. Keep every intermediate state building, or expect the
  owner to see the compiler error.

- `go vet ./... && go test ./...` after every code change; fix everything before committing.
- `gofmt -l .` must print nothing.
- Tests never call a real agent backend; use a scripted fake backend.

## Git

- Stage explicit paths; never `git add -A` when other sessions may share the tree.
- Message format: `{feat,fix,docs,chore}[(scope)]: <message>`.
- Never `git reset --hard`, `git clean -fd`, `git stash`, `git commit --no-verify` or force push.
- The earlier local-model-first version lives on `archive/local-llm-first`; don't merge from it.
