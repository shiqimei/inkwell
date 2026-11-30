package sense

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shiqimei/inkwell/internal/agent"
	"github.com/shiqimei/inkwell/internal/config"
	"github.com/shiqimei/inkwell/internal/llm"
	"github.com/shiqimei/inkwell/internal/testserver"
	"github.com/shiqimei/inkwell/internal/tools"
)

func TestParse(t *testing.T) {
	answer := `Some preamble.

## Proposal: Fix crash on empty cart
Signal: crashes: "TypeError at cart.js:42" x3, discord: "checkout dies"
Why: Checkout is the main flow.
Task: Guard cart.items in cart.js:42.
Add a test with an empty cart.

### Proposal 2: Rename the button
Why: nicer
Task: rename it

**Proposal: Not a heading**

## Proposal: Upgrade lodash
- **Signal:** deps: lodash 4.17.20 has CVE-2021-23337
- **Why:** security
- **Task:** bump lodash

Noise: two duplicate CI flakes.`
	got, dropped := Parse(answer)
	if len(got) != 2 {
		t.Fatalf("got %d proposals: %+v", len(got), got)
	}
	if got[0].Title != "Fix crash on empty cart" || !strings.Contains(got[0].Task, "empty cart.") || !strings.HasPrefix(got[0].Signal, "crashes:") {
		t.Fatalf("first %+v", got[0])
	}
	if got[1].Signal != "deps: lodash 4.17.20 has CVE-2021-23337" || got[1].Task != "bump lodash" {
		t.Fatalf("second %+v", got[1])
	}
	if strings.Contains(got[1].Task, "Noise") {
		t.Fatal("the Noise line belongs to no field")
	}
	if len(dropped) != 1 || !strings.Contains(dropped[0], "no signal") {
		t.Fatalf("dropped %v", dropped)
	}
}

func testDesk(t *testing.T, sources ...config.Source) config.Desk {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, config.CharterFile), []byte("For: shoppers.\nWon't: new payment providers."), 0o644); err != nil {
		t.Fatal(err)
	}
	return config.Desk{Dir: dir, Sources: sources}
}

