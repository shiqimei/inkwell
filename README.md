<p align="center"><img src="assets/logo.svg" width="128" alt="inkwell"></p>

# inkwell

A harness that finds work for coding agents.

Coding agents are good at doing work. What limits them is that every task has to pass through one person first:
someone has to **see it, think it through, and write it down**. inkwell builds **watchers** that turn feedback, CI,
crashes and in-code probes into events, writes **proposals** from them, and lets you accept or reject. Accepted work
runs on Claude Code, Codex and other backends. Your decisions are the only score: they decide which watchers survive,
and they accumulate in a **knowledge** bundle that holds the project's goals, taste and memory.

Status: milestone 1 (runner and TUI). The design is in [DESIGN.md](DESIGN.md), with diagrams in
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
inkwell init        # inkwell.json (agents) and knowledge/charter.md
inkwell             # the TUI
```

In the TUI, type a request and press Enter: it is accepted at once and runs on the default agent in a terminal hc
keeps alive. `@codex <request>` picks another agent. Runs keep going after you quit.

| Key | Where | Does |
| --- | --- | --- |
| Enter | input | run the request (empty input: attach to the selected run) |
| ↑ ↓, Tab | anywhere | select, switch view (Proposals, Runs, Watchers, Events) |
| Esc | input | switch to list keys |
| a / r | list, Proposals | accept / reject (asks for the reason) |
| Enter, o | list | attach to the run; `ctrl+\` comes back |
| i, q | list | back to typing, quit |

A run that waits on the agent (Claude's folder-trust prompt, a permission question) shows as `blocked`; attach and
answer it there.

Every command also works without the TUI: `inkwell help`.

Background: [Demand Isn't Scarce. Saying It Is.](https://shiqimei.github.io/posts/demand-is-not-the-bottleneck)

## License

MIT
