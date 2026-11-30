package engine

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shiqimei/inkwell/internal/backend"
	"github.com/shiqimei/inkwell/internal/desk"
)

// fakeBackend keeps terminals in memory, with labels, so List can filter like hc does.
type fakeBackend struct {
	started []backend.Spec
	terms   map[string]*fakeTerm
	n       int
}

type fakeTerm struct {
	backend.Terminal
	labels map[string]string
}

func (f *fakeBackend) Start(_ context.Context, s backend.Spec) (backend.Terminal, error) {
	f.started = append(f.started, s)
	if f.terms == nil {
		f.terms = map[string]*fakeTerm{}
	}
	f.n++
	t := &fakeTerm{Terminal: backend.Terminal{Address: fmt.Sprintf("t%d", f.n), Name: s.Name, State: "live", Status: "working"}, labels: s.Labels}
	f.terms[t.Address] = t
	return t.Terminal, nil
}

func (f *fakeBackend) List(_ context.Context, labels map[string]string) ([]backend.Terminal, error) {
	var out []backend.Terminal
	for _, t := range f.terms {
		match := true
		for k, v := range labels {
			if t.labels[k] != v {
				match = false
			}
		}
		if match {
			out = append(out, t.Terminal)
		}
	}
	return out, nil
}

func (f *fakeBackend) Screen(context.Context, string, int) (string, error) {
	return "boom: token expired", nil
}
func (f *fakeBackend) Attach(string) error { return nil }

func (f *fakeBackend) Kill(_ context.Context, addr string) error {
	if t, ok := f.terms[addr]; ok {
		code := 143
		t.State, t.ExitCode = "finished", &code
	}
	return nil
}

func (f *fakeBackend) Remove(_ context.Context, addr string) error {
	delete(f.terms, addr)
	return nil
}

func (f *fakeBackend) crash(name string, code int) {
	for _, t := range f.terms {
		if t.Name == name && t.State == "live" {
			t.State, t.ExitCode = "finished", &code
		}
	}
}

func (f *fakeBackend) live(name string) []*fakeTerm {
	var out []*fakeTerm
	for _, t := range f.terms {
		if t.Name == name && t.State == "live" {
			out = append(out, t)
		}
	}
	return out
}

// setup makes a desk whose thinker prints answer.md, ignoring the prompt.
func setup(t *testing.T) (*Engine, *fakeBackend) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir := t.TempDir()
	if _, err := desk.Init(dir); err != nil {
		t.Fatal(err)
	}
	cfg := `{"agents": {"claude": ["claude"]}, "agent": "claude", "thinker": ["sh", "-c", "cat > .last-prompt; cat answer.md"], "debounce": "1ms", "maxProposals": 1}`
	if err := os.WriteFile(filepath.Join(dir, "inkwell.json"), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
	f := &fakeBackend{}
	d, err := desk.Open(dir, f)
	if err != nil {
		t.Fatal(err)
	}
	return New(d), f
}

