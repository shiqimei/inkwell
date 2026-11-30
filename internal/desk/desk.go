// Package desk is one project's inkwell: its watchers, event log, proposals, decisions and runs. Everything is kept
// in append-only JSONL files under .inkwell/, so state lives in files and any process can pick up where another left
// off.
package desk

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/shiqimei/inkwell/internal/agentprep"
	"github.com/shiqimei/inkwell/internal/backend"
	"github.com/shiqimei/inkwell/internal/store"
)

// Config is inkwell.json.
type Config struct {
	// Agents maps an agent name to its command. The task is appended as the last argument.
	Agents map[string][]string `json:"agents"`
	// Agent is the default agent.
	Agent string `json:"agent"`
	// Workdir is where runs start, relative to the desk. Default: the desk itself.
	Workdir string `json:"workdir,omitempty"`
	// Thinker is the command for inkwell's own passes: it reads the prompt on stdin and prints the answer. It should
	// not change files.
	Thinker []string `json:"thinker,omitempty"`
	// Knowledge is the OKF bundle directory, relative to the desk. Default: knowledge.
	Knowledge string `json:"knowledge,omitempty"`
	// Listen is the address of the HTTP ingest interface (POST /v1/ingest/<watcher>), e.g. 127.0.0.1:7714, for
	// watchers on other machines and webhooks. Empty: off; local watchers use inkwell emit.
	Listen string `json:"listen,omitempty"`
	// IngestToken, if set, is required as "Authorization: Bearer <token>" on HTTP ingest.
	IngestToken string `json:"ingestToken,omitempty"`
	// Debounce is how long events must be quiet before a pass; MaxWait caps the wait; Review is how often a pass
	// runs with no new events, to look at the watchers. Go durations.
	Debounce string `json:"debounce,omitempty"`
	MaxWait  string `json:"maxWait,omitempty"`
	Review   string `json:"review,omitempty"`
	// MaxProposals caps the work proposals one pass may file.
	MaxProposals int `json:"maxProposals,omitempty"`
	// Budget is how many proposals the owner sees per day before acceptance adjusts it; the rest wait.
	Budget int `json:"budget,omitempty"`
	// HoldAfter is how long done work must stay quiet (nothing attached) before it counts as held.
	HoldAfter string `json:"holdAfter,omitempty"`
}

// DefaultConfig is what init writes and what a missing inkwell.json means.
func DefaultConfig() Config {
	return Config{
		Agents: map[string][]string{
			// Runs are unattended: nothing may stop to ask for permission (the same flags Fennec launches with).
			"claude": {"env", "IS_SANDBOX=1", "claude", "--permission-mode", "bypassPermissions"},
			"codex":  {"codex", "-c", `sandbox_mode="danger-full-access"`, "-c", `approval_policy="never"`},
		},
		Agent:        "claude",
		Thinker:      []string{"claude", "-p", "--permission-mode", "plan"},
		Knowledge:    "knowledge",
		Debounce:     "30s",
		MaxWait:      "5m",
		Review:       "6h",
		MaxProposals: 5,
		Budget:       5,
		HoldAfter:    "72h",
	}
}

// Desk is an open desk.
type Desk struct {
	Dir     string
	Config  Config
	Backend backend.Backend
	// ID tells this desk's terminals apart from other desks' in hc.
	ID  string
	now func() time.Time
}

// Open loads the desk in dir. A desk without inkwell.json uses the default config.
func Open(dir string, b backend.Backend) (*Desk, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return nil, err
	}
	cfg := DefaultConfig()
	data, err := os.ReadFile(filepath.Join(abs, "inkwell.json"))
	switch {
	case err == nil:
		var c Config
		if err := json.Unmarshal(data, &c); err != nil {
			return nil, fmt.Errorf("inkwell.json: %w", err)
		}
		if len(c.Agents) > 0 {
			cfg.Agents = c.Agents
		}
		if c.Agent != "" {
			cfg.Agent = c.Agent
		}
		cfg.Workdir = c.Workdir
		if len(c.Thinker) > 0 {
			cfg.Thinker = c.Thinker
		}
		if c.Knowledge != "" {
			cfg.Knowledge = c.Knowledge
		}
		cfg.Listen = c.Listen
		cfg.IngestToken = c.IngestToken
		for _, kv := range []struct {
			dst *string
			v   string
		}{{&cfg.Debounce, c.Debounce}, {&cfg.MaxWait, c.MaxWait}, {&cfg.Review, c.Review}, {&cfg.HoldAfter, c.HoldAfter}} {
			if kv.v != "" {
				if _, err := time.ParseDuration(kv.v); err != nil {
					return nil, fmt.Errorf("inkwell.json: %w", err)
				}
				*kv.dst = kv.v
			}
		}
		if c.MaxProposals > 0 {
			cfg.MaxProposals = c.MaxProposals
		}
		if c.Budget > 0 {
			cfg.Budget = c.Budget
		}
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	if _, ok := cfg.Agents[cfg.Agent]; !ok {
		return nil, fmt.Errorf("inkwell.json: default agent %q is not in agents", cfg.Agent)
	}
	for name, argv := range cfg.Agents {
		if len(argv) == 0 || argv[0] == "" {
			return nil, fmt.Errorf("inkwell.json: agent %q has no command", name)
		}
	}
	sum := sha256.Sum256([]byte(abs))
	return &Desk{Dir: abs, Config: cfg, Backend: b, ID: hex.EncodeToString(sum[:])[:8], now: time.Now}, nil
}

