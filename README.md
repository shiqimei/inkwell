<p align="center"><img src="assets/logo.svg" width="128" alt="inkwell"></p>

# inkwell

A harness that finds work for coding agents.

Coding agents are good at doing work. What limits them is that every task has to pass through one person first:
someone has to **see it, think it through, and write it down**. inkwell builds **watchers** that turn feedback, CI,
crashes and in-code probes into events, writes **proposals** from them, and lets you accept or reject. Accepted work
runs on Claude Code, Codex and other backends. Your decisions are the only score: they decide which watchers survive,
and they accumulate in a **knowledge** bundle that holds the project's goals, taste and memory.

Status: being rebuilt from scratch. The design is in [DESIGN.md](DESIGN.md), with diagrams in
[docs/DESIGN.html](docs/DESIGN.html). The earlier local-model-first version is on the
[`archive/local-llm-first`](https://github.com/shiqimei/inkwell/tree/archive/local-llm-first) branch.

Background: [Demand Isn't Scarce. Saying It Is.](https://shiqimei.github.io/posts/demand-is-not-the-bottleneck)

## License

MIT
