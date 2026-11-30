// Package pass is inkwell's thinking step: it builds the prompt for one pass from the desk's files (new events,
// watchers and their scores, open proposals, decisions, knowledge) and parses the answer into actions. The pass runs
// on an agent CLI that starts fresh each time, so everything it should know is in the prompt or in files it can
// read: state lives in files, not in a transcript.
package pass

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/shiqimei/inkwell/internal/desk"
	"github.com/shiqimei/inkwell/internal/knowledge"
)

// Input is everything one pass looks at.
type Input struct {
	ID           string
	Trigger      string
	Desk         string
	Workdir      string
	KnowledgeDir string
	Charter      []knowledge.Entry
	Taste        []knowledge.Entry
	// Index lists the other active entries; the pass reads the ones it needs.
	Index      []knowledge.Entry
	OwnerEdits []knowledge.Entry
	Watchers   []desk.WatcherView
	Open       []desk.Item
	Waiting    []desk.Item
	Recent     []desk.Item
	Decisions  []desk.Item
	Undigested []desk.Item
	Events     []desk.Event
	// OlderEvents counts new events left out of the prompt (the oldest ones).
	OlderEvents  int
	Feedback     []string
	MaxProposals int
	// Budget is how many proposals the owner sees per day and Used how many today already took; proposals beyond it
	// are filed as waiting.
	Budget int
	Used   int
}

// Attach adds events to an existing proposal.
type Attach struct {
	ID     string
	Events []string
}

// Held marks done work whose fix held.
type Held struct {
	ID   string
	Note string
}

// Blame classifies a rejection.
type Blame struct {
	ID    string
	Blame string
}

// Wake asks for a pass at a later time.
type Wake struct {
	After  string
	Reason string
}

// Skip digests a rejection without writing knowledge.
type Skip struct {
	ID     string
	Reason string
}

// Result is a parsed answer.
type Result struct {
	Proposals []desk.Proposal
	Attach    []Attach
	Watchers  []desk.Proposal
	Knowledge []knowledge.Entry
	Skips     []Skip
	Held      []Held
	Blames    []Blame
	// Rank is a new order for waiting and open proposals, best first.
	Rank  []string
	Wakes []Wake
	Noise string
	// Problems are sections that could not be used, with why; the next pass is told about them.
	Problems []string
}