// Init writes a starting inkwell.json and charter into dir, leaving existing files alone.
func Init(dir string) ([]string, error) {
	var wrote []string
	write := func(name string, data []byte) error {
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); err == nil {
			return nil
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(path, data, 0o644); err != nil {
			return err
		}
		wrote = append(wrote, path)
		return nil
	}
	cfg, _ := json.MarshalIndent(DefaultConfig(), "", "  ")
	charter := `---
type: Charter
title: Charter
description: Who this project is for, what matters, and what we won't do.
---

# Charter

Who this is for:

What matters:

What we won't do:
`
	return wrote, errors.Join(
		write("inkwell.json", append(cfg, '\n')),
		write(filepath.Join("knowledge", "charter.md"), []byte(charter)),
	)
}

func (d *Desk) state(name string) string { return filepath.Join(d.Dir, ".inkwell", name) }

// StatePath is a file under the desk's .inkwell directory.
func (d *Desk) StatePath(name string) string { return d.state(name) }

// KnowledgeDir is the OKF bundle directory.
func (d *Desk) KnowledgeDir() string {
	if filepath.IsAbs(d.Config.Knowledge) {
		return d.Config.Knowledge
	}
	return filepath.Join(d.Dir, d.Config.Knowledge)
}

// Duration reads one of the config's durations, falling back to def.
func Duration(s string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(s); err == nil && v > 0 {
		return v
	}
	return def
}

// Stamp is the time format of every record: RFC 3339 with fixed-width milliseconds, so stamps compare as strings.
const Stamp = "2006-01-02T15:04:05.000Z07:00"

func (d *Desk) stamp() string { return d.now().UTC().Format(Stamp) }

func (d *Desk) lock() (func(), error) { return store.Lock(filepath.Join(d.Dir, ".inkwell")) }

// Workdir is where runs start.
func (d *Desk) Workdir() string {
	if d.Config.Workdir == "" {
		return d.Dir
	}
	if filepath.IsAbs(d.Config.Workdir) {
		return d.Config.Workdir
	}
	return filepath.Join(d.Dir, d.Config.Workdir)
}

// Events returns the event log, oldest first.
func (d *Desk) Events() ([]Event, error) { return store.Read[Event](d.state("events.jsonl")) }

// appendEvent adds an event unless one with the same watcher and key exists. Callers hold the lock.
func (d *Desk) appendEvent(watcher, key, body string, refs ...string) (Event, bool, error) {
	events, err := d.Events()
	if err != nil {
		return Event{}, false, err
	}
	for _, e := range events {
		if e.Watcher == watcher && e.Key == key {
			return e, false, nil
		}
	}
	e := Event{ID: fmt.Sprintf("E-%04d", len(events)+1), Watcher: watcher, At: d.stamp(), Key: key, Body: body, Refs: refs}
	return e, true, store.Append(d.state("events.jsonl"), e)
}

// Emit records an event from a watcher. A repeated key is ignored, so a source may report the same thing twice.
func (d *Desk) Emit(watcher, key, body string) (Event, bool, error) {
	if w, ok := d.watcher(watcher); !ok || w.Status == WatcherRetired {
		return Event{}, false, fmt.Errorf("no running watcher %q", watcher)
	}
	unlock, err := d.lock()
	if err != nil {
		return Event{}, false, err
	}
	defer unlock()
	if key == "" {
		sum := sha256.Sum256([]byte(body))
		key = hex.EncodeToString(sum[:12])
	}
	return d.appendEvent(watcher, key, body)
}

// Watchers lists the built-in watchers and the desk's own, each with its scoreboard row.
func (d *Desk) Watchers() ([]WatcherView, error) {
	recs, err := store.Read[watcherRecord](d.state("watchers.jsonl"))
	if err != nil {
		return nil, err
	}
	list := append([]Watcher(nil), builtin...)
	index := map[string]int{}
	for i, w := range list {
		index[w.ID] = i
	}
	for _, r := range recs {
		switch r.Kind {
		case "defined":
			if r.Watcher == nil {
				continue
			}
			if i, ok := index[r.Watcher.ID]; ok {
				if list[i].Kind != KindRequest && list[i].Kind != KindRuns {
					list[i] = *r.Watcher
				}
				continue
			}
			index[r.Watcher.ID] = len(list)
			list = append(list, *r.Watcher)
		case "status":
			if i, ok := index[r.ID]; ok && list[i].Kind != KindRequest && list[i].Kind != KindRuns {
				list[i].Status = r.Status
			}
		}
	}
	items, err := d.Items()
	if err != nil {
		return nil, err
	}
	views := make([]WatcherView, len(list))
	for i, w := range list {
		views[i].Watcher = w
	}
	for _, it := range items {
		for _, id := range it.Watchers {
			i, ok := index[id]
			if !ok {
				continue
			}
			s := &views[i].Score
			s.Proposals++
			switch {
			case it.Status == Rejected && it.Blame == BlameProposal:
				s.BadFix++
			case it.Status == Rejected:
				s.Rejected++
			case it.Accepted:
				s.Accepted++
			default:
				s.Open++
			}
			switch it.Status {
			case Held:
				s.Held++
			case Recurred:
				s.Recurred++
			}
		}
	}
	return views, nil
}

