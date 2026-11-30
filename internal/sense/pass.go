package sense

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/shiqimei/inkwell/internal/agent"
	"github.com/shiqimei/inkwell/internal/config"
	"github.com/shiqimei/inkwell/internal/tools"
)

// SystemPrompt builds the session head. It holds nothing that changes from pass to pass (no clock, no event data): a
// single changed byte here would force the server to prefill everything again. Changing the charter or the source
// list starts a new session.
func SystemPrompt(desk config.Desk, charter string) string {
	names := make([]string, len(desk.Sources))
	for i, s := range desk.Sources {
		names[i] = fmt.Sprintf("- %s: `%s`", s.Name, s.Command)
	}
	return strings.Join([]string{
		"You are inkwell, the demand desk of a software project. You do not do the work yourself: coding agents do. Your job is to see what the project needs, think it through, and write it down as proposals the owner can accept or reject at a glance.",
		"",
		"Each pass brings events that are new since the last pass: feedback, complaints, crash reports, CI results, metrics, issues. Most events are noise. Tell demand from noise using the charter below and what you already know from earlier passes and the owner's decisions.",
		"",
		"Rules:",
		"- No signal, no proposal. Every proposal cites the real events that triggered it (source name plus id, link or quoted line).",
		"- Few and good. Merge events that point to the same need into one proposal. Do not re-propose something already proposed, accepted or rejected unless new events change the case; then say what changed.",
		"- Investigate when it is cheap: you can run read-only commands with bash and read files to confirm a signal (look at the code, the log, the issue). Do not change any files.",
		"- Learn from decisions. A rejection reason tells you the owner's taste; apply it to later passes.",
		"- You run on a local model server: keep tool output small (grep, head, jq) and think briefly.",
		"",
		"Answer format. For each proposal:",
		"",
		"## Proposal: <short imperative title>",
		"Signal: <source and the exact events>",
		"Why: <who is affected and why it matters under the charter, 1-3 sentences>",
		"Task: <what a coding agent should do, concrete enough to start: where, what, how to verify; 2-6 sentences>",
		"",
		"Write nothing else besides proposals, except one closing line `Noise: <short note on what you set aside>`. If nothing meets the bar, answer `No proposals.` and the Noise line.",
		"",
		"Sources:",
		strings.Join(names, "\n"),
		"",
		"Charter:",
		charter,
	}, "\n")
}

// state is what a desk remembers between passes besides the session and ledger.
type state struct {
	// LedgerOffset is how far into the ledger decisions have been shown to the model.
	LedgerOffset int `json:"ledgerOffset"`
	// SessionID is the session LedgerOffset belongs to; a new session sees all decisions again.
	SessionID string `json:"sessionId"`
}

func loadState(desk config.Desk) state {
	var s state
	data, err := os.ReadFile(filepath.Join(desk.StateDir(), "state.json"))
	if err == nil {
		_ = json.Unmarshal(data, &s)
	}
	return s
}

func saveState(desk config.Desk, s state) error {
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(desk.StateDir(), "state.json"), append(data, '\n'), 0o644)
}

// Desk is a desk with its running session.
type Desk struct {
	Config config.Desk
	Agent  *agent.Agent
	Ledger *Ledger
	// Log receives progress lines (source failures, dropped proposals, submit results).
	Log func(format string, args ...any)
}

// Open loads the desk's charter and ledger and starts or resumes its session.
func Open(desk config.Desk, newAgent func(system, sessionPath string, toolSet []tools.Tool) (*agent.Agent, error), limits tools.Limits) (*Desk, error) {
	charter, err := desk.Charter()
	if err != nil {
		return nil, err
	}
	ledger, err := LoadLedger(desk)
	if err != nil {
		return nil, err
	}
	a, err := newAgent(SystemPrompt(desk, charter), filepath.Join(desk.StateDir(), "session.jsonl"), tools.Set(desk.WorkPath(), limits))
	if err != nil {
		return nil, err
	}
	d := &Desk{Config: desk, Agent: a, Ledger: ledger, Log: func(string, ...any) {}}
	a.CarryOver = d.history
	return d, nil
}