const rules = `You are inkwell, the demand desk of a software project. You do not do the work: coding agents do, after the
owner accepts. Your job is to see what the project needs, think it through, and write it down as proposals the owner
can accept or reject at a glance. You also decide what to watch: you propose watchers, and you keep knowledge.

How to work:
- No signal, no proposal. A work proposal cites the events that triggered it by id (E-0012). Most events are noise.
- Few and good. At most %d new work proposals this pass, ranked by what matters most under the charter. Merge events
  about the same need into one proposal. If an open or done proposal already covers it, attach the events to it
  instead of filing a new one; attaching to a done proposal reopens it as recurred.
- Investigate before proposing when it is cheap: read the code, the log, the issue (read-only; change nothing).
  A proposal you have not checked hands the thinking back to the owner.
- Each work proposal says how we will know it worked (Check): which watcher would show it, and what change counts.
  When a done proposal's check shows its fix held, mark it Held; if its problem shows up again, attach the new events
  (it reopens as recurred). Done work nothing comes back about is marked held after a while on its own.
- The owner sees a limited number of proposals per day (the budget below; it grows when they accept most of what you
  propose and shrinks when they don't). Proposals beyond it are kept as waiting and offered later, best ranked first:
  file the most important first, and use Rank to reorder waiting and open proposals when something changes.
- When the owner rejects something, say what the rejection counts against with Blame: "watcher" if the reason means
  this kind of thing does not matter (it lowers that watcher's acceptance), "proposal" if the signal was real but
  your fix was wrong.
- If something should be looked at again later (24 hours after a fix ships, after a release), ask with Wake.
- Watchers decide what you can see, and you write them. A watcher is one long-running process, in any language
  (bash, python, node, go), that keeps looking at one thing and reports events by running
  ` + "`" + `"$INKWELL" emit "$INKWELL_WATCHER" <text>` + "`" + ` (or piping lines into ` + "`" + `"$INKWELL" emit "$INKWELL_WATCHER" -` + "`" + `, one event
  per line). inkwell drops events it has seen before (same text, or the same -key), so a loop that prints the same
  list every few minutes only reports what changed. It runs in its own directory ($INKWELL_WATCHER_DIR, where its
  files are written); the project is at $INKWELL_WORKDIR. inkwell restarts it if it exits, and tells you how it
  ended. Keep it read-only and cheap: sleep between looks.
- Judge watchers by their scoreboard: one whose proposals get rejected as "doesn't matter" should be tuned or
  retired; a kind of problem you cannot see at all deserves a new watcher. A watcher runs unattended, so every create,
  tune or retire is a proposal the owner approves, with its code in full.
- Knowledge is the project's goal, taste and memory. Write an entry when you learn something a later pass should
  know. Every rejection listed under "Rejections to digest" must become a Taste entry (or an update to one) that
  names the proposal id, or a Skip with the reason nothing needs recording. Writing an existing id replaces that entry;
  keep each entry to one concept and under 4 KB. Never write the Charter: it is the owner's.

Answer only with these sections, any number of each, then one closing line "Noise: <what you set aside>".

## Proposal: <short imperative title>
Events: E-0012, E-0013
Why: <who is affected and why it matters under the charter, 1-3 sentences>
Task: <what a coding agent should do: where, what, how to verify; 2-6 sentences>
Check: <which watcher shows it worked, and what change counts>

## Attach: P-0004
Events: E-0020

## Watcher: create <id, 1-22 of a-z 0-9 _ ->
Purpose: <what it watches, one sentence>
Why: <why we need it now; cite events or the scoreboard>
Command: bash watch.sh
File: watch.sh
` + "```" + `bash
#!/usr/bin/env bash
cd "$INKWELL_WORKDIR"
while true; do
  gh issue list --json number,title --jq '.[] | "#\(.number) \(.title)"' | "$INKWELL" emit "$INKWELL_WATCHER" -
  sleep 900
done
` + "```" + `

## Watcher: tune <id>
(same fields as create: the full new definition and files)

## Watcher: retire <id>
Why: <reason>

## Knowledge: <id, e.g. taste/no-ui-nits>
---
type: Taste
title: <title>
description: <one line>
tags: [a, b]
---
<body>

## Skip: P-0007
<why this rejection needs no knowledge entry>

## Blame: P-0007 watcher

## Held: P-0003
<the events or evidence showing the fix held>

## Rank: P-0009, P-0006, P-0011

## Wake: 24h
<what to look at then>

If nothing meets the bar, write no proposals; still digest rejections, and still end with the Noise line.`

