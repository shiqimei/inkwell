package desk

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shiqimei/inkwell/internal/backend"
)

// fake is a scripted backend: Start records the spec, and the test sets what List reports.
type fake struct {
	started []backend.Spec
	terms   map[string]backend.Terminal
	fail    error
}

func (f *fake) Start(_ context.Context, s backend.Spec) (backend.Terminal, error) {
	if f.fail != nil {
		return backend.Terminal{}, f.fail
	}
	f.started = append(f.started, s)
	t := backend.Terminal{Address: fmt.Sprintf("t%d", len(f.started)), Name: s.Name, State: "live"}
	if f.terms == nil {
		f.terms = map[string]backend.Terminal{}
	}
	f.terms[t.Address] = t
	return t, nil
}

func (f *fake) List(_ context.Context, labels map[string]string) ([]backend.Terminal, error) {
	var out []backend.Terminal
	for _, t := range f.terms {
		out = append(out, t)
	}
	return out, nil
}

func (f *fake) Screen(context.Context, string, int) (string, error) { return "", nil }
func (f *fake) Attach(string) error                                 { return nil }

func newDesk(t *testing.T) (*Desk, *fake) {
	t.Helper()
	t.Setenv("HOME", t.TempDir()) // runs trust their workdir in ~/.claude.json; keep the real one out of it
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	dir := t.TempDir()
	if _, err := Init(dir); err != nil {
		t.Fatal(err)
	}
	f := &fake{}
	d, err := Open(dir, f)
	if err != nil {
		t.Fatal(err)
	}
	return d, f
}

func TestRequestRunsRightAway(t *testing.T) {
	d, f := newDesk(t)
	it, run, err := d.Request(context.Background(), "列表刷新太慢\nsecond line", "codex")
	if err != nil {
		t.Fatal(err)
	}
	if it.Status != Running || !it.Accepted || it.Title != "列表刷新太慢" {
		t.Fatalf("item = %+v", it)
	}
	if len(f.started) != 1 {
		t.Fatalf("started %d runs", len(f.started))
	}
	s := f.started[0]
	if got := strings.Join(s.Argv, " "); !strings.HasPrefix(got, "codex -c") || !strings.HasSuffix(got, "列表刷新太慢\nsecond line") {
		t.Fatalf("argv = %q", got)
	}
	if s.Labels["inkwell.desk"] != d.ID || s.Labels["inkwell.proposal"] != it.ID || s.Labels["inkwell.run"] != run.ID {
		t.Fatalf("labels = %v", s.Labels)
	}
	if s.Workdir != d.Dir {
		t.Fatalf("workdir = %s", s.Workdir)
	}
	ws, _ := d.Watchers()
	if ws[0].ID != "request" || ws[0].Score.Accepted != 1 {
		t.Fatalf("request watcher score = %+v", ws[0])
	}
}

func TestSyncFollowsTheRun(t *testing.T) {
	d, f := newDesk(t)
	ctx := context.Background()
	it, run, err := d.Request(ctx, "fix it", "")
	if err != nil {
		t.Fatal(err)
	}
	set := func(status string, turn int) {
		tm := f.terms[run.Terminal]
		tm.Status, tm.Turn = status, turn
		f.terms[run.Terminal] = tm
	}
	set("working", 0)
	if changed, err := d.Sync(ctx); err != nil || !changed {
		t.Fatalf("sync: %v %v", changed, err)
	}
	if changed, _ := d.Sync(ctx); changed {
		t.Fatal("second sync with nothing new reported a change")
	}
	set("done", 1)
	if _, err := d.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	runs, _ := d.Runs()
	if runs[0].State != RunDone || runs[0].Turn != 1 {
		t.Fatalf("run = %+v", runs[0])
	}
	it, _ = d.Item(it.ID)
	if it.Status != Done {
		t.Fatalf("proposal status = %s", it.Status)
	}
	delete(f.terms, run.Terminal)
	if _, err := d.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	runs, _ = d.Runs()
	if runs[0].State != RunGone {
		t.Fatalf("removed terminal: state %s", runs[0].State)
	}
	if changed, _ := d.Sync(ctx); changed {
		t.Fatal("a gone run changed again with nothing new")
	}
	events, _ := d.Events()
	var bodies []string
	for _, e := range events {
		if e.Watcher == "runs" {
			bodies = append(bodies, e.Body)
		}
	}
	if len(bodies) != 4 || !strings.Contains(bodies[2], "done, turn 1") {
		t.Fatalf("runs events = %q", bodies)
	}
}