func (d *Desk) watcher(id string) (Watcher, bool) {
	views, err := d.Watchers()
	if err != nil {
		return Watcher{}, false
	}
	for _, v := range views {
		if v.ID == id {
			return v.Watcher, true
		}
	}
	return Watcher{}, false
}

// Items lists every proposal with its current status, newest first.
func (d *Desk) Items() ([]Item, error) {
	recs, err := store.Read[proposalRecord](d.state("proposals.jsonl"))
	if err != nil {
		return nil, err
	}
	var items []Item
	index := map[string]int{}
	for _, r := range recs {
		switch r.Kind {
		case "proposed":
			if r.Proposal != nil {
				index[r.Proposal.ID] = len(items)
				it := Item{Proposal: *r.Proposal, Status: Proposed, Created: r.At, Updated: r.At, Rank: len(items) + 1}
				if r.Status == Waiting {
					it.Status = Waiting
				} else {
					it.Surfaced = r.At
				}
				items = append(items, it)
			}
		case "blame":
			if i, ok := index[r.ID]; ok {
				items[i].Blame = r.Blame
			}
		case "rank":
			if i, ok := index[r.ID]; ok {
				items[i].Rank = r.Rank
			}
		case "attached":
			if i, ok := index[r.ID]; ok {
				items[i].Events = union(items[i].Events, r.Events)
				items[i].Watchers = union(items[i].Watchers, r.Watchers)
				items[i].Updated = r.At
			}
		case "status":
			i, ok := index[r.ID]
			if !ok {
				continue
			}
			it := &items[i]
			it.Status, it.Updated = r.Status, r.At
			if r.Note != "" {
				it.Note = r.Note
			}
			switch r.Status {
			case Accepted:
				it.Decided, it.Accepted = true, true
				if r.By == "request" {
					it.ByRequest = true
				} else {
					it.DecidedAt = r.At
				}
			case Rejected:
				it.Decided, it.Accepted, it.DecidedAt = true, false, r.At
			case Proposed:
				if it.Surfaced == "" {
					it.Surfaced = r.At
				}
			case Done:
				it.DoneAt = r.At
			}
		}
	}
	for i, j := 0, len(items)-1; i < j; i, j = i+1, j-1 {
		items[i], items[j] = items[j], items[i]
	}
	return items, nil
}

// Item returns one proposal by id (P-0003, p3 or 3).
func (d *Desk) Item(id string) (Item, error) {
	id = NormalizeID("P", id)
	items, err := d.Items()
	if err != nil {
		return Item{}, err
	}
	for _, it := range items {
		if it.ID == id {
			return it, nil
		}
	}
	return Item{}, fmt.Errorf("no proposal %s", id)
}

// NormalizeID turns "3", "p3" or "P-0003" into "P-0003".
func NormalizeID(prefix, id string) string {
	id = strings.ToUpper(strings.TrimSpace(id))
	id = strings.TrimPrefix(id, prefix+"-")
	id = strings.TrimPrefix(id, prefix)
	var n int
	if _, err := fmt.Sscanf(id, "%d", &n); err == nil && fmt.Sprint(n) == strings.TrimLeft(id, "0") {
		return fmt.Sprintf("%s-%04d", prefix, n)
	}
	return prefix + "-" + id
}

func (d *Desk) setStatus(id, status, note, by string) error {
	return store.Append(d.state("proposals.jsonl"), proposalRecord{Kind: "status", At: d.stamp(), ID: id, Status: status, Note: note, By: by})
}

// file records a new proposal and returns it with its id. Callers hold the lock.
func (d *Desk) file(p Proposal) (Proposal, error) { return d.fileAs(p, "") }

func (d *Desk) fileAs(p Proposal, status string) (Proposal, error) {
	recs, err := store.Read[proposalRecord](d.state("proposals.jsonl"))
	if err != nil {
		return p, err
	}
	n := 0
	for _, r := range recs {
		if r.Kind == "proposed" {
			n++
		}
	}
	p.ID = fmt.Sprintf("P-%04d", n+1)
	return p, store.Append(d.state("proposals.jsonl"), proposalRecord{Kind: "proposed", At: d.stamp(), Proposal: &p, Status: status})
}

// Propose files a proposal for the owner to decide. It must cite at least one existing event: no signal, no proposal.
func (d *Desk) Propose(p Proposal) (Item, error) { return d.propose(p, "") }

// ProposeWaiting files a proposal that waits for room in the owner's daily budget.
func (d *Desk) ProposeWaiting(p Proposal) (Item, error) { return d.propose(p, Waiting) }

