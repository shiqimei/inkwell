# inkwell design

inkwell is a harness that finds work for coding agents. It builds and runs **watchers** that turn the outside world
into events, writes **proposals** from those events, lets the owner accept or reject them, and hands accepted work
to an agent backend (Claude Code, Codex, ...). The owner's decisions are the only score in the system. They decide
which watchers survive, and they accumulate in a **knowledge** bundle that holds the project's goals, taste and
memory.

Background: [Demand Isn't Scarce. Saying It Is.](https://shiqimei.github.io/posts/demand-is-not-the-bottleneck)

## Problem

Coding agents are good at doing work. Before any work reaches them, someone has to **see it, think it through and
write it down**. Demand is everywhere (user feedback, red CI, crashes, slow pages, stale dependencies), but every
task squeezes through one person's attention.

Connecting an agent to signal sources does not fix this by itself. The three steps move to the agent, and the usual
tools for them do not work:

- **Timers and event triggers only decide when to wake up.** Someone still writes "if X then do Y". A trigger rule is
  a demand written in advance, so it goes through the same person.
- **A fixed threshold for "worth doing" can't be written down.** People can't state theirs either; they rank.
- **Agents work open loop.** An agent fixes the slow list refresh, says "resolved", and never learns that the fix
  did not hold. Two days later the owner hits the same bug and writes the request again (Fennec FEN-60, then
  FEN-234).
- **Taste has nowhere to live.** A rejection reason is read once and forgotten.

## Core idea

Treat the agent like a new hire, not a rules engine. You don't write if-then rules for a new hire. You give them
accounts, tell them what matters, and correct them by reacting to what they suggest. Over time they learn what to
look at and what is worth doing.

inkwell makes that loop explicit:

1. It **builds watchers**: connect Discord, CI and crash reporting; add timing probes, benchmarks and data checks to
   the code.
2. Watchers produce **events**. inkwell writes **proposals** from them, and every proposal names the events, and so
   the watchers, it came from.
3. The owner **accepts or rejects**, with one line of why when rejecting. Acceptance is decided by the owner and by
   nothing else.
4. inkwell **tunes watchers by their acceptance**. A watcher whose proposals get accepted gets more attention. A
   noisy one gets retuned, judged differently or retired. Where nothing is watching, it proposes a new watcher.
5. Every rejection reason and every result goes into **knowledge**. Over time knowledge holds the project's goals,
   taste and memory, and it is what drives the agent to create, maintain and retire watchers.

The learning target is not "which proposal will the owner accept" but "where to look and what counts as a
problem". Taste ends up in the watcher set and in knowledge, where the owner can read and edit it.

## Primitives

```
  watcher ──emits──▶ event ──cited by──▶ proposal ──owner decides──▶ run (agent backend)
     ▲                                       │                          │
     │                                acceptance per watcher            │ result, check
     └──── knowledge (goal · taste · memory) ◀──────────────────────────┘
```

### Watcher

The core of the harness: a process that keeps looking at one part of the world and reports what it sees. The agent
writes it, in whatever language fits (bash, Python, Node, Go); inkwell owns no monitoring logic of its own. It only
keeps the process running and gives it one way to report: the ingest interface.

| Field | Meaning |
| --- | --- |
| `id` | `discord`, `ci-main`, `crash-ios`, `list-refresh-latency` (1-22 of a-z 0-9 _ -) |
| `command` | the shell command that starts the process, run in `watchers/<id>/` |
| `purpose` | why it exists, in one sentence |
| `by` | `owner` or `agent` |
| `status` | `trial`, `active`, `retired` |

Why one kind instead of poll, stream and webhook variants: they are all "a program that looks and reports". Built-in
variants would each need options (intervals, parsing, auth) that a ten-line script handles better, and every new
source would wait for inkwell to grow a feature. With one kind, a new source is just a new script.

**Running.** Each watcher runs in its own hc terminal (`iw-<desk>-<id>`, labeled `inkwell.kind=watcher`), so the
owner can attach and watch it like any run. The engine starts what should run, restarts a process that exits (after
30 s, doubling on repeated quick crashes, up to 30 min) and records how it ended as an event on that watcher, so a
broken watcher is something the next pass sees. Redefining a watcher restarts it; retiring stops it.

**Reporting.** The process gets `INKWELL` (the binary), `INKWELL_DESK`, `INKWELL_WATCHER`, `INKWELL_WATCHER_DIR` and
`INKWELL_WORKDIR` (the project), plus `INKWELL_INGEST` when HTTP ingest is on. Then:

```sh
"$INKWELL" emit "$INKWELL_WATCHER" "CI failed on main at abc123"     # one event
gh issue list | "$INKWELL" emit "$INKWELL_WATCHER" -                  # one event per line
curl -d '{"key": "msg:1181", "body": "..."}' -H 'Content-Type: application/json' "$INKWELL_INGEST"
```

inkwell drops an event whose key (default: a hash of its text) it has seen from that watcher, so a loop that prints
the same list every few minutes only reports what changed. That is the one piece of monitoring logic in the harness,
because every watcher would otherwise rewrite it.

**Writing one.** A watcher proposal carries the program in full (`File:` blocks); accepting it writes the files into
`watchers/<id>/` and starts it on trial. The owner can also add one by hand: `inkwell watcher add -command "bash
watch.sh" -purpose "..." <id>` after putting the files there.

Built in, and never retired:

- `request`: the owner's own requests (Fennec's "new request"). See below.
- `runs`: every agent run reports its start, end and result here, so inkwell sees its own work.