// history lists every proposal and decision so far; it is carried through compaction so dedup and taste survive.
func (d *Desk) history() string {
	items := d.Ledger.Items()
	if len(items) == 0 {
		return ""
	}
	lines := []string{"Proposals so far:"}
	for _, it := range items {
		line := fmt.Sprintf("- %s [%s] %s", it.ID, it.Status, it.Title)
		if it.Note != "" {
			line += " — owner: " + it.Note
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

// Result is what a pass did.
type Result struct {
	// Skipped is true when there were no new events or decisions, so the model was not called.
	Skipped   bool
	Events    int
	Filed     []Proposal
	Dropped   []string
	Answer    string
	Submitted int
}

// Pass gathers new events, asks the model for proposals, files them, and marks the events seen. When nothing is
// new it returns without calling the model, so an idle desk costs nothing.
func (d *Desk) Pass(ctx context.Context) (Result, error) {
	var res Result
	desk := d.Config
	if err := os.MkdirAll(desk.StateDir(), 0o755); err != nil {
		return res, err
	}
	batches := Gather(ctx, desk)
	st := loadState(desk)
	if st.SessionID != d.Agent.Session.ID {
		st = state{SessionID: d.Agent.Session.ID}
	}
	decisions, offset := d.Ledger.Decisions(st.LedgerOffset)

	var b strings.Builder
	fmt.Fprintf(&b, "Pass at %s.\n", time.Now().UTC().Format("2006-01-02 15:04 UTC"))
	if !d.Agent.Resumed() {
		if h := d.history(); h != "" {
			b.WriteString("\n" + h + "\n")
			decisions = nil
		}
	}
	for _, batch := range batches {
		switch {
		case batch.Failed != "":
			d.Log("source %s failed: %s", batch.Source, batch.Failed)
			fmt.Fprintf(&b, "\n### %s: source failed (%s)\n", batch.Source, batch.Failed)
		case len(batch.New) > 0:
			res.Events += len(batch.New)
			fmt.Fprintf(&b, "\n### %s: %d new\n", batch.Source, len(batch.New))
			for _, e := range batch.New {
				b.WriteString(e + "\n")
			}
			if batch.Waiting > 0 {
				fmt.Fprintf(&b, "(%d more wait for the next pass)\n", batch.Waiting)
			}
		}
	}
	if len(decisions) > 0 {
		b.WriteString("\n### Owner decisions since last pass\n")
		for _, e := range decisions {
			p, _ := d.Ledger.Find(e.ID)
			line := fmt.Sprintf("- %s %s: %s", e.ID, e.Status, p.Title)
			if e.Note != "" {
				line += " — " + e.Note
			}
			b.WriteString(line + "\n")
		}
	}
	if res.Events == 0 && len(decisions) == 0 {
		res.Skipped = true
		return res, nil
	}
	if acc, dec := d.Ledger.Acceptance(); dec >= 5 {
		fmt.Fprintf(&b, "\nAcceptance so far: %d of %d decided proposals.", acc, dec)
		if acc*100/dec < 30 {
			b.WriteString(" That is low: propose at most one thing this pass, and only if the signal is strong.")
		}
		b.WriteString("\n")
	}
	if res.Events == 0 {
		b.WriteString("\nNo new events. Note the decisions; propose only if they change an earlier case.\n")
	}

	answer, err := d.Agent.Prompt(ctx, b.String())
	res.Answer = answer
	if err != nil {
		return res, err
	}
	proposals, dropped := Parse(answer)
	res.Dropped = dropped
	for _, why := range dropped {
		d.Log("dropped proposal %s", why)
	}
	for _, p := range proposals {
		filed, err := d.Ledger.File(p)
		if err != nil {
			return res, err
		}
		res.Filed = append(res.Filed, filed)
		if err := d.writeProposal(filed); err != nil {
			return res, err
		}
	}
	if err := errors.Join(Commit(desk, batches), saveState(desk, state{LedgerOffset: offset, SessionID: d.Agent.Session.ID})); err != nil {
		return res, err
	}
	for _, p := range res.Filed {
		if d.submit(ctx, p) {
			res.Submitted++
		}
	}
	return res, nil
}

func (d *Desk) proposalPath(p Proposal) string {
	return filepath.Join(d.Config.StateDir(), "proposals", p.ID+".md")
}

func (d *Desk) writeProposal(p Proposal) error {
	path := d.proposalPath(p)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, []byte(p.Markdown()), 0o644)
}

func (d *Desk) submit(ctx context.Context, p Proposal) bool {
	if d.Config.Submit == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, submitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", d.Config.Submit)
	cmd.Dir = d.Config.Dir
	cmd.WaitDelay = 5 * time.Second
	cmd.Stdin = strings.NewReader(p.Markdown())
	cmd.Env = append(os.Environ(),
		"INKWELL_PROPOSAL_ID="+p.ID,
		"INKWELL_PROPOSAL_TITLE="+p.Title,
		"INKWELL_PROPOSAL_FILE="+d.proposalPath(p),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		d.Log("submit %s failed: %v: %s", p.ID, err, tools.CapTail(strings.TrimSpace(string(out)), tools.Limits{MaxLines: 5, MaxBytes: 500}).Text)
		return false
	}
	return true
}

// submitTimeout bounds the submit command.
const submitTimeout = 2 * time.Minute