// Prompt renders the input.
func Prompt(in Input) string {
	var b strings.Builder
	fmt.Fprintf(&b, rules, max(1, in.MaxProposals))
	fmt.Fprintf(&b, "\n\n# Pass %s\n\nWhy this pass runs: %s\n", in.ID, in.Trigger)
	fmt.Fprintf(&b, "Project directory (your working directory): %s\nKnowledge bundle: %s (read entries from the index as needed)\n", in.Workdir, in.KnowledgeDir)

	b.WriteString("\n## Charter\n\n")
	if len(in.Charter) == 0 {
		b.WriteString("(none yet: work from the project itself, and say in Noise that a charter would help)\n")
	}
	for _, e := range in.Charter {
		b.WriteString(strings.TrimSpace(e.Body) + "\n")
	}
	if len(in.Taste) > 0 {
		b.WriteString("\n## Taste (learned from the owner's decisions)\n")
		for _, e := range in.Taste {
			fmt.Fprintf(&b, "\n### %s: %s\n%s\n", e.ID, e.Title, strings.TrimSpace(e.Body))
		}
	}
	if len(in.Index) > 0 {
		b.WriteString("\n## Other knowledge (index)\n\n")
		for _, e := range in.Index {
			fmt.Fprintf(&b, "- %s (%s): %s — %s\n", e.ID, e.Type, e.Title, e.Description)
		}
	}
	if len(in.OwnerEdits) > 0 {
		b.WriteString("\n## The owner edited knowledge by hand (strongest signal of taste; follow it)\n")
		for _, e := range in.OwnerEdits {
			body := e.Body
			if len(body) > 2000 {
				body = body[:2000] + "\n[…]"
			}
			fmt.Fprintf(&b, "\n### %s (%s): %s\n%s\n", e.ID, e.Type, e.Title, body)
		}
	}

	b.WriteString("\n## Watchers and their scoreboard\n\n")
	for _, w := range in.Watchers {
		s := w.Score
		fmt.Fprintf(&b, "- %s [%s, %s, by %s]: %s", w.ID, w.Kind, w.Status, w.By, w.Purpose)
		if cmd := w.Spec["command"]; cmd != "" {
			fmt.Fprintf(&b, " Command: `%s` (files in watchers/%s/).", cmd, w.ID)
		}
		fmt.Fprintf(&b, " Proposals %d: accepted %d, rejected as not mattering %d, rejected as a wrong fix %d, open %d; outcomes: held %d, recurred %d.",
			s.Proposals, s.Accepted, s.Rejected, s.BadFix, s.Open, s.Held, s.Recurred)
		if w.Status == desk.WatcherTrial && s.Accepted == 0 && s.Rejected >= 3 {
			b.WriteString(" On trial and never accepted: consider retiring or retuning it.")
		}
		b.WriteString("\n")
	}

	item := func(it desk.Item) {
		fmt.Fprintf(&b, "- %s [%s] %s (from %s; events %s)", it.ID, it.Status, it.Title, strings.Join(it.Watchers, ", "), strings.Join(it.Events, ", "))
		if it.Note != "" {
			fmt.Fprintf(&b, " — owner: %s", it.Note)
		}
		b.WriteString("\n")
	}
	if len(in.Open) > 0 {
		b.WriteString("\n## Open proposals (waiting for the owner)\n\n")
		for _, it := range in.Open {
			item(it)
		}
	}
	fmt.Fprintf(&b, "\n## Budget\n\nThe owner sees %d proposals a day; %d used today, so %d more this pass go straight to them. Beyond that, at most %d per pass are filed as waiting.\n", in.Budget, in.Used, max(0, in.Budget-in.Used), max(1, in.MaxProposals))
	if len(in.Waiting) > 0 {
		b.WriteString("\n## Waiting proposals (over budget; offered best ranked first)\n\n")
		for _, it := range in.Waiting {
			item(it)
		}
	}
	if len(in.Recent) > 0 {
		b.WriteString("\n## Recent proposals (decided, running or done)\n\n")
		for _, it := range in.Recent {
			item(it)
		}
	}
	if len(in.Decisions) > 0 {
		b.WriteString("\n## Owner decisions since the last pass\n\n")
		for _, it := range in.Decisions {
			item(it)
		}
	}
	if len(in.Undigested) > 0 {
		b.WriteString("\n## Rejections to digest (each needs a Taste entry naming it, or a Skip)\n\n")
		for _, it := range in.Undigested {
			fmt.Fprintf(&b, "- %s: %s — owner's reason: %s\n", it.ID, it.Title, it.Note)
		}
	}
	if len(in.Feedback) > 0 {
		b.WriteString("\n## Problems with your last pass (fix them this time)\n\n")
		for _, f := range in.Feedback {
			fmt.Fprintf(&b, "- %s\n", f)
		}
	}

	b.WriteString("\n## New events\n\n")
	if in.OlderEvents > 0 {
		fmt.Fprintf(&b, "(%d older new events left out; the ones below are the newest)\n", in.OlderEvents)
	}
	if len(in.Events) == 0 {
		b.WriteString("(none: this pass is a review of watchers, decisions and knowledge)\n")
	}
	for _, e := range in.Events {
		body := strings.ReplaceAll(e.Body, "\n", " ⏎ ")
		if len(body) > 500 {
			body = body[:500] + " […]"
		}
		fmt.Fprintf(&b, "- %s %s %s: %s\n", e.ID, e.At, e.Watcher, body)
	}
	return b.String()
}