A watcher that needs a change to the project itself (a timing probe in the app, a benchmark in CI) is built by a
normal work proposal; the probe reports through the same ingest interface.

### Event

One observation from one watcher. Append-only, stored in `events.jsonl`.

```json
{"id": "E-1042", "watcher": "discord", "at": "2026-11-30T13:02:11Z",
 "key": "msg:1181", "body": "list still takes 3s to update after opening", "refs": ["https://discord.com/..."]}
```

`key` deduplicates: a watcher that prints the same open issue every few minutes produces one event, and a new event
only when the line changes.

### Proposal

A piece of work written so the owner can decide in a few seconds and an agent can start right away. It is built from
one event or from several events across watchers (ten complaints and a slow-timing probe are one proposal).

| Field | Meaning |
| --- | --- |
| `kind` | `work` (do something in the project) or `watcher` (create, tune or retire a watcher) |
| `events` | the events it cites; no events, no proposal |
| `title`, `why`, `task` | what, why it matters under the charter, what the agent should do |
| `check` | which watcher shows whether it worked, and what change counts as success |
| `status` | `proposed`, `accepted`, `rejected`, `running`, `done`, `held`, `recurred` |
| `note` | the owner's line of why (required on reject) |

An open proposal absorbs new events about the same thing instead of spawning a duplicate. A new event that matches a
`done` proposal marks it `recurred`, and inkwell records why the earlier fix did not hold.

### Acceptance

The only score in the system, and only the owner gives it. inkwell credits each decision to the watchers whose events
the proposal cited and keeps a scoreboard per watcher:

| watcher | proposals | accepted | rejected | held | recurred |
| --- | --- | --- | --- | --- | --- |
| `ci-main` | 6 | 6 | 0 | 5 | 0 |
| `discord` | 14 | 5 | 9 | 4 | 1 |

Two scores, kept apart: **acceptance** (did the owner think it was worth doing) and **outcome** (did the check hold
afterward). A quiet watcher is not penalized: a crash watcher with nothing to report is good news. Watchers are judged
by how their proposals fare, not by how many they produce.

Rejection reasons are split in two, because they blame different things: "this kind of thing doesn't matter" counts
against the watcher; "the fix is wrong" counts against the proposal.

### Knowledge

An [OKF](https://github.com/GoogleCloudPlatform/knowledge-catalog/blob/main/okf/SPEC.md) bundle, the same format as
Fennec's queue knowledge: one markdown file per concept, YAML front matter (`type`, `title`, `description`, `tags`,
`sources`), and an `INDEX.md`. It can point at a Fennec project's bundle so both share one copy.

| Type | Written by | Holds |
| --- | --- | --- |
| `Charter` | owner | who this is for, what matters, what we won't do (the goal) |
| `Taste` | agent | what decisions taught: "don't propose one-person UI nits" (the taste) |
| `Watcher` | agent | why a watcher exists, how it is tuned, what it taught |
| `Case` | agent | problems handled, fixes that did not hold, and why (the memory) |
| `Fact` | agent | things learned about the project while checking a signal |

Knowledge is a harness concern, not a prompt instruction. In Fennec the prompt says "keep the bundle up to date" and
the rest depends on the agent remembering. That failed in practice: entries without `type` hid the whole bundle, the
index went stale, one entry grew into a nine-round log, and recall depended on the agent thinking to search. inkwell
enforces it instead:

- **Writes go through the harness.** The agent writes `## Knowledge: <id>` sections in its answer. inkwell validates
  the front matter, fills in `sources` (the proposals and events involved) and dates, writes the file and rebuilds
  the index. Writing an existing id replaces the entry; `status: deprecated` retires it. Entries over ~4 KB are sent
  back to be split.
- **Recall is pushed, not remembered.** Every pass includes the index and the full text of entries relevant to the
  events at hand.
- **Every rejection is digested.** When a rejection reaches the agent, it must write or update a `Taste` entry, or
  say why nothing needs recording.
- **Owner edits are the strongest signal.** inkwell remembers what it last wrote to each file. If the owner changed
  it, the next pass says what changed.

### Agent run