func answer(t *testing.T, e *Engine, text string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(e.D.Dir, "answer.md"), []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestSuperviseWatchers(t *testing.T) {
	e, f := setup(t)
	ctx := context.Background()
	w := desk.Watcher{ID: "issues", Kind: desk.KindProcess, Purpose: "open issues", Spec: map[string]string{"command": "bash watch.sh"}}
	if err := e.D.AddWatcher(w); err != nil {
		t.Fatal(err)
	}
	supervise := func() {
		t.Helper()
		ws, err := e.D.Watchers()
		if err != nil {
			t.Fatal(err)
		}
		if err := e.Supervise(ctx, ws); err != nil {
			t.Fatal(err)
		}
	}
	name := TerminalName(e.D, "issues")
	supervise()
	if got := f.live(name); len(got) != 1 {
		t.Fatalf("live = %d", len(got))
	}
	s := f.started[0]
	argv := strings.Join(s.Argv, " ")
	if s.Workdir != e.D.WatcherDir("issues") || !strings.Contains(argv, "INKWELL_WATCHER=issues") || !strings.HasSuffix(argv, "bash -c bash watch.sh") || s.Labels["inkwell.kind"] != "watcher" {
		t.Fatalf("spec = %+v", s)
	}
	supervise()
	if len(f.started) != 1 {
		t.Fatal("started a second process while the first was live")
	}

	// A crash is reported as an event and restarted only after the backoff.
	f.crash(name, 2)
	supervise()
	events, _ := e.D.Events()
	if len(events) != 1 || !strings.Contains(events[0].Body, "watcher issues stopped (exit 2)") || !strings.Contains(events[0].Body, "token expired") {
		t.Fatalf("events = %+v", events)
	}
	if len(f.live(name)) != 0 {
		t.Fatal("restarted without waiting")
	}
	e.procs["issues"].nextStart = time.Now().Add(-time.Second)
	supervise()
	if len(f.live(name)) != 1 {
		t.Fatal("not restarted after the backoff")
	}

	// Redefining restarts it on the new command.
	if err := e.D.SetWatcherStatus("issues", desk.WatcherRetired); err != nil {
		t.Fatal(err)
	}
	w.Spec = map[string]string{"command": "bash watch2.sh"}
	if err := e.D.AddWatcher(w); err != nil {
		t.Fatal(err)
	}
	supervise() // kills the old revision
	supervise() // removes it and starts the new one
	last := strings.Join(f.started[len(f.started)-1].Argv, " ")
	if live := f.live(name); len(live) != 1 || !strings.Contains(last, "watch2.sh") {
		t.Fatalf("after redefine: live %d, last %s", len(live), last)
	}

	// Retiring stops it.
	if err := e.D.SetWatcherStatus("issues", desk.WatcherRetired); err != nil {
		t.Fatal(err)
	}
	supervise()
	supervise()
	if len(f.terms) != 0 {
		t.Fatalf("retired watcher still has terminals: %d", len(f.terms))
	}
}

func TestEmitDedups(t *testing.T) {
	e, _ := setup(t)
	if err := e.D.AddWatcher(desk.Watcher{ID: "issues", Kind: desk.KindProcess, Purpose: "p", Spec: map[string]string{"command": "x"}}); err != nil {
		t.Fatal(err)
	}
	lines := []desk.Signal{{Body: "#1 a"}, {Body: "#2 b"}}
	if got, _ := e.D.EmitMany("issues", lines, 0); len(got) != 2 {
		t.Fatalf("first = %v", got)
	}
	if got, _ := e.D.EmitMany("issues", append(lines, desk.Signal{Body: "#3 c"}), 0); len(got) != 1 || got[0].Body != "#3 c" {
		t.Fatalf("second = %v", got)
	}
}

func TestIngest(t *testing.T) {
	e, _ := setup(t)
	e.D.Config.IngestToken = "s3"
	if err := e.D.AddWatcher(desk.Watcher{ID: "hook", Kind: desk.KindProcess, Purpose: "webhooks", Spec: map[string]string{"command": "sleep infinity"}}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(e.Handler())
	defer srv.Close()
	post := func(path, auth, ctype, body string) int {
		req, _ := http.NewRequest("POST", srv.URL+path, strings.NewReader(body))
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		req.Header.Set("Content-Type", ctype)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}
	if c := post("/v1/ingest/hook", "", "text/plain", "x"); c != 401 {
		t.Fatalf("no token: %d", c)
	}
	if c := post("/v1/ingest/nope", "Bearer s3", "text/plain", "x"); c != 404 {
		t.Fatalf("unknown watcher: %d", c)
	}
	if c := post("/v1/ingest/hook", "Bearer s3", "application/json", `{"key": "k1", "body": "deploy failed"}`); c != 200 {
		t.Fatalf("json: %d", c)
	}
	if c := post("/v1/ingest/hook", "Bearer s3", "application/json", `{"key": "k1", "body": "deploy failed"}`); c != 200 {
		t.Fatalf("repeat: %d", c)
	}
	events, _ := e.D.Events()
	if len(events) != 1 || events[0].Body != "deploy failed" {
		t.Fatalf("events = %+v", events)
	}
}

const fence = "```"

func TestPassFilesProposalsWatchersAndKnowledge(t *testing.T) {
	e, _ := setup(t)
	ctx := context.Background()
	if got := e.due(); !strings.Contains(got, "first look") {
		t.Fatalf("due on a new desk = %q", got)
	}
	ev, _, err := e.D.Emit("request", "k", "users say the list is slow")
	if err != nil {
		t.Fatal(err)
	}
	answer(t, e, `## Proposal: Speed up the list
Events: `+ev.ID+`
Why: slow
Task: make it fast
Check: latency

## Proposal: Second one
Events: `+ev.ID+`
Task: over budget

## Watcher: create ci
Purpose: CI on main
Why: we can't see CI
Command: bash watch.sh
File: watch.sh
`+fence+`bash
#!/usr/bin/env bash
gh run list | "$INKWELL" emit "$INKWELL_WATCHER" -
`+fence+`

## Knowledge: fact/stack
---
type: Fact
title: Go project
description: Standard library only.
---
Go.

## Knowledge: charter
---
type: Charter
title: Mine now
description: x
---
x

Noise: nothing else`)
	rec, err := e.Pass(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Filed) != 1 || len(rec.Watchers) != 1 || len(rec.Knowledge) != 1 || rec.Noise != "nothing else" {
		t.Fatalf("record = %+v", rec)
	}
	joined := strings.Join(rec.Problems, "\n")
	if !strings.Contains(joined, "over the limit") || !strings.Contains(joined, "charter refused") {
		t.Fatalf("problems = %v", rec.Problems)
	}
	prompt, _ := os.ReadFile(filepath.Join(e.D.Dir, ".last-prompt"))
	if !strings.Contains(string(prompt), "users say the list is slow") || !strings.Contains(string(prompt), "Who this is for") {
		t.Fatalf("prompt lacks the event or the charter:\n%s", prompt)
	}
	if got := e.due(); got != "" {
		t.Fatalf("due right after a pass = %q", got)
	}

	// Accept the watcher proposal: its files are written and the watcher appears on trial.
	if _, _, err := e.D.Decide(ctx, rec.Watchers[0], true, ""); err != nil {
		t.Fatal(err)
	}
	ws, _ := e.D.Watchers()
	if w := ws[len(ws)-1]; w.ID != "ci" || w.Status != desk.WatcherTrial || w.By != "agent" || w.Spec["command"] != "bash watch.sh" {
		t.Fatalf("watcher = %+v", w)
	}
	script := filepath.Join(e.D.WatcherDir("ci"), "watch.sh")
	data, err := os.ReadFile(script)
	if err != nil || !strings.Contains(string(data), `emit "$INKWELL_WATCHER" -`) {
		t.Fatalf("watcher file: %q %v", data, err)
	}
	if st, _ := os.Stat(script); st.Mode()&0o100 == 0 {
		t.Fatal("a script starting with #! should be executable")
	}

	// Reject the work proposal: the next pass must digest it.
	if _, _, err := e.D.Decide(ctx, rec.Filed[0], false, "only one person asked"); err != nil {
		t.Fatal(err)
	}
	if got := e.due(); !strings.Contains(got, "rejected") {
		t.Fatalf("due after a rejection = %q", got)
	}
	answer(t, e, "Noise: nothing")
	rec, _ = e.Pass(ctx, "test")
	if !strings.Contains(strings.Join(rec.Problems, " "), "was not digested") {
		t.Fatalf("problems = %v", rec.Problems)
	}
	answer(t, e, `## Knowledge: taste/one-person
---
type: Taste
title: One person is not demand
description: learned from P-0001
---
P-0001 was rejected: wait for more than one report.

Noise: -`)
	rec, err = e.Pass(ctx, "test")
	if err != nil || len(rec.Digested) != 1 || rec.Digested[0] != "P-0001" {
		t.Fatalf("digest: %+v %v", rec, err)
	}
	prompt, _ = os.ReadFile(filepath.Join(e.D.Dir, ".last-prompt"))
	if !strings.Contains(string(prompt), "was not digested") {
		t.Fatal("the pass was not told about its last problems")
	}
	if und, _ := e.D.Undigested(); len(und) != 0 {
		t.Fatalf("undigested = %v", und)
	}
}

func TestOwnerEditWakesAPass(t *testing.T) {
	e, _ := setup(t)
	answer(t, e, "Noise: -")
	if _, err := e.Pass(context.Background(), "first"); err != nil {
		t.Fatal(err)
	}
	if got := e.due(); got != "" {
		t.Fatalf("due = %q", got)
	}
	if err := os.WriteFile(filepath.Join(e.D.KnowledgeDir(), "taste-mine.md"), []byte("---\ntype: Taste\ntitle: t\ndescription: d\n---\nNo dark patterns."), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := e.due(); got != "the owner edited knowledge" {
		t.Fatalf("due = %q", got)
	}
	if _, err := e.Pass(context.Background(), "edit"); err != nil {
		t.Fatal(err)
	}
	prompt, _ := os.ReadFile(filepath.Join(e.D.Dir, ".last-prompt"))
	if !strings.Contains(string(prompt), "No dark patterns.") {
		t.Fatal("owner edit not in the prompt")
	}
	if got := e.due(); got != "" {
		t.Fatalf("due after the edit was seen = %q", got)
	}
}

func TestBudgetWaitingAndPromotion(t *testing.T) {
	e, _ := setup(t)
	ctx := context.Background()
	e.D.Config.MaxProposals = 5
	e.D.Config.Budget = 2
	var ids []string
	for i := 0; i < 4; i++ {
		ev, _, err := e.D.Emit("request", fmt.Sprintf("k%d", i), fmt.Sprintf("signal %d", i))
		if err != nil {
			t.Fatal(err)
		}
		ids = append(ids, ev.ID)
	}
	var b strings.Builder
	for i, id := range ids {
		fmt.Fprintf(&b, "## Proposal: Fix %d\nEvents: %s\nTask: do %d\n\n", i, id, i)
	}
	b.WriteString("## Rank: P-0004, P-0003\n\nNoise: -")
	answer(t, e, b.String())
	rec, err := e.Pass(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(rec.Filed, ",") != "P-0001,P-0002" || strings.Join(rec.Waiting, ",") != "P-0003,P-0004" || strings.Join(rec.Ranked, ",") != "P-0004,P-0003" {
		t.Fatalf("record = %+v", rec)
	}
	prompt, _ := os.ReadFile(filepath.Join(e.D.Dir, ".last-prompt"))
	if !strings.Contains(string(prompt), "The owner sees 2 proposals a day; 0 used today") {
		t.Fatal("budget missing from the prompt")
	}
	// Nothing promotes while today's budget is used.
	if got, _ := e.D.Promote(2); len(got) != 0 {
		t.Fatalf("promoted %v with no room", got)
	}
	// A bigger budget makes room: the best ranked waiting proposal goes first.
	if got, _ := e.D.Promote(3); strings.Join(got, ",") != "P-0004" {
		t.Fatalf("promoted %v", got)
	}
	it, _ := e.D.Item("P-0003")
	if it.Status != desk.Waiting || !it.Decidable() {
		t.Fatalf("P-0003 = %+v", it)
	}
}

func TestBudgetFollowsAcceptance(t *testing.T) {
	e, _ := setup(t)
	ctx := context.Background()
	decide := func(n int, accept bool) {
		for i := 0; i < n; i++ {
			ev, _, _ := e.D.Emit("request", fmt.Sprintf("%v%d-%d", accept, i, time.Now().UnixNano()), "s")
			it, err := e.D.Propose(desk.Proposal{Events: []string{ev.ID}, Title: "t", Task: "x"})
			if err != nil {
				t.Fatal(err)
			}
			note := ""
			if !accept {
				note = "no"
			}
			if _, _, err := e.D.Decide(ctx, it.ID, accept, note); err != nil {
				t.Fatal(err)
			}
		}
	}
	decide(5, false)
	if b, _, _ := e.D.Budget(4); b != 2 {
		t.Fatalf("budget after rejections = %d", b)
	}
	decide(15, true)
	if b, _, _ := e.D.Budget(4); b != 6 {
		t.Fatalf("budget after acceptances = %d", b)
	}
}

func TestHeldBlameAndWake(t *testing.T) {
	e, _ := setup(t)
	ctx := context.Background()
	ev, _, _ := e.D.Emit("request", "a", "slow list")
	rejected, err := e.D.Propose(desk.Proposal{Events: []string{ev.ID}, Title: "Recolor", Task: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := e.D.Decide(ctx, rejected.ID, false, "colors don't matter"); err != nil {
		t.Fatal(err)
	}
	answer(t, e, "## Blame: "+rejected.ID+" watcher\n\n## Skip: "+rejected.ID+" noted in blame\n\n## Wake: 2d\ncheck the list latency after the release\n\nNoise: -")
	rec, err := e.Pass(ctx, "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(rec.Blamed) != 1 || rec.Wake == "" || !strings.Contains(rec.WakeReason, "list latency") {
		t.Fatalf("record = %+v", rec)
	}
	ws, _ := e.D.Watchers()
	if ws[0].Score.Rejected != 1 || ws[0].Score.BadFix != 0 {
		t.Fatalf("request score = %+v", ws[0].Score)
	}
	if got := e.due(); got != "" {
		t.Fatalf("woke early: %q", got)
	}
	if _, err := parseAfter("2h"); err != nil {
		t.Fatal(err)
	}
	if _, err := parseAfter("10s"); err == nil {
		t.Fatal("a 10s wake was accepted")
	}
}