var (
	headingRE = regexp.MustCompile(`(?i)^#{2,3}\s*(proposal|attach|watcher|knowledge|skip|blame|held|rank|wake)\s*[:：]\s*(.*)$`)
	fieldRE   = regexp.MustCompile(`(?i)^\s*(?:[-*]\s*)?\**(events|why|task|check|agent|command|purpose)\**\s*[:：]\**\s*(.*)$`)
	fileRE    = regexp.MustCompile(`(?i)^\s*(?:[-*]\s*)?\**file\**\s*[:：]\**\s*` + "`?" + `([^` + "`" + `\s]+)` + "`?" + `\s*$`)
	eventRE   = regexp.MustCompile(`(?i)\bE-?(\d{1,6})\b`)
	idRE      = regexp.MustCompile(`(?i)\bP-?(\d{1,6})\b`)
	noiseRE   = regexp.MustCompile(`(?i)^\s*\**noise\**\s*[:：]\s*(.*)$`)
)

type section struct {
	kind  string
	arg   string
	lines []string
}

// Parse reads an answer. Sections are only split at the five known headings, so a knowledge body may contain its own
// markdown headings. The closing "Noise:" line ends whatever section it follows.
func Parse(answer string) Result {
	var res Result
	var secs []section
	var cur *section
	for _, line := range strings.Split(strings.ReplaceAll(answer, "\r\n", "\n"), "\n") {
		if m := headingRE.FindStringSubmatch(line); m != nil {
			secs = append(secs, section{kind: strings.ToLower(m[1]), arg: strings.Trim(strings.TrimSpace(m[2]), "`*")})
			cur = &secs[len(secs)-1]
			continue
		}
		if m := noiseRE.FindStringSubmatch(line); m != nil {
			res.Noise = strings.TrimSpace(m[1])
			cur = nil
			continue
		}
		if cur != nil {
			cur.lines = append(cur.lines, line)
		}
	}
	for _, s := range secs {
		switch s.kind {
		case "proposal":
			f := fields(s.lines)
			p := desk.Proposal{Kind: desk.ProposalWork, Title: s.arg, Events: eventIDs(f["events"]), Why: f["why"], Task: f["task"], Check: f["check"], Agent: f["agent"]}
			switch {
			case p.Title == "":
				res.Problems = append(res.Problems, "a proposal had no title")
			case len(p.Events) == 0:
				res.Problems = append(res.Problems, fmt.Sprintf("proposal %q cited no events (no signal, no proposal)", p.Title))
			case p.Task == "":
				res.Problems = append(res.Problems, fmt.Sprintf("proposal %q had no task", p.Title))
			default:
				res.Proposals = append(res.Proposals, p)
			}
		case "attach":
			ids := idRE.FindStringSubmatch(s.arg)
			ev := eventIDs(fields(s.lines)["events"])
			if ids == nil || len(ev) == 0 {
				res.Problems = append(res.Problems, fmt.Sprintf("attach %q needs a proposal id and events", s.arg))
				continue
			}
			res.Attach = append(res.Attach, Attach{ID: desk.NormalizeID("P", ids[1]), Events: ev})
		case "watcher":
			action, id, _ := strings.Cut(strings.TrimSpace(s.arg), " ")
			action, id = strings.ToLower(action), strings.Trim(strings.TrimSpace(id), "`")
			files, rest := extractFiles(s.lines)
			f := fields(rest)
			w := desk.Watcher{ID: id, Kind: desk.KindProcess, Purpose: f["purpose"], Spec: map[string]string{}}
			if v := strings.Trim(f["command"], "`"); v != "" {
				w.Spec["command"] = v
			}
			res.Watchers = append(res.Watchers, desk.Proposal{Kind: desk.ProposalWatcher, Why: f["why"], Events: eventIDs(f["events"] + " " + f["why"]),
				Change: &desk.WatcherChange{Action: action, Watcher: w, Files: files}})
		case "knowledge":
			text := strings.TrimSpace(strings.Join(s.lines, "\n"))
			text = strings.TrimPrefix(text, "```markdown")
			text = strings.TrimPrefix(text, "```md")
			text = strings.TrimSuffix(strings.TrimPrefix(text, "```"), "```")
			text = strings.TrimSpace(text)
			if !strings.HasPrefix(text, "---") {
				res.Problems = append(res.Problems, fmt.Sprintf("knowledge %s had no front matter", s.arg))
				continue
			}
			res.Knowledge = append(res.Knowledge, knowledge.Parse(strings.TrimSuffix(s.arg, ".md"), []byte(text)))
		case "blame":
			ids := idRE.FindStringSubmatch(s.arg)
			blame := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(s.arg, ids0(ids))))
			blame = strings.Trim(blame, " :—-*`")
			if ids == nil || (blame != desk.BlameWatcher && blame != desk.BlameProposal) {
				res.Problems = append(res.Problems, fmt.Sprintf("blame %q: want a proposal id and watcher or proposal", s.arg))
				continue
			}
			res.Blames = append(res.Blames, Blame{ID: desk.NormalizeID("P", ids[1]), Blame: blame})
		case "held":
			ids := idRE.FindStringSubmatch(s.arg)
			if ids == nil {
				res.Problems = append(res.Problems, fmt.Sprintf("held %q names no proposal", s.arg))
				continue
			}
			note := strings.TrimSpace(strings.TrimPrefix(s.arg, ids[0]) + " " + strings.Join(s.lines, " "))
			res.Held = append(res.Held, Held{ID: desk.NormalizeID("P", ids[1]), Note: strings.Trim(note, " :—-")})
		case "rank":
			res.Rank = Mentions(s.arg + " " + strings.Join(s.lines, " "))
		case "wake":
			after, reason, _ := strings.Cut(strings.TrimSpace(s.arg), " ")
			reason = strings.TrimSpace(reason + " " + strings.Join(s.lines, " "))
			res.Wakes = append(res.Wakes, Wake{After: after, Reason: strings.TrimSpace(reason)})
		case "skip":
			ids := idRE.FindStringSubmatch(s.arg)
			if ids == nil {
				res.Problems = append(res.Problems, fmt.Sprintf("skip %q names no proposal", s.arg))
				continue
			}
			reason := strings.TrimSpace(strings.TrimPrefix(s.arg, ids[0]) + " " + strings.Join(s.lines, " "))
			res.Skips = append(res.Skips, Skip{ID: desk.NormalizeID("P", ids[1]), Reason: strings.Trim(reason, " :—-")})
		}
	}
	return res
}