Accepted work runs on an agent backend. inkwell does not write code itself.

Runs go through [herdr-core](https://github.com/herdrdev/herdr-core) (`hc`): each run is an agent CLI (Claude Code,
Codex, ...) in a terminal that hc keeps alive. That buys three things inkwell would otherwise have to build:

- **Runs outlive inkwell.** Closing the TUI does not stop the work; the next start picks the runs up by label.
- **Agent state for free.** hc reads each agent's own status (`working`, `blocked`, `done`, `error`) and turn count,
  so inkwell knows a run is waiting on a permission prompt without parsing its screen.
- **The owner can take over.** `inkwell attach` (or Enter in the TUI) puts the owner's terminal on the run; `ctrl+\`
  comes back. A run blocked on a question is answered there.

```go
type Backend interface {
	Start(ctx context.Context, s Spec) (Terminal, error)                  // hc run --bg --label inkwell.desk=...
	List(ctx context.Context, labels map[string]string) ([]Terminal, error) // hc ls --all --label ...
	Screen(ctx context.Context, address string, lines int) (string, error)  // hc read
	Attach(address string) error                                          // hc attach
}
```

An agent is a command in `inkwell.json`; the task is appended as its last argument:

```json
{"agents": {"claude": ["claude"], "codex": ["codex"]}, "agent": "claude"}
```

Every run carries the labels `inkwell.desk`, `inkwell.run` and `inkwell.proposal`. Syncing lists the desk's
terminals, maps hc's report to a run state, and records each change three ways: a run state, an event on the `runs`
watcher, and the proposal's status (`running`, `done`, `failed`). So the result of every run comes back as events and
the loop closes.

inkwell's own thinking (triage and watcher review, from milestone 2) runs on the same backends, read-only. inkwell
has no model client of its own and no long-lived transcript: **state lives in files** (events, ledger, knowledge),
and each pass starts from them. That is what makes the agent continuous across sessions without depending on any one
model or server.

### The request watcher

The owner's own request is a special watcher:

- Highest priority, acceptance fixed at 100%.
- Its event becomes an accepted proposal immediately and goes straight to a run, skipping triage and decision.
- It still goes through the rest of the loop: the run reports to `runs`, the result becomes a `Case`, a `check` can
  be attached, and a recurrence links back to it.

So inkwell works as a plain agent runner from day one, and proactive work grows around it.

## The loop

```
watchers ─▶ event log ─▶ triage pass ─▶ proposals ─▶ owner ─▶ runs ─▶ runs watcher
   ▲                         ▲    │                    │                    │
   │                         │    └─ knowledge writes  │ decisions          │ results, checks
   │                         └──── knowledge ◀─────────┴────────────────────┘
   └──── review pass: create / tune / retire (as watcher proposals)
```

1. **Watch.** The supervisor keeps watchers running and appends their events.
2. **Triage pass.** Woken by new events (debounced), not by a schedule anyone writes. Input: new events, open
   proposals, decisions since the last pass, the watcher scoreboard, the knowledge index and relevant entries. Output:
   new proposals, events attached to existing ones, knowledge writes, and one line on what was set aside as noise.
   The agent may also ask to be woken at a time or on a condition ("look at crash rate 24 h after the release").
3. **Decide.** The owner sees the top proposals, ranked. There is a daily budget (say five) instead of a threshold;
   anything below the cut waits and is ranked again. The budget grows when acceptance is high and shrinks when it
   drops.
4. **Run.** Accepted work goes to a backend. Request events skip straight here.
5. **Close the loop.** Run results arrive as events. Later events on the check's watcher mark the proposal `held` or
   `recurred`. Both become knowledge.
6. **Review pass.** Less often, the agent reads the scoreboard and knowledge and proposes watcher changes: strengthen,
   retune, retire, or build one where a kind of problem is invisible ("we have no crash reporting"). These are
   `watcher` proposals and need the owner's approval, because a watcher is a command that runs unattended.

## Guarantees

- **No signal, no proposal.** A proposal without cited events is dropped.
- **The owner holds direction and veto.** Charter, decisions and approval of watchers are human; everything else is
  the agent's.
- **Nothing unattended runs without approval.** New and changed watcher specs are proposals.
- **Append-only records.** Events, the proposal ledger and runs are JSONL logs; nothing is edited in place.
- **Busywork is visible.** Per-watcher acceptance and outcome expose a watcher that pads the count.

## Layout

```
cmd/inkwell/          CLI; no command opens the TUI
internal/tui/         the TUI: raw mode through stty, key parser, views, attach; runs the engine if nobody else does
internal/engine/      one per desk (a lock in .inkwell/): watcher processes, HTTP ingest, run sync, pass triggers, passes
internal/pass/        the pass prompt and the parser for its answer
internal/knowledge/   the OKF bundle: validate, write, index, owner-edit detection
internal/desk/        watchers, events, proposals, decisions, runs, digestion records
internal/dev/         inkwell dev: build, watch the source, reload the TUI in place, survive crashes
internal/backend/     Backend interface and the hc implementation
internal/store/       append-only JSONL and locks
```