func (d *Desk) propose(p Proposal, status string) (Item, error) {
	if p.Kind == "" {
		p.Kind = ProposalWork
	}
	switch p.Kind {
	case ProposalWork:
		if len(p.Events) == 0 {
			return Item{}, errors.New("no signal, no proposal: cite at least one event")
		}
		if strings.TrimSpace(p.Title) == "" || strings.TrimSpace(p.Task) == "" {
			return Item{}, errors.New("a proposal needs a title and a task")
		}
	case ProposalWatcher:
		if p.Change == nil {
			return Item{}, errors.New("a watcher proposal needs a change")
		}
		if strings.TrimSpace(p.Why) == "" {
			return Item{}, errors.New("a watcher proposal needs a why")
		}
		if err := d.checkChange(*p.Change); err != nil {
			return Item{}, err
		}
		if p.Title == "" {
			p.Title = fmt.Sprintf("%s watcher %s", strings.ToUpper(p.Change.Action[:1])+p.Change.Action[1:], p.Change.Watcher.ID)
		}
		if p.Task == "" {
			p.Task = describeChange(*p.Change)
		}
	default:
		return Item{}, fmt.Errorf("unknown proposal kind %q", p.Kind)
	}
	if p.Agent != "" {
		if _, ok := d.Config.Agents[p.Agent]; !ok {
			return Item{}, fmt.Errorf("no agent %q", p.Agent)
		}
	}
	unlock, err := d.lock()
	if err != nil {
		return Item{}, err
	}
	events, err := d.Events()
	if err != nil {
		unlock()
		return Item{}, err
	}
	byID := map[string]Event{}
	for _, e := range events {
		byID[e.ID] = e
	}
	seen := map[string]bool{}
	p.Watchers = nil
	for i, id := range p.Events {
		id = NormalizeID("E", id)
		p.Events[i] = id
		e, ok := byID[id]
		if !ok {
			unlock()
			return Item{}, fmt.Errorf("no event %s", id)
		}
		if !seen[e.Watcher] {
			seen[e.Watcher] = true
			p.Watchers = append(p.Watchers, e.Watcher)
		}
	}
	p, err = d.fileAs(p, status)
	unlock()
	if err != nil {
		return Item{}, err
	}
	return d.Item(p.ID)
}

// Request is the request watcher: the owner's own words become an event, the event becomes an accepted proposal,
// and the proposal goes straight to a run. Agent picks the backend agent; empty means the default.
func (d *Desk) Request(ctx context.Context, text, agent string) (Item, RunView, error) {
	text = strings.TrimSpace(text)
	if text == "" {
		return Item{}, RunView{}, errors.New("empty request")
	}
	if agent != "" {
		if _, ok := d.Config.Agents[agent]; !ok {
			return Item{}, RunView{}, fmt.Errorf("no agent %q", agent)
		}
	}
	unlock, err := d.lock()
	if err != nil {
		return Item{}, RunView{}, err
	}
	events, err := d.Events()
	if err != nil {
		unlock()
		return Item{}, RunView{}, err
	}
	e, _, err := d.appendEvent("request", fmt.Sprintf("request-%d", len(events)+1), text)
	if err != nil {
		unlock()
		return Item{}, RunView{}, err
	}
	p, err := d.file(Proposal{Kind: ProposalWork, Events: []string{e.ID}, Watchers: []string{"request"}, Title: Title(text), Task: text, Agent: agent})
	if err == nil {
		err = d.setStatus(p.ID, Accepted, "", "request")
	}
	unlock()
	if err != nil {
		return Item{}, RunView{}, err
	}
	it, err := d.Item(p.ID)
	if err != nil {
		return Item{}, RunView{}, err
	}
	run, err := d.start(ctx, it)
	if err != nil {
		return it, RunView{}, err
	}
	it, _ = d.Item(p.ID)
	return it, run, nil
}

// Decide records the owner's decision. A rejection needs its one line of why; an acceptance starts the run.
func (d *Desk) Decide(ctx context.Context, id string, accept bool, note string) (Item, *RunView, error) {
	it, err := d.Item(id)
	if err != nil {
		return Item{}, nil, err
	}
	if !it.Decidable() {
		return it, nil, fmt.Errorf("%s is already %s", it.ID, it.Status)
	}
	note = strings.TrimSpace(note)
	if !accept {
		if note == "" {
			return it, nil, errors.New("say why when rejecting: it is how inkwell learns your taste")
		}
		if err := d.setStatus(it.ID, Rejected, note, "owner"); err != nil {
			return it, nil, err
		}
		it, err = d.Item(it.ID)
		return it, nil, err
	}
	if err := d.setStatus(it.ID, Accepted, note, "owner"); err != nil {
		return it, nil, err
	}
	it, _ = d.Item(it.ID)
	if it.Kind == ProposalWatcher {
		if err := d.applyChange(*it.Change); err != nil {
			_ = d.setStatus(it.ID, Failed, err.Error(), "inkwell")
			return it, nil, err
		}
		if err := d.setStatus(it.ID, Done, "", "inkwell"); err != nil {
			return it, nil, err
		}
		it, err = d.Item(it.ID)
		return it, nil, err
	}
	// A trial watcher whose proposal was accepted has earned its place.
	for _, id := range it.Watchers {
		if w, ok := d.watcher(id); ok && w.Status == WatcherTrial {
			_ = d.SetWatcherStatus(id, WatcherActive)
		}
	}
	run, err := d.start(ctx, it)
	if err != nil {
		return it, nil, err
	}
	it, _ = d.Item(it.ID)
	return it, &run, nil
}

