<p align="center"><img src="assets/logo.svg" width="128" alt="inkwell"></p>

# inkwell

Demand sensing for coding agents, on a local model.

Coding agents are good at doing work. What limits them is that every task has to pass through one person first:
someone has to **see it, think it through, and write it down**. Meanwhile demand is everywhere: user feedback,
complaints in Discord, crash reports, red CI, falling metrics, stale dependencies.

inkwell sits between those signals and your coding agents. It reads what is new in each source, tells demand from
noise using your project's charter, and writes proposals with the signal that triggered them. You pick (accept or
reject with one line of why); coding agents (Claude Code, Codex, ...) do the work. Rejection reasons flow back into
the next pass, so proposals fit your taste better over time.

It is built for a local model from the start. Watching signals all day costs nothing in tokens on your own machine,
and inkwell keeps the server's prefix cache warm so each pass only prefills what is new.

Background: [Demand Isn't Scarce. Saying It Is.](https://shiqimei.github.io/posts/demand-is-not-the-bottleneck)

## Install

```sh
go install github.com/shiqimei/inkwell/cmd/inkwell@latest
```

Requires an OpenAI-compatible server. Defaults: oMLX at `http://127.0.0.1:8000/v1`, model
`Inkling-2-Mini-oQ4e-mtp`, API key from `~/.omlx/api-key`. Override in `~/.inkwell/config.json`
(`baseUrl`, `model`, `apiKey`/`apiKeyFile`, `thinking`, `compactAt`, `maxOutputTokens`, `toolOutput`, `maxTurns`)
or with `INKWELL_BASE_URL`, `INKWELL_MODEL`, `INKWELL_API_KEY`, `INKWELL_THINKING`, `INKWELL_COMPACT_AT`.

## Interactive mode

`inkwell` with no command (or `inkwell chat`, or `inkwell "<first prompt>"`) is a plain inline terminal agent with
`read` and `bash`, for direct requests in a directory. It reads `AGENTS.md` (or `CLAUDE.md`) from the working
directory into its system prompt, keeps one session file per directory under `~/.inkwell/sessions/`, and `-c`
continues the latest one.

- Pasted text stays one request: bracketed paste is on, and only Enter outside a paste submits.
- Esc or ctrl+c stops a running turn; ctrl+c on an empty line twice, ctrl+d or `/exit` quits. A request typed
  while a turn runs is queued for after it.
- It reports its state to the terminal with OSC 7501 (`state=working|idle|error:app=inkwell`), the status protocol
  that herdr-core and Fennec read, so a scheduler sees when a turn ends.

## A desk

A desk is one project's setup: a directory with two files.

`CHARTER.md`: who this is for, what matters, what we won't do. It does not need to be precise; the signals decide
what happens next.

`inkwell.json`:

```json
{
  "sources": [
    {"name": "issues", "command": "gh issue list --limit 50 --json number,title,updatedAt --jq '.[] | \"#\\(.number) \\(.title) \\(.updatedAt)\"'"},
    {"name": "crashes", "command": "tail -n 200 /var/log/app/crashes.log", "maxNew": 30}
  ],
  "workdir": "../my-app",
  "submit": "gh issue create --title \"$INKWELL_PROPOSAL_TITLE\" --label proposed --body-file -",
  "every": "30m"
}
```

- A **source** is a shell command that prints one event per line. inkwell remembers which lines it has shown, so a
  command can print the same list every time and only changed or new lines reach the model. `maxNew` (default 50)
  caps one source per pass; the rest wait for the next pass. `timeoutSeconds` defaults to 120.
- `workdir` (default: the desk) is where the model looks around with `read` and `bash` to confirm a signal, usually
  the project's checkout. The prompt tells it not to change files, but bash is not sandboxed: run inkwell as a user
  that may only read the checkout if that matters.
- `submit` (optional) runs once per new proposal, with the proposal's markdown on stdin and `INKWELL_PROPOSAL_ID`,
  `INKWELL_PROPOSAL_TITLE`, `INKWELL_PROPOSAL_FILE` set. Use it to file proposals where you pick: a queue, an issue
  tracker.

`inkwell init [dir]` writes both files as a starting point.

## Commands

```
inkwell sense [-d dir]              one pass: gather new events, write proposals
inkwell watch [-d dir] [-every 30m] a pass, sleep, repeat
inkwell list [-d dir] [-all]        open proposals (-all: everything, with decisions)
inkwell show [-d dir] <id>
inkwell accept [-d dir] <id> [note]
inkwell reject [-d dir] <id> <reason>
```

Flags go before the id. A pass with no new events and no new decisions does not call the model.

## How a pass works

1. Run every source; keep the lines not seen before.
2. Append one user message to the desk's session: the new events, the owner's decisions since the last pass, and
   the acceptance rate. If acceptance drops below 30% (after 5 decisions) the pass asks for at most one proposal.
3. The model may run commands to confirm a signal, then answers with proposals:

   ```
   ## Proposal: <title>
   Signal: <source and the exact events>
   Why: <why it matters under the charter>
   Task: <what a coding agent should do and how to verify>
   ```

   A proposal without a signal or a task is dropped: no signal, no proposal.
4. Proposals get ids (`P-0001`), are written to `.inkwell/proposals/` and the ledger `.inkwell/proposals.jsonl`,
   and are submitted. Only then are the events marked seen.

State lives in `.inkwell/` in the desk (session, seen events, ledger). Per-request metrics (prompt size, cached
tokens, time to first token, decode rate) go to `~/.inkwell/metrics.jsonl` and to stderr.

## Keeping a local model fast

A local server prefills slowly (oMLX on an M4 Pro: ~500 tok/s), so a cold 128k prompt takes minutes while appending
1k tokens to a warm prefix takes seconds. inkwell keeps one long-lived session per desk and never breaks its prefix:

- The transcript is append-only. Each pass appends; nothing earlier is edited.
- The head (system prompt with charter and source list, tool set, reasoning level) is fixed. The clock goes in the
  pass message, never the system prompt. Editing the charter or sources starts a new session.
- Reasoning is replayed exactly as received (`reasoning_content`).
- Compaction asks for the summary on the warm transcript, then carries the full proposal history (ids, status,
  owner notes) into the new transcript so deduplication and taste survive.
- Tool results are capped (200 lines / 8 KB); long command output is saved to a file the model can page through.

## Logo

`assets/logo.svg` (app icon on paper), `assets/mark.svg` (the mark alone) and `assets/mark-mono.svg` (one color):
a fountain-pen nib in ink indigo whose breather hole is an eye, writing one stroke. See it, think it through,
write it down.

## License

MIT