A project directory holds `inkwell.json`, `knowledge/`, and `.inkwell/` (`events.jsonl`, `proposals.jsonl`,
`runs.jsonl`, `watchers.jsonl`, `passes.jsonl`, `passes/<id>.prompt.md|answer.md`, `digested.jsonl`,
`knowledge.jsonl`, `engine.log`, locks).

### When a pass runs

The engine checks every two seconds and starts a pass (one at a time) when:

- there are new events since the last pass, and either the newest is older than `debounce` or the oldest is older
  than `maxWait`. Runs starting or working are progress, not news, and don't count;
- the owner rejected something since the last pass;
- the owner edited knowledge by hand;
- the desk has never had a pass (the first look: learn the project, propose the watchers it needs);
- `review` has passed since the last pass.

A failed pass waits five minutes before the next try. Whatever a pass gets wrong (a proposal without events, a
refused knowledge entry, an undigested rejection, a proposal over budget) is listed in the next pass's prompt.

### Pass answer format

The thinker answers in sections, split only at these headings so knowledge bodies can have their own headings:

```
## Proposal: <title>          Events, Why, Task, Check
## Attach: P-0004             Events
## Watcher: create|tune|retire <id>   Purpose, Why, Command, File: <name> + fenced code
## Knowledge: <id>            front matter + body
## Skip: P-0007 <reason>      digests a rejection without an entry
## Blame: P-0007 watcher|proposal     what the rejection counts against
## Held: P-0003 <evidence>    the fix held
## Rank: P-0009, P-0006       new order for waiting and open proposals
## Wake: 24h <reason>         look again later
Noise: <what was set aside>
```

### Closing the loop

- **Outcomes.** A done proposal becomes `held` when a pass sees its check pass, or on its own after `holdAfter`
  (default 72h) with nothing attached to it. New events attached to a done or held proposal make it `recurred`, which
  is open again: accepting it runs the work again. Held and recurred are counted per watcher, next to acceptance.
- **Blame.** Each rejection is classified by the next pass: `watcher` ("this kind of thing doesn't matter") lowers
  the watcher's acceptance; `proposal` ("the fix is wrong") is counted as a wrong fix and doesn't. A trial watcher
  rejected three times with nothing accepted is flagged in the prompt for retiring or retuning.
- **Budget.** The owner sees `budget` proposals a day (default 5). With at least 5 recent decisions, it grows by half
  when 70% or more were accepted and halves below 30%. A pass files proposals in order of importance: the first go to
  the owner while today's budget lasts, the rest are `waiting`. Once a minute the engine promotes waiting proposals,
  best ranked first (a pass can re-rank), while there is room; the owner can also decide on a waiting one directly.
- **Wake.** A pass can ask to be woken after a while ("2d: check the crash rate after the release"); the engine starts
  a pass then.

### Commands

```
inkwell                            the TUI
inkwell dev                        the TUI built from this source, reloaded when it changes
inkwell init [dir]                 write inkwell.json and knowledge/charter.md
inkwell serve                      the engine without the TUI
inkwell request [-agent a] <text>  the request watcher: runs now
inkwell pass [reason] | passes     think once now | past passes
inkwell list | show <id>           proposals
inkwell propose -event E-1 -title T -task T [-why W] [-check C]
inkwell accept <id> [note]
inkwell reject <id> <reason>
inkwell runs | attach <run>
inkwell watchers                   watchers with their scoreboard
inkwell watcher add -command C -purpose P <id> | watcher retire <id>
inkwell knowledge [id]
inkwell events | emit [-key K] <watcher> <text>|-
```

## Milestones

1. **Runner and TUI.** Event log, request watcher, `runs` watcher, hc backend for Claude Code and Codex, the TUI.
   Useful on its own. (Done.)
2. **Sensing.** Watchers as supervised processes, the ingest interface, triage pass, proposals and decisions.
   (Done.)
3. **Knowledge.** Harness-level OKF: validated writes, pushed recall, rejection digestion, owner-edit detection.
   (Done.)
4. **Watchers by the agent.** Scoreboard, review pass, `watcher` proposals, rejections split by blame. (Done.)
5. **Closed loop.** Checks, `held` and `recurred`, ranking and the daily budget, wake-ups. (Done.)

## Not in scope

- inkwell does not edit code; backends do.
- It does not ship a model client or tune for one inference server.
- It does not schedule terminals itself; hc does.
- It does not replace a queue UI. Fennec or an issue tracker can show proposals and take decisions.

The earlier local-model-first version is on the `archive/local-llm-first` branch.
