package pass

import (
	"strings"
	"testing"

	"github.com/shiqimei/inkwell/internal/desk"
	"github.com/shiqimei/inkwell/internal/knowledge"
)

const answer = `Some thinking first that is not a section.

## Proposal: Make the list refresh in the background
Events: E-0012, E-13
Why: Three users said the list takes 3 s to update.
Task: In ios/QueueList.swift, refresh on push instead of on appear.
  Verify with the timing probe.
Check: list-latency p50 under 500 ms.

## Proposal: No signal here
Task: something

### Attach: P-0004
Events: E-0020

## Watcher: create ci-main
Purpose: Red CI on main.
Why: We cannot see CI at all (E-0003 mentions a red build).
Command: ` + "`bash watch.sh`" + `
File: ` + "`watch.sh`" + `
` + "```bash" + `
#!/usr/bin/env bash
while true; do
  gh run list --branch main --limit 20 | "$INKWELL" emit "$INKWELL_WATCHER" -
  sleep 900
done
` + "```" + `

## Watcher: retire discord
Why: 0 of 6 accepted.

## Knowledge: taste/no-ui-nits
---
type: Taste
title: Don't propose one-person UI nits
description: The owner rejected P-0007 as a nit.
---
# Rule

## Why
P-0007 was rejected: only one person asked.

## Skip: P-0009 the owner just misclicked

Noise: 14 Discord greetings.`

func TestParse(t *testing.T) {
	r := Parse(answer)
	if len(r.Proposals) != 1 {
		t.Fatalf("proposals = %+v", r.Proposals)
	}
	p := r.Proposals[0]
	if p.Title != "Make the list refresh in the background" || strings.Join(p.Events, ",") != "E-0012,E-0013" ||
		!strings.Contains(p.Task, "Verify with the timing probe.") || p.Check != "list-latency p50 under 500 ms." {
		t.Fatalf("proposal = %+v", p)
	}
	if len(r.Problems) != 1 || !strings.Contains(r.Problems[0], "No signal here") {
		t.Fatalf("problems = %v", r.Problems)
	}
	if len(r.Attach) != 1 || r.Attach[0].ID != "P-0004" || r.Attach[0].Events[0] != "E-0020" {
		t.Fatalf("attach = %+v", r.Attach)
	}
	if len(r.Watchers) != 2 {
		t.Fatalf("watchers = %+v", r.Watchers)
	}
	c := r.Watchers[0].Change
	if c.Action != "create" || c.Watcher.ID != "ci-main" || c.Watcher.Spec["command"] != "bash watch.sh" || c.Watcher.Kind != "process" {
		t.Fatalf("create = %+v", c)
	}
	if script := c.Files["watch.sh"]; !strings.HasPrefix(script, "#!/usr/bin/env bash\nwhile true; do") || !strings.HasSuffix(script, "done\n") {
		t.Fatalf("files = %q", c.Files)
	}
	if r.Watchers[0].Events[0] != "E-0003" {
		t.Fatalf("watcher events = %v", r.Watchers[0].Events)
	}
	if r.Watchers[1].Change.Action != "retire" || r.Watchers[1].Change.Watcher.ID != "discord" {
		t.Fatalf("retire = %+v", r.Watchers[1].Change)
	}
	if len(r.Knowledge) != 1 {
		t.Fatalf("knowledge = %+v", r.Knowledge)
	}
	k := r.Knowledge[0]
	if k.ID != "taste/no-ui-nits" || k.Type != knowledge.TypeTaste || !strings.Contains(k.Body, "## Why") || !strings.Contains(k.Body, "P-0007") {
		t.Fatalf("knowledge entry = %+v", k)
	}
	if len(r.Skips) != 1 || r.Skips[0].ID != "P-0009" || r.Skips[0].Reason != "the owner just misclicked" {
		t.Fatalf("skips = %+v", r.Skips)
	}
	if r.Noise != "14 Discord greetings." {
		t.Fatalf("noise = %q", r.Noise)
	}
}

func TestPromptHasTheEssentials(t *testing.T) {
	in := Input{
		ID: "pass-0002", Trigger: "3 new events", Workdir: "/w", KnowledgeDir: "/w/knowledge", MaxProposals: 3,
		Charter:    []knowledge.Entry{{ID: "charter", Body: "For solo devs."}},
		Taste:      []knowledge.Entry{{ID: "taste/a", Title: "No nits", Body: "Skip nits."}},
		Watchers:   []desk.WatcherView{{Watcher: desk.Watcher{ID: "ci", Kind: "process", Status: "active", Spec: map[string]string{"command": "gh run list"}}, Score: desk.Score{Proposals: 2, Accepted: 1, Rejected: 1}}},
		Undigested: []desk.Item{{Proposal: desk.Proposal{ID: "P-0007", Title: "Fix padding"}, Note: "one person's nit"}},
		Events:     []desk.Event{{ID: "E-0001", Watcher: "ci", Body: "main failed"}},
	}
	s := Prompt(in)
	for _, want := range []string{"At most 3 new work proposals", "For solo devs.", "Skip nits.", "`gh run list`", "accepted 1, rejected as not mattering 1",
		"P-0007: Fix padding — owner's reason: one person's nit", "E-0001", "main failed", "Why this pass runs: 3 new events"} {
		if !strings.Contains(s, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
}

func TestParseLoopSections(t *testing.T) {
	r := Parse("## Blame: P-0007 proposal\n\n## Blame: P-8 maybe\n\n## Held: P-0003 latency back under 500 ms (E-0040)\n\n## Rank: P-0009, P-0006\nP-0011\n\n## Wake: 24h\ncheck crash rate after the release\n\nNoise: -")
	if len(r.Blames) != 1 || r.Blames[0] != (Blame{ID: "P-0007", Blame: "proposal"}) {
		t.Fatalf("blames = %+v", r.Blames)
	}
	if len(r.Problems) != 1 || !strings.Contains(r.Problems[0], "P-8 maybe") {
		t.Fatalf("problems = %v", r.Problems)
	}
	if len(r.Held) != 1 || r.Held[0].ID != "P-0003" || !strings.Contains(r.Held[0].Note, "E-0040") {
		t.Fatalf("held = %+v", r.Held)
	}
	if strings.Join(r.Rank, ",") != "P-0009,P-0006,P-0011" {
		t.Fatalf("rank = %v", r.Rank)
	}
	if len(r.Wakes) != 1 || r.Wakes[0].After != "24h" || r.Wakes[0].Reason != "check crash rate after the release" {
		t.Fatalf("wakes = %+v", r.Wakes)
	}
}
