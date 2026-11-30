package engine

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shiqimei/inkwell/internal/backend"
	"github.com/shiqimei/inkwell/internal/desk"
)

type fakeBackend struct{ started []backend.Spec }

func (f *fakeBackend) Start(_ context.Context, s backend.Spec) (backend.Terminal, error) {
	f.started = append(f.started, s)
	return backend.Terminal{Address: "t1", State: "live"}, nil
}
func (f *fakeBackend) List(context.Context, map[string]string) ([]backend.Terminal, error) {
	return []backend.Terminal{{Address: "t1", State: "live", Status: "working"}}, nil
}
func (f *fakeBackend) Screen(context.Context, string, int) (string, error) { return "", nil }
func (f *fakeBackend) Attach(string) error                                 { return nil }

// setup makes a desk whose thinker prints answer.md, ignoring the prompt.
func setup(t *testing.T) (*Engine, *fakeBackend) {
	t.Helper()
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

func TestPollDedupsAndReportsFailure(t *testing.T) {
	e, _ := setup(t)
	ctx := context.Background()
	w := desk.Watcher{ID: "issues", Kind: desk.KindPoll, Purpose: "open issues", Spec: map[string]string{"command": "printf 'a\\nb\\n'"}}
	if err := e.D.AddWatcher(w); err != nil {
		t.Fatal(err)
	}
	got, err := e.Poll(ctx, w)
	if err != nil || len(got) != 2 {
		t.Fatalf("first poll: %v %v", got, err)
	}
	if got, _ := e.Poll(ctx, w); len(got) != 0 {
		t.Fatalf("second poll repeated %v", got)
	}
	w.Spec["command"] = "echo broken >&2; exit 3"
	if _, err := e.Poll(ctx, w); err == nil {
		t.Fatal("failing poll returned no error")
	}
	_, _ = e.Poll(ctx, w)
	events, _ := e.D.Events()
	if len(events) != 3 || !strings.Contains(events[2].Body, "watcher issues failed") || !strings.Contains(events[2].Body, "broken") {
		t.Fatalf("events = %+v", events)
	}
}

func TestIngest(t *testing.T) {
	e, _ := setup(t)
	if err := e.D.AddWatcher(desk.Watcher{ID: "hook", Kind: desk.KindIngest, Purpose: "webhooks", Spec: map[string]string{"token": "s3"}}); err != nil {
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
Kind: poll
Command: gh run list
Every: 15m
Purpose: CI on main
Why: we can't see CI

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
	if !strings.Contains(joined, "over the budget") || !strings.Contains(joined, "charter refused") {
		t.Fatalf("problems = %v", rec.Problems)
	}
	prompt, _ := os.ReadFile(filepath.Join(e.D.Dir, ".last-prompt"))
	if !strings.Contains(string(prompt), "users say the list is slow") || !strings.Contains(string(prompt), "Who this is for") {
		t.Fatalf("prompt lacks the event or the charter:\n%s", prompt)
	}
	if got := e.due(); got != "" {
		t.Fatalf("due right after a pass = %q", got)
	}

	// Accept the watcher proposal: the watcher appears on trial.
	if _, _, err := e.D.Decide(ctx, rec.Watchers[0], true, ""); err != nil {
		t.Fatal(err)
	}
	ws, _ := e.D.Watchers()
	if w := ws[len(ws)-1]; w.ID != "ci" || w.Status != desk.WatcherTrial || w.By != "agent" || w.Spec["command"] != "gh run list" {
		t.Fatalf("watcher = %+v", w)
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
description: `+rec.ID+` learned from P-0001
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
