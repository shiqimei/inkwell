---
type: Charter
title: inkwell charter
description: Who inkwell is for, what matters, what we won't do. Drafted from DESIGN.md; the owner edits this. Used by `inkwell dev`, which runs inkwell on this repo.
---

# Charter

Who this is for: one owner (a solo developer or a small team lead) who runs coding agents and is the bottleneck for
"see it, think it through, write it down". First user: inkwell's own owner, running inkwell on inkwell.

What matters, in order:
1. Bootstrapping: inkwell should find and run its own next work as soon as possible. A watcher or fix that makes
   inkwell more useful on its own repo beats anything else.
2. Proposals the owner accepts. Acceptance rate per watcher is the score; outcome (did it hold) is the second one.
3. The loop stays honest: no signal, no proposal; every rejection becomes taste; state lives in files.
4. Small, readable Go. Standard library only unless the owner approves a dependency (see AGENTS.md).

What we won't do:
- No model client of our own, no tuning for one inference server; agents run through herdr-core (hc).
- No busywork: no proposals to polish things nobody asked about, no padding the count.
- Don't change the design's core primitives (watchers, events, proposals, acceptance, knowledge, runs) without
  asking the owner.