func TestProposalNeedsSignalAndRejectNeedsReason(t *testing.T) {
	d, f := newDesk(t)
	ctx := context.Background()
	if _, err := d.Propose(Proposal{Title: "x", Task: "y"}); err == nil {
		t.Fatal("proposal without events was filed")
	}
	if _, err := d.Propose(Proposal{Events: []string{"E-9"}, Title: "x", Task: "y"}); err == nil {
		t.Fatal("proposal citing a missing event was filed")
	}
	if _, _, err := d.Emit("discord", "", "hello"); err == nil {
		t.Fatal("emit to an unknown watcher worked")
	}
	e, _, err := d.Emit("request", "k1", "slow list")
	if err != nil {
		t.Fatal(err)
	}
	if again, isNew, _ := d.Emit("request", "k1", "slow list"); isNew || again.ID != e.ID {
		t.Fatal("repeated key made a new event")
	}
	it, err := d.Propose(Proposal{Events: []string{"1"}, Title: "Speed up the list", Task: "do it"})
	if err != nil {
		t.Fatal(err)
	}
	if it.ID != "P-0001" || it.Status != Proposed || it.Watchers[0] != "request" {
		t.Fatalf("item = %+v", it)
	}
	if _, _, err := d.Decide(ctx, "p1", false, " "); err == nil {
		t.Fatal("reject without a reason worked")
	}
	it, run, err := d.Decide(ctx, "1", false, "one person's nit")
	if err != nil || run != nil || it.Status != Rejected || it.Note != "one person's nit" {
		t.Fatalf("reject: %+v %v %v", it, run, err)
	}
	if _, _, err := d.Decide(ctx, "1", true, ""); err == nil {
		t.Fatal("decided twice")
	}
	if len(f.started) != 0 {
		t.Fatal("a rejected proposal ran")
	}
}

func TestStartFailureMarksProposalFailed(t *testing.T) {
	d, f := newDesk(t)
	f.fail = fmt.Errorf("hc not found")
	it, _, err := d.Request(context.Background(), "do x", "")
	if err == nil {
		t.Fatal("expected an error")
	}
	it, _ = d.Item(it.ID)
	if it.Status != Failed {
		t.Fatalf("status = %s", it.Status)
	}
}