// Prompt is what the agent is given for an item. A request is passed through as the owner wrote it.
func Prompt(it Item) string {
	if it.FromRequest() {
		return it.Task
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n\n", it.Title)
	if it.Why != "" {
		fmt.Fprintf(&b, "Why: %s\n\n", it.Why)
	}
	fmt.Fprintf(&b, "Task: %s\n", it.Task)
	if it.Check != "" {
		fmt.Fprintf(&b, "\nHow we will know it worked: %s\n", it.Check)
	}
	return b.String()
}

// Title is the first line of text, cut to about 72 columns.
func Title(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	line = strings.TrimSpace(line)
	if utf8.RuneCountInString(line) <= 72 {
		return line
	}
	r := []rune(line)
	return strings.TrimSpace(string(r[:71])) + "…"
}

// Runs lists every run with its latest state, newest first.
func (d *Desk) Runs() ([]RunView, error) {
	recs, err := store.Read[runRecord](d.state("runs.jsonl"))
	if err != nil {
		return nil, err
	}
	var runs []RunView
	index := map[string]int{}
	for _, r := range recs {
		switch r.Kind {
		case "started":
			if r.Run != nil {
				index[r.Run.ID] = len(runs)
				runs = append(runs, RunView{Run: *r.Run, State: RunStarting, Started: r.At, Updated: r.At})
			}
		case "state":
			if i, ok := index[r.ID]; ok {
				runs[i].State, runs[i].Turn, runs[i].Exit, runs[i].Updated = r.State, r.Turn, r.Exit, r.At
			}
		}
	}
	for i, j := 0, len(runs)-1; i < j; i, j = i+1, j-1 {
		runs[i], runs[j] = runs[j], runs[i]
	}
	return runs, nil
}

func (d *Desk) labels() map[string]string { return map[string]string{"inkwell.desk": d.ID} }

// start runs an accepted item on its agent.
func (d *Desk) start(ctx context.Context, it Item) (RunView, error) {
	agent := it.Agent
	if agent == "" {
		agent = d.Config.Agent
	}
	argv, ok := d.Config.Agents[agent]
	if !ok {
		return RunView{}, fmt.Errorf("no agent %q", agent)
	}
	unlock, err := d.lock()
	if err != nil {
		return RunView{}, err
	}
	defer unlock()
	recs, err := store.Read[runRecord](d.state("runs.jsonl"))
	if err != nil {
		return RunView{}, err
	}
	n := 0
	for _, r := range recs {
		if r.Kind == "started" {
			n++
		}
	}
	id := fmt.Sprintf("R-%04d", n+1)
	name := fmt.Sprintf("ink-%s-r%04d", d.ID[:6], n+1)
	labels := d.labels()
	labels["inkwell.run"] = id
	labels["inkwell.proposal"] = it.ID
	full := append(append([]string(nil), argv...), Prompt(it))
	if agentprep.IsClaude(argv) && os.Getenv("INKWELL_NO_TRUST") == "" {
		// Claude Code would stop at its folder-trust prompt with nobody to answer.
		if profile, err := agentprep.ClaudeProfile(); err == nil {
			if err := agentprep.TrustClaude(profile, d.Workdir()); err != nil {
				_, _, _ = d.appendEvent("runs", it.ID+":trust", fmt.Sprintf("could not mark %s trusted for Claude Code: %v", d.Workdir(), err))
			}
		}
	}
	t, err := d.Backend.Start(ctx, backend.Spec{Name: name, Workdir: d.Workdir(), Argv: full, Labels: labels})
	if err != nil {
		_, _, _ = d.appendEvent("runs", it.ID+":start-failed", fmt.Sprintf("%s could not start on %s: %v", it.ID, agent, err))
		_ = d.setStatus(it.ID, Failed, err.Error(), "inkwell")
		return RunView{}, err
	}
	run := Run{ID: id, Proposal: it.ID, Agent: agent, Terminal: t.Address, Name: name, Workdir: d.Workdir()}
	if err := store.Append(d.state("runs.jsonl"), runRecord{Kind: "started", At: d.stamp(), Run: &run}); err != nil {
		return RunView{}, err
	}
	_, _, _ = d.appendEvent("runs", id+":started", fmt.Sprintf("%s started %s on %s in %s", id, it.ID, agent, t.Address))
	if err := d.setStatus(it.ID, Running, "", "inkwell"); err != nil {
		return RunView{}, err
	}
	return RunView{Run: run, State: RunStarting, Started: d.stamp(), Updated: d.stamp()}, nil
}

// RunState maps what hc reports to a run state.
func RunState(t backend.Terminal) string {
	if t.State == "finished" {
		if t.ExitCode != nil && *t.ExitCode == 0 {
			return RunExited
		}
		return RunFailed
	}
	switch t.Status {
	case "working":
		return RunWorking
	case "blocked":
		return RunBlocked
	case "error":
		return RunError
	case "done", "idle":
		if t.Turn > 0 {
			return RunDone
		}
		return RunStarting
	case "":
		return RunWorking
	}
	return RunWorking
}

func proposalStatus(run string) string {
	switch run {
	case RunDone, RunExited:
		return Done
	case RunFailed, RunError, RunGone:
		return Failed
	}
	return Running
}

// Sync asks the backend how every run is doing and records what changed, as run states, as events on the runs
// watcher and as proposal statuses. It reports whether anything changed.
//
// The lock is taken before asking the backend: start holds it from launching a terminal until the run is recorded, so
// a list taken earlier can't make a brand-new run look gone.
func (d *Desk) Sync(ctx context.Context) (bool, error) {
	unlock, err := d.lock()
	if err != nil {
		return false, err
	}
	defer unlock()
	terms, err := d.Backend.List(ctx, d.labels())
	if err != nil {
		return false, err
	}
	byAddr := map[string]backend.Terminal{}
	for _, t := range terms {
		byAddr[t.Address] = t
	}
	runs, err := d.Runs()
	if err != nil {
		return false, err
	}
	items, err := d.Items()
	if err != nil {
		return false, err
	}
	status := map[string]string{}
	for _, it := range items {
		status[it.ID] = it.Status
	}
	changed := false
	for _, r := range runs {
		t, ok := byAddr[r.Terminal]
		state, turn, exit := RunGone, r.Turn, r.Exit
		if ok {
			state, turn, exit = RunState(t), t.Turn, t.ExitCode
		}
		if state == r.State && turn == r.Turn && equalExit(exit, r.Exit) {
			continue
		}
		changed = true
		if err := store.Append(d.state("runs.jsonl"), runRecord{Kind: "state", At: d.stamp(), ID: r.ID, State: state, Turn: turn, Exit: exit}); err != nil {
			return changed, err
		}
		body := fmt.Sprintf("%s (%s, %s) %s", r.ID, r.Proposal, r.Agent, state)
		if turn > 0 {
			body += fmt.Sprintf(", turn %d", turn)
		}
		if exit != nil {
			body += fmt.Sprintf(", exit %d", *exit)
		}
		if _, _, err := d.appendEvent("runs", fmt.Sprintf("%s:%s:%d", r.ID, state, turn), body); err != nil {
			return changed, err
		}
		if want := proposalStatus(state); status[r.Proposal] != want && status[r.Proposal] != Rejected {
			if err := d.setStatus(r.Proposal, want, "", "inkwell"); err != nil {
				return changed, err
			}
			status[r.Proposal] = want
		}
	}
	return changed, nil
}

func equalExit(a, b *int) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func union(a, b []string) []string {
	seen := map[string]bool{}
	for _, x := range a {
		seen[x] = true
	}
	for _, x := range b {
		if !seen[x] {
			seen[x] = true
			a = append(a, x)
		}
	}
	return a
}

var watcherID = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,21}$`)

var fileName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

// MaxWatcherFile caps one file of a watcher's program.
const MaxWatcherFile = 64 * 1024

// CheckWatcher validates a watcher definition at the trust boundary (the owner's CLI or the agent's answer).
func CheckWatcher(w Watcher) error {
	if !watcherID.MatchString(w.ID) {
		return fmt.Errorf("watcher id %q: 1-22 of a-z 0-9 _ -", w.ID)
	}
	if w.ID == "request" || w.ID == "runs" {
		return fmt.Errorf("%s is built in", w.ID)
	}
	if w.Kind != KindProcess {
		return fmt.Errorf("watcher kind %q: a watcher is a process", w.Kind)
	}
	if strings.TrimSpace(w.Spec["command"]) == "" {
		return errors.New("a watcher needs a command")
	}
	if strings.TrimSpace(w.Purpose) == "" {
		return errors.New("a watcher needs a purpose")
	}
	return nil
}

func checkFiles(files map[string]string) error {
	for name, data := range files {
		if !fileName.MatchString(name) {
			return fmt.Errorf("watcher file %q: a plain file name (letters, digits, . _ -)", name)
		}
		if len(data) > MaxWatcherFile {
			return fmt.Errorf("watcher file %s is %d bytes; the limit is %d", name, len(data), MaxWatcherFile)
		}
	}
	return nil
}

// WatcherDir is where a watcher's program lives and runs: watchers/<id> in the desk.
func (d *Desk) WatcherDir(id string) string { return filepath.Join(d.Dir, "watchers", id) }

func (d *Desk) checkChange(c WatcherChange) error {
	cur, exists := d.watcher(c.Watcher.ID)
	switch c.Action {
	case ChangeCreate:
		if exists && cur.Status != WatcherRetired {
			return fmt.Errorf("watcher %s exists; tune it instead", c.Watcher.ID)
		}
		return errors.Join(CheckWatcher(c.Watcher), checkFiles(c.Files))
	case ChangeTune:
		if !exists {
			return fmt.Errorf("no watcher %s to tune", c.Watcher.ID)
		}
		return errors.Join(CheckWatcher(c.Watcher), checkFiles(c.Files))
	case ChangeRetire:
		if !exists {
			return fmt.Errorf("no watcher %s to retire", c.Watcher.ID)
		}
		if cur.Kind == KindRequest || cur.Kind == KindRuns {
			return fmt.Errorf("%s is built in", c.Watcher.ID)
		}
		return nil
	}
	return fmt.Errorf("watcher change %q: create, tune or retire", c.Action)
}

func describeChange(c WatcherChange) string {
	w := c.Watcher
	if c.Action == ChangeRetire {
		return "Retire watcher " + w.ID + "."
	}
	parts := []string{fmt.Sprintf("%s watcher %s: %s", c.Action, w.ID, w.Purpose), "command: " + w.Spec["command"]}
	for _, name := range sortedKeys(c.Files) {
		parts = append(parts, fmt.Sprintf("file %s (%d bytes)", name, len(c.Files[name])))
	}
	return strings.Join(parts, "\n")
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// writeFiles puts a watcher's program into its directory.
func (d *Desk) writeFiles(id string, files map[string]string) error {
	dir := d.WatcherDir(id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for name, data := range files {
		mode := os.FileMode(0o644)
		if strings.HasPrefix(data, "#!") {
			mode = 0o755
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(data), mode); err != nil {
			return err
		}
	}
	return nil
}

func (d *Desk) applyChange(c WatcherChange) error {
	if err := d.checkChange(c); err != nil {
		return err
	}
	switch c.Action {
	case ChangeRetire:
		return d.SetWatcherStatus(c.Watcher.ID, WatcherRetired)
	case ChangeCreate:
		if err := d.writeFiles(c.Watcher.ID, c.Files); err != nil {
			return err
		}
		w := c.Watcher
		w.By, w.Status = "agent", WatcherTrial
		return d.defineWatcher(w)
	default:
		if err := d.writeFiles(c.Watcher.ID, c.Files); err != nil {
			return err
		}
		cur, _ := d.watcher(c.Watcher.ID)
		w := c.Watcher
		w.By, w.Status = cur.By, cur.Status
		return d.defineWatcher(w)
	}
}

func (d *Desk) defineWatcher(w Watcher) error {
	unlock, err := d.lock()
	if err != nil {
		return err
	}
	defer unlock()
	recs, err := store.Read[watcherRecord](d.state("watchers.jsonl"))
	if err != nil {
		return err
	}
	// The record count makes every definition's revision unique, however fast they come.
	w.Rev = fmt.Sprintf("%d", len(recs)+1)
	return store.Append(d.state("watchers.jsonl"), watcherRecord{Kind: "defined", At: d.stamp(), Watcher: &w})
}

// AddWatcher is the owner adding a watcher directly. It is active at once: the owner approved it by adding it.
func (d *Desk) AddWatcher(w Watcher) error {
	if w.Kind == "" {
		w.Kind = KindProcess
	}
	if err := CheckWatcher(w); err != nil {
		return err
	}
	if cur, ok := d.watcher(w.ID); ok && cur.Status != WatcherRetired {
		return fmt.Errorf("watcher %s exists", w.ID)
	}
	w.By, w.Status = "owner", WatcherActive
	return d.defineWatcher(w)
}

// SetWatcherStatus moves a watcher between trial, active and retired.
func (d *Desk) SetWatcherStatus(id, status string) error {
	w, ok := d.watcher(id)
	if !ok {
		return fmt.Errorf("no watcher %s", id)
	}
	if w.Kind == KindRequest || w.Kind == KindRuns {
		return fmt.Errorf("%s is built in", id)
	}
	switch status {
	case WatcherTrial, WatcherActive, WatcherRetired:
	default:
		return fmt.Errorf("watcher status %q", status)
	}
	unlock, err := d.lock()
	if err != nil {
		return err
	}
	defer unlock()
	return store.Append(d.state("watchers.jsonl"), watcherRecord{Kind: "status", At: d.stamp(), ID: id, Status: status})
}

// Attach adds events to an existing proposal instead of filing a duplicate. Attaching to a done proposal means its
// problem came back: it becomes recurred and open again.
func (d *Desk) Attach(id string, eventIDs []string) (Item, error) {
	it, err := d.Item(id)
	if err != nil {
		return Item{}, err
	}
	if len(eventIDs) == 0 {
		return it, errors.New("attach needs events")
	}
	events, err := d.Events()
	if err != nil {
		return it, err
	}
	byID := map[string]Event{}
	for _, e := range events {
		byID[e.ID] = e
	}
	var ids, watchers []string
	for _, e := range eventIDs {
		e = NormalizeID("E", e)
		ev, ok := byID[e]
		if !ok {
			return it, fmt.Errorf("no event %s", e)
		}
		ids = append(ids, e)
		watchers = union(watchers, []string{ev.Watcher})
	}
	unlock, err := d.lock()
	if err != nil {
		return it, err
	}
	err = store.Append(d.state("proposals.jsonl"), proposalRecord{Kind: "attached", At: d.stamp(), ID: it.ID, Events: ids, Watchers: watchers})
	if err == nil && (it.Status == Done || it.Status == Held) {
		err = d.setStatus(it.ID, Recurred, "", "inkwell")
	}
	unlock()
	if err != nil {
		return it, err
	}
	return d.Item(it.ID)
}

type digestRecord struct {
	Proposal string `json:"proposal"`
	Pass     string `json:"pass"`
	How      string `json:"how"`
	At       string `json:"at"`
}

// Undigested lists rejected proposals whose reason has not yet become knowledge (or an explained skip).
func (d *Desk) Undigested() ([]Item, error) {
	recs, err := store.Read[digestRecord](d.state("digested.jsonl"))
	if err != nil {
		return nil, err
	}
	done := map[string]bool{}
	for _, r := range recs {
		done[r.Proposal] = true
	}
	items, err := d.Items()
	if err != nil {
		return nil, err
	}
	var out []Item
	for _, it := range items {
		if it.Status == Rejected && !done[it.ID] {
			out = append(out, it)
		}
	}
	return out, nil
}

// MarkDigested records that a rejection was turned into knowledge or skipped with a reason.
func (d *Desk) MarkDigested(proposal, pass, how string) error {
	return store.Append(d.state("digested.jsonl"), digestRecord{Proposal: proposal, Pass: pass, How: how, At: d.stamp()})
}

// Signal is one line a watcher saw.
type Signal struct {
	Key  string
	Body string
}

// EmitMany records signals from one watcher, skipping keys already seen, up to limit new events (0: no limit). It
// reads the log once, so a poll that prints the same long list every time stays cheap. It returns the new events.
func (d *Desk) EmitMany(watcher string, signals []Signal, limit int) ([]Event, error) {
	unlock, err := d.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	events, err := d.Events()
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	for _, e := range events {
		if e.Watcher == watcher {
			seen[e.Key] = true
		}
	}
	var out []Event
	n := len(events)
	for _, s := range signals {
		if limit > 0 && len(out) >= limit {
			break
		}
		if s.Key == "" {
			sum := sha256.Sum256([]byte(s.Body))
			s.Key = hex.EncodeToString(sum[:12])
		}
		if seen[s.Key] || strings.TrimSpace(s.Body) == "" {
			continue
		}
		seen[s.Key] = true
		n++
		e := Event{ID: fmt.Sprintf("E-%04d", n), Watcher: watcher, At: d.stamp(), Key: s.Key, Body: s.Body}
		if err := store.Append(d.state("events.jsonl"), e); err != nil {
			return out, err
		}
		out = append(out, e)
	}
	return out, nil
}

// Running reports whether a watcher exists and is not retired.
func (d *Desk) Running(id string) bool {
	w, ok := d.watcher(id)
	return ok && w.Status != WatcherRetired
}

// SetBlame records what a rejection counts against.
func (d *Desk) SetBlame(id, blame string) error {
	it, err := d.Item(id)
	if err != nil {
		return err
	}
	if it.Status != Rejected {
		return fmt.Errorf("%s is %s, not rejected", it.ID, it.Status)
	}
	if blame != BlameWatcher && blame != BlameProposal {
		return fmt.Errorf("blame %q: watcher or proposal", blame)
	}
	return store.Append(d.state("proposals.jsonl"), proposalRecord{Kind: "blame", At: d.stamp(), ID: it.ID, Blame: blame})
}

// SetRanks reorders proposals: ids[0] comes first. Only waiting and open proposals are ranked.
func (d *Desk) SetRanks(ids []string) error {
	unlock, err := d.lock()
	if err != nil {
		return err
	}
	defer unlock()
	// A newer ranking always comes before an older one, so each ranking starts below every earlier one.
	base := -int(d.now().UnixMilli()) * 1000
	for i, id := range ids {
		if err := store.Append(d.state("proposals.jsonl"), proposalRecord{Kind: "rank", At: d.stamp(), ID: NormalizeID("P", id), Rank: base + i}); err != nil {
			return err
		}
	}
	return nil
}

// MarkHeld records that a done proposal's fix held.
func (d *Desk) MarkHeld(id, note string) error {
	it, err := d.Item(id)
	if err != nil {
		return err
	}
	if it.Status != Done {
		return fmt.Errorf("%s is %s; only done work can hold", it.ID, it.Status)
	}
	return d.setStatus(it.ID, Held, note, "inkwell")
}

// HoldQuiet marks done work held when nothing about it came back for the given time. It returns the ids it marked.
func (d *Desk) HoldQuiet(after time.Duration) ([]string, error) {
	items, err := d.Items()
	if err != nil {
		return nil, err
	}
	var held []string
	for _, it := range items {
		if it.Status != Done || it.DoneAt == "" {
			continue
		}
		t, err := time.Parse(time.RFC3339, it.DoneAt)
		if err != nil || d.now().Sub(t) < after {
			continue
		}
		if err := d.setStatus(it.ID, Held, fmt.Sprintf("nothing came back for %s", after), "inkwell"); err != nil {
			return held, err
		}
		held = append(held, it.ID)
	}
	return held, nil
}

// Budget is how many proposals the owner sees per day, adjusted by recent acceptance: generous when the owner
// accepts most of what is proposed, tight when they don't. It returns the budget and how much of it today used.
func (d *Desk) Budget(base int) (budget, used int, err error) {
	if base < 1 {
		base = 1
	}
	items, err := d.Items()
	if err != nil {
		return 0, 0, err
	}
	today := d.now().Local().Format("2006-01-02")
	var decided []Item
	for _, it := range items { // newest first
		if it.FromRequest() || it.Kind == ProposalWatcher {
			continue
		}
		if it.Surfaced != "" {
			if t, err := time.Parse(time.RFC3339, it.Surfaced); err == nil && t.Local().Format("2006-01-02") == today {
				used++
			}
		}
		if it.DecidedAt != "" && len(decided) < 20 {
			decided = append(decided, it)
		}
	}
	budget = base
	if len(decided) >= 5 {
		acc := 0
		for _, it := range decided {
			if it.Accepted {
				acc++
			}
		}
		switch rate := acc * 100 / len(decided); {
		case rate >= 70:
			budget = max(base+1, base*3/2)
		case rate < 30:
			budget = max(1, base/2)
		}
	}
	return budget, used, nil
}

// Promote moves waiting proposals in front of the owner, best ranked first, while today's budget has room. It
// returns the ids it promoted.
func (d *Desk) Promote(base int) ([]string, error) {
	budget, used, err := d.Budget(base)
	if err != nil || used >= budget {
		return nil, err
	}
	items, err := d.Items()
	if err != nil {
		return nil, err
	}
	var waiting []Item
	for _, it := range items {
		if it.Status == Waiting {
			waiting = append(waiting, it)
		}
	}
	sort.SliceStable(waiting, func(i, j int) bool { return waiting[i].Rank < waiting[j].Rank })
	var out []string
	for _, it := range waiting {
		if used >= budget {
			break
		}
		if err := d.setStatus(it.ID, Proposed, "", "inkwell"); err != nil {
			return out, err
		}
		used++
		out = append(out, it.ID)
	}
	return out, nil
}