// extractFiles takes "File: name" lines, each followed by a fenced code block, out of a watcher section.
func extractFiles(lines []string) (map[string]string, []string) {
	files := map[string]string{}
	var rest []string
	for i := 0; i < len(lines); i++ {
		m := fileRE.FindStringSubmatch(lines[i])
		if m == nil {
			rest = append(rest, lines[i])
			continue
		}
		j := i + 1
		for j < len(lines) && strings.TrimSpace(lines[j]) == "" {
			j++
		}
		if j >= len(lines) || !strings.HasPrefix(strings.TrimSpace(lines[j]), "```") {
			rest = append(rest, lines[i])
			continue
		}
		fence := strings.TrimSpace(lines[j])
		fence = fence[:len(fence)-len(strings.TrimLeft(fence, "`"))]
		var body []string
		k := j + 1
		for ; k < len(lines); k++ {
			if strings.TrimSpace(lines[k]) == fence {
				break
			}
			body = append(body, lines[k])
		}
		files[m[1]] = strings.Join(body, "\n") + "\n"
		i = k
	}
	if len(files) == 0 {
		files = nil
	}
	return files, rest
}

// fields reads "Name: value" lines; a value runs on over following lines until the next field.
func fields(lines []string) map[string]string {
	out := map[string]string{}
	key := ""
	for _, line := range lines {
		if m := fieldRE.FindStringSubmatch(line); m != nil {
			key = strings.ToLower(m[1])
			out[key] = strings.TrimSpace(m[2])
			continue
		}
		if key != "" && strings.TrimSpace(line) != "" {
			out[key] = strings.TrimSpace(out[key] + "\n" + line)
		}
	}
	return out
}

func eventIDs(s string) []string {
	var out []string
	seen := map[string]bool{}
	for _, m := range eventRE.FindAllStringSubmatch(s, -1) {
		id := desk.NormalizeID("E", m[1])
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// Mentions returns the proposal ids a text names.
func Mentions(text string) []string {
	var out []string
	for _, m := range idRE.FindAllStringSubmatch(text, -1) {
		out = append(out, desk.NormalizeID("P", m[1]))
	}
	return out
}

func ids0(m []string) string {
	if m == nil {
		return ""
	}
	return m[0]
}