func TestConfig(t *testing.T) {
	dir := t.TempDir()
	write := func(s string) {
		if err := os.WriteFile(filepath.Join(dir, "inkwell.json"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write(`{"agents": {"sh": ["sh", "-c", "echo $0"]}, "agent": "sh"}`)
	d, err := Open(dir, &fake{})
	if err != nil || d.Config.Agent != "sh" {
		t.Fatalf("open: %v %+v", err, d)
	}
	write(`{"agents": {"sh": ["sh"]}, "agent": "claude"}`)
	if _, err := Open(dir, &fake{}); err == nil {
		t.Fatal("default agent missing from agents was accepted")
	}
}

func TestNormalizeID(t *testing.T) {
	for in, want := range map[string]string{"3": "P-0003", "p3": "P-0003", "P-0003": "P-0003", "p-12": "P-0012"} {
		if got := NormalizeID("P", in); got != want {
			t.Errorf("NormalizeID(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRunState(t *testing.T) {
	zero, one := 0, 1
	cases := []struct {
		t    backend.Terminal
		want string
	}{
		{backend.Terminal{State: "live", Status: "idle"}, RunStarting},
		{backend.Terminal{State: "live", Status: "idle", Turn: 2}, RunDone},
		{backend.Terminal{State: "live", Status: "working"}, RunWorking},
		{backend.Terminal{State: "live", Status: "blocked"}, RunBlocked},
		{backend.Terminal{State: "live"}, RunWorking},
		{backend.Terminal{State: "finished", ExitCode: &zero}, RunExited},
		{backend.Terminal{State: "finished", ExitCode: &one}, RunFailed},
	}
	for _, c := range cases {
		if got := RunState(c.t); got != c.want {
			t.Errorf("RunState(%+v) = %s, want %s", c.t, got, c.want)
		}
	}
}

func TestHeldThenRecurred(t *testing.T) {
	d, f := newDesk(t)
	ctx := context.Background()
	it, run, err := d.Request(ctx, "fix the list", "")
	if err != nil {
		t.Fatal(err)
	}
	tm := f.terms[run.Terminal]
	tm.Status, tm.Turn = "done", 1
	f.terms[run.Terminal] = tm
	if _, err := d.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if err := d.MarkHeld("P-9", ""); err == nil {
		t.Fatal("held a missing proposal")
	}
	if held, _ := d.HoldQuiet(time.Hour); len(held) != 0 {
		t.Fatalf("held too early: %v", held)
	}
	d.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	held, err := d.HoldQuiet(time.Hour)
	if err != nil || len(held) != 1 || held[0] != it.ID {
		t.Fatalf("held = %v %v", held, err)
	}
	ev, _, _ := d.Emit("request", "again", "list slow again")
	it, err = d.Attach(it.ID, []string{ev.ID})
	if err != nil || it.Status != Recurred || !it.Decidable() {
		t.Fatalf("after attach: %+v %v", it, err)
	}
	ws, _ := d.Watchers()
	if ws[0].Score.Recurred != 1 {
		t.Fatalf("score = %+v", ws[0].Score)
	}
	// A recurred proposal can be accepted again: it runs again.
	if _, r, err := d.Decide(ctx, it.ID, true, ""); err != nil || r == nil {
		t.Fatalf("rerun: %v %v", r, err)
	}
}

func TestBlameSplitsRejections(t *testing.T) {
	d, _ := newDesk(t)
	ctx := context.Background()
	ev, _, _ := d.Emit("request", "a", "x")
	for i, blame := range []string{BlameWatcher, BlameProposal} {
		it, err := d.Propose(Proposal{Events: []string{ev.ID}, Title: fmt.Sprint(i), Task: "t"})
		if err != nil {
			t.Fatal(err)
		}
		if err := d.SetBlame(it.ID, blame); err == nil {
			t.Fatal("blamed an undecided proposal")
		}
		if _, _, err := d.Decide(ctx, it.ID, false, "no"); err != nil {
			t.Fatal(err)
		}
		if err := d.SetBlame(it.ID, blame); err != nil {
			t.Fatal(err)
		}
	}
	ws, _ := d.Watchers()
	s := ws[0].Score
	if s.Rejected != 1 || s.BadFix != 1 {
		t.Fatalf("score = %+v", s)
	}
	if rate, ok := s.Acceptance(); !ok || rate != 0 {
		t.Fatalf("acceptance = %d %v", rate, ok)
	}
}

func TestClaudeRunTrustsWorkdir(t *testing.T) {
	d, _ := newDesk(t)
	if _, _, err := d.Request(context.Background(), "x", "claude"); err != nil {
		t.Fatal(err)
	}
	home, _ := os.UserHomeDir()
	data, err := os.ReadFile(filepath.Join(home, ".claude.json"))
	if err != nil || !strings.Contains(string(data), `"hasTrustDialogAccepted": true`) || !strings.Contains(string(data), d.Workdir()) {
		t.Fatalf("profile = %s %v", data, err)
	}
	// Codex has no such prompt; nothing is written for it.
	os.Remove(filepath.Join(home, ".claude.json"))
	if _, _, err := d.Request(context.Background(), "y", "codex"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, ".claude.json")); err == nil {
		t.Fatal("a codex run wrote Claude's profile")
	}
}