func TestGatherOnlyReturnsNewEvents(t *testing.T) {
	desk := testDesk(t, config.Source{Name: "feed", Command: "cat feed.txt", MaxNew: 2}, config.Source{Name: "broken", Command: "echo nope; exit 4"})
	write := func(s string) {
		if err := os.WriteFile(filepath.Join(desk.Dir, "feed.txt"), []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a\nb\nc\na\n")
	first := Gather(context.Background(), desk)
	if strings.Join(first[0].New, ",") != "a,b" || first[0].Waiting != 1 {
		t.Fatalf("first %+v", first[0])
	}
	if !strings.Contains(first[1].Failed, "exit 4") || !strings.Contains(first[1].Failed, "nope") {
		t.Fatalf("broken %+v", first[1])
	}
	// Not committed yet: the same events come back.
	if again := Gather(context.Background(), desk); strings.Join(again[0].New, ",") != "a,b" {
		t.Fatalf("uncommitted %+v", again[0])
	}
	if err := Commit(desk, first); err != nil {
		t.Fatal(err)
	}
	write("a\nb\nc\nd\n")
	if next := Gather(context.Background(), desk); strings.Join(next[0].New, ",") != "c,d" {
		t.Fatalf("after commit %+v", next[0])
	}
	long := strings.Repeat("x", 1000)
	write(long + "\n")
	b := Gather(context.Background(), desk)
	if err := Commit(desk, b); err != nil {
		t.Fatal(err)
	}
	if after := Gather(context.Background(), desk); len(after[0].New) != 0 {
		t.Fatalf("a cut long line must count as seen: %+v", after[0])
	}
}

const proposalAnswer = `## Proposal: Fix crash on empty cart
Signal: feed: crash cart.js:42 empty cart
Why: checkout breaks.
Task: guard cart.items.

Noise: a spam message.`

func openDesk(t *testing.T, desk config.Desk, srv *testserver.Server) *Desk {
	t.Helper()
	t.Setenv("INKWELL_HOME", t.TempDir())
	client := &llm.Client{BaseURL: srv.URL(), Model: "m"}
	d, err := Open(desk, func(system, path string, toolSet []tools.Tool) (*agent.Agent, error) {
		return agent.New(client, config.DefaultModel, toolSet, system, path)
	}, tools.DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestPassFilesSubmitsAndLearns(t *testing.T) {
	desk := testDesk(t, config.Source{Name: "feed", Command: "cat feed.txt"})
	desk.Submit = `cat > "submitted-$INKWELL_PROPOSAL_ID.md"`
	if err := os.WriteFile(filepath.Join(desk.Dir, "feed.txt"), []byte("crash cart.js:42 empty cart\nbuy cheap watches\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	srv := testserver.New(
		testserver.Reply{Text: proposalAnswer, Prompt: 500, Output: 60},
		testserver.Reply{Text: "No proposals.\nNoise: none.", Prompt: 600, Cached: 560, Output: 5},
	)
	defer srv.Close()
	d := openDesk(t, desk, srv)
	res, err := d.Pass(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if res.Events != 2 || len(res.Filed) != 1 || res.Filed[0].ID != "P-0001" || res.Submitted != 1 {
		t.Fatalf("result %+v", res)
	}
	sys := srv.Messages(0)[0]["content"].(string)
	if !strings.Contains(sys, "Won't: new payment providers.") || !strings.Contains(sys, "- feed: `cat feed.txt`") {
		t.Fatal("system prompt lacks charter or sources")
	}
	if strings.Contains(sys, "Pass at") {
		t.Fatal("the clock must stay out of the system prompt")
	}
	data, err := os.ReadFile(filepath.Join(desk.Dir, "submitted-P-0001.md"))
	if err != nil || !strings.Contains(string(data), "**Signal:** feed: crash") {
		t.Fatalf("submitted %q, %v", data, err)
	}

	// Nothing new: no model call.
	if res, err := d.Pass(context.Background()); err != nil || !res.Skipped {
		t.Fatalf("idle pass %+v, %v", res, err)
	}
	if len(srv.Requests) != 1 {
		t.Fatal("idle pass must not call the model")
	}

	// A rejection reaches the model on the next pass, once.
	if err := d.Ledger.Decide("P-0001", Rejected, "we are rewriting the cart"); err != nil {
		t.Fatal(err)
	}
	if _, err := d.Pass(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !srv.Contains(1, "P-0001 rejected: Fix crash on empty cart — we are rewriting the cart") {
		t.Fatalf("decision not shown: %v", srv.Messages(1))
	}
	if res, _ := d.Pass(context.Background()); !res.Skipped {
		t.Fatal("a decision must be shown only once")
	}
}

func TestLedgerItemsAndAcceptance(t *testing.T) {
	desk := testDesk(t)
	l, err := LoadLedger(desk)
	if err != nil {
		t.Fatal(err)
	}
	for _, title := range []string{"a", "b", "c"} {
		if _, err := l.File(Proposal{Title: title, Signal: "s", Task: "t"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := l.Decide("p-0001", Accepted, ""); err != nil {
		t.Fatal(err)
	}
	if err := l.Decide("P-0002", Rejected, "no"); err != nil {
		t.Fatal(err)
	}
	if err := l.Decide("P-0009", Rejected, "no"); err == nil {
		t.Fatal("unknown id must fail")
	}
	again, err := LoadLedger(desk)
	if err != nil {
		t.Fatal(err)
	}
	items := again.Items()
	if len(items) != 3 || items[0].Status != Accepted || items[1].Note != "no" || items[2].Status != Proposed {
		t.Fatalf("items %+v", items)
	}
	if acc, dec := again.Acceptance(); acc != 1 || dec != 2 {
		t.Fatalf("acceptance %d/%d", acc, dec)
	}
}
