<p align="center"><img src="assets/logo.svg" width="128" alt="inkwell"></p>

# inkwell

A harness that finds work for coding agents.

Coding agents are good at doing work. What limits them is that every task has to pass through one person first:
someone has to **see it, think it through, and write it down**. inkwell builds **watchers** that turn feedback, CI,
crashes and in-code probes into events, writes **proposals** from them, and lets you accept or reject. Accepted work
runs on Claude Code, Codex and other backends. Your decisions are the only score: they decide which watchers survive,
and they accumulate in a **knowledge** bundle that holds the project's goals, taste and memory.

Status: milestones 1-5 (runner and TUI, sensing, knowledge, watchers by the agent, closed loop). The design is in [DESIGN.md](DESIGN.md), with diagrams in
[docs/DESIGN.html](docs/DESIGN.html). The earlier local-model-first version is on the
[`archive/local-llm-first`](https://github.com/shiqimei/inkwell/tree/archive/local-llm-first) branch.

## Install

```sh
go install github.com/shiqimei/inkwell/cmd/inkwell@latest
```

Runs go through [herdr-core](https://github.com/herdrdev/herdr-core): install `hc` and the agent CLIs you use
(`claude`, `codex`).

## Use

```sh
cd my-project
inkwell init        # inkwell.json and knowledge/charter.md: write the charter first
inkwell             # the TUI; it also runs the watchers and passes for this desk
```

Type a request and press Enter: it is accepted at once and runs on the default agent in a terminal hc keeps alive.
`@codex <request>` picks another agent. Runs keep going after you quit.

The rest happens on its own while the TUI (or `inkwell serve`) is open:

- **Watchers** turn the outside world into events. A watcher is one process, in any language, that loops and reports
  with `"$INKWELL" emit "$INKWELL_WATCHER" <text>` (or pipes lines into `... emit "$INKWELL_WATCHER" -`); inkwell
  drops what it has seen, keeps the process running in hc, restarts it if it exits, and tells the next pass how it
  ended. The first pass looks at the project and proposes the watchers it needs, code included. You can add one by
  hand: put a script in `watchers/<id>/` and run `inkwell watcher add -command "bash watch.sh" -purpose "..." <id>`.
  Set `listen` to also take events over HTTP (`POST /v1/ingest/<watcher>`, optional `ingestToken`).
- **Passes** think. New events (after a quiet minute), a fresh rejection, your edit to knowledge, or a periodic review
  wake one. The thinker (`claude -p` in plan mode by default) reads the project read-only and answers with
  proposals that cite their events, events attached to existing proposals, watcher changes, and knowledge.
- **You decide.** Accept (`a`) runs the proposal; reject (`r`) needs one line of why. Watcher proposals change the
  watcher set only when you accept them. You see `budget` proposals a day (it grows when you accept most of them and
  shrinks when you don't); the rest wait, ranked, and come up when there is room.
- **The loop closes.** Done work becomes `held` when its check passes or nothing comes back for `holdAfter`, and
  `recurred` (open again) when its problem shows up again. The Watchers view shows each watcher's acceptance, wrong
  fixes (rejections where the signal was right but the fix wasn't), held and recurred.
- **Knowledge** (`knowledge/`, an OKF bundle) holds the charter (yours), taste (learned from your decisions), and
  memory. Every rejection must become a Taste entry or an explained skip. Edit any entry by hand: the next pass is
  told what you changed.

| Key | Where | Does |
| --- | --- | --- |
| Enter | input | run the request (empty input: attach to the selected run) |
| ↑ ↓, Tab, 1-5 | anywhere / list | select, switch view (Proposals, Runs, Watchers, Knowledge, Events) |
| Esc | input | switch to list keys |
| a / r | list, Proposals | accept / reject (asks for the reason) |
| Enter, o | list | attach to the run (or the watcher's process); `ctrl+\` comes back |
| i, q | list | back to typing, quit |

`inkwell.json`:

```json
{
  "agents": {"claude": ["claude"], "codex": ["codex"]},
  "agent": "claude",
  "workdir": "../my-app",
  "thinker": ["claude", "-p", "--permission-mode", "plan"],
  "debounce": "30s", "maxWait": "5m", "review": "6h",
  "maxProposals": 5, "budget": 5, "holdAfter": "72h",
  "listen": "127.0.0.1:7714"
}
```

`workdir` is where runs and passes start (default: the desk). The thinker gets the prompt on stdin and prints its
answer; prompts and answers are kept in `.inkwell/passes/`. Every command works without the TUI: `inkwell help`.

## Develop

This repo is its own desk (`inkwell.json`, `knowledge/charter.md`; state in `.inkwell/`, ignored). Run it on itself
with hot reload:

```sh
go run ./cmd/inkwell dev
```

`inkwell dev` builds `cmd/inkwell` and runs the TUI on this repo. When Go source changes, whether you edited it or an
agent run did, it builds again: a failed build keeps the old version running and shows the compiler error at the
bottom; a good one restarts the TUI on the new binary in place, on the same view. If a pass is thinking, the reload
waits for it. Nothing is lost on a reload: state is in files, and runs and watchers keep running in hc. If the new code
crashes, `inkwell dev` stays up, prints the panic, and starts again on your next save. Ctrl+c quits.

Agent runs work in this same checkout, so their edits reload inkwell too: that is the bootstrap loop. Commit or stash
your own work before accepting a proposal, or set `workdir` in `inkwell.json` to a separate worktree.

## License

MIT
