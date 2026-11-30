package sense

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/shiqimei/inkwell/internal/config"
)

// Proposal is one piece of demand, written so a person can pick it at a glance and a coding agent can start on it.
type Proposal struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Signal string `json:"signal"`
	Why    string `json:"why"`
	Task   string `json:"task"`
}

// Status is where a proposal stands.
type Status string

// Proposal statuses.
const (
	Proposed Status = "proposed"
	Accepted Status = "accepted"
	Rejected Status = "rejected"
)

// Markdown renders the proposal for people and for the submit command.
func (p Proposal) Markdown() string {
	return fmt.Sprintf("# %s: %s\n\n**Signal:** %s\n\n**Why:** %s\n\n**Task:**\n%s\n", p.ID, p.Title, p.Signal, p.Why, p.Task)
}

var fieldLine = regexp.MustCompile(`^\s*(?:[-*]\s*)?\**(Signal|Why|Task|Noise)\**\s*:\**\s*(.*)$`)
var titleLine = regexp.MustCompile(`^#{1,4}\s*Proposal\s*(?:\d+)?\s*[:：.-]\s*(.+)$`)

// Parse reads proposals from the model's answer. Each one starts with a "## Proposal: <title>" heading followed by
// Signal:, Why: and Task: fields; a field runs until the next field or heading. Proposals without a signal or a
// task are returned in dropped with the reason: no signal, no proposal.
func Parse(answer string) (proposals []Proposal, dropped []string) {
	var cur *Proposal
	field := ""
	flush := func() {
		if cur == nil {
			return
		}
		cur.Signal, cur.Why, cur.Task = strings.TrimSpace(cur.Signal), strings.TrimSpace(cur.Why), strings.TrimSpace(cur.Task)
		switch {
		case cur.Signal == "":
			dropped = append(dropped, fmt.Sprintf("%q: no signal", cur.Title))
		case cur.Task == "":
			dropped = append(dropped, fmt.Sprintf("%q: no task", cur.Title))
		default:
			proposals = append(proposals, *cur)
		}
		cur, field = nil, ""
	}
	for _, line := range strings.Split(answer, "\n") {
		if m := titleLine.FindStringSubmatch(line); m != nil {
			flush()
			cur = &Proposal{Title: strings.Trim(strings.TrimSpace(m[1]), "*")}
			continue
		}
		if cur == nil {
			continue
		}
		if strings.HasPrefix(strings.TrimSpace(line), "#") {
			flush()
			continue
		}
		if m := fieldLine.FindStringSubmatch(line); m != nil {
			field = m[1]
			appendField(cur, field, m[2])
			continue
		}
		if field != "" {
			appendField(cur, field, line)
		}
	}
	flush()
	return proposals, dropped
}

func appendField(p *Proposal, field, text string) {
	target := map[string]*string{"Signal": &p.Signal, "Why": &p.Why, "Task": &p.Task}[field]
	if target == nil { // the closing Noise line belongs to no proposal
		return
	}
	if *target != "" || strings.TrimSpace(text) != "" {
		*target += text + "\n"
	}
}

// Entry is one line of the ledger (.inkwell/proposals.jsonl): a proposal being filed, or the owner's decision on it.
type Entry struct {
	Kind     string    `json:"kind"` // "proposed" or "decided"
	At       string    `json:"at"`
	Proposal *Proposal `json:"proposal,omitempty"`
	ID       string    `json:"id,omitempty"`
	Status   Status    `json:"status,omitempty"`
	Note     string    `json:"note,omitempty"`
}

// Ledger is the desk's proposals and the owner's decisions, in order.
type Ledger struct {
	path    string
	Entries []Entry
}

// LoadLedger reads the desk's ledger.
func LoadLedger(desk config.Desk) (*Ledger, error) {
	l := &Ledger{path: filepath.Join(desk.StateDir(), "proposals.jsonl")}
	f, err := os.Open(l.path)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for n := 1; scanner.Scan(); n++ {
		if len(scanner.Bytes()) == 0 {
			continue
		}
		var e Entry
		if err := json.Unmarshal(scanner.Bytes(), &e); err != nil {
			return nil, fmt.Errorf("%s:%d: %w", l.path, n, err)
		}
		l.Entries = append(l.Entries, e)
	}
	return l, scanner.Err()
}

func (l *Ledger) add(e Entry) error {
	e.At = time.Now().UTC().Format(time.RFC3339)
	line, err := json.Marshal(e)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(l.path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		l.Entries = append(l.Entries, e)
	}
	return err
}

// File assigns p the next id (P-0001, P-0002, ...) and records it.
func (l *Ledger) File(p Proposal) (Proposal, error) {
	n := 0
	for _, e := range l.Entries {
		if e.Kind == "proposed" {
			n++
		}
	}
	p.ID = fmt.Sprintf("P-%04d", n+1)
	return p, l.add(Entry{Kind: "proposed", Proposal: &p})
}

// Decide records the owner's decision on proposal id, with an optional one-line reason.
func (l *Ledger) Decide(id string, status Status, note string) error {
	id = strings.ToUpper(id)
	if !strings.HasPrefix(id, "P-") {
		id = "P-" + id
	}
	if _, ok := l.Find(id); !ok {
		return fmt.Errorf("no proposal %s", id)
	}
	return l.add(Entry{Kind: "decided", ID: id, Status: status, Note: strings.TrimSpace(note)})
}

// Find returns proposal id.
func (l *Ledger) Find(id string) (Proposal, bool) {
	for _, e := range l.Entries {
		if e.Kind == "proposed" && e.Proposal != nil && e.Proposal.ID == id {
			return *e.Proposal, true
		}
	}
	return Proposal{}, false
}

// Item is a proposal with its latest decision.
type Item struct {
	Proposal
	Status Status
	Note   string
}

// Items lists every proposal with its current status, oldest first.
func (l *Ledger) Items() []Item {
	var items []Item
	index := map[string]int{}
	for _, e := range l.Entries {
		switch e.Kind {
		case "proposed":
			if e.Proposal != nil {
				index[e.Proposal.ID] = len(items)
				items = append(items, Item{Proposal: *e.Proposal, Status: Proposed})
			}
		case "decided":
			if i, ok := index[e.ID]; ok {
				items[i].Status, items[i].Note = e.Status, e.Note
			}
		}
	}
	return items
}

// Acceptance returns accepted and decided counts.
func (l *Ledger) Acceptance() (accepted, decided int) {
	for _, it := range l.Items() {
		switch it.Status {
		case Accepted:
			accepted++
			decided++
		case Rejected:
			decided++
		}
	}
	return accepted, decided
}

// Decisions returns the decision entries from index from on, and the index to continue from next time.
func (l *Ledger) Decisions(from int) ([]Entry, int) {
	var out []Entry
	for i := from; i < len(l.Entries); i++ {
		if l.Entries[i].Kind == "decided" {
			out = append(out, l.Entries[i])
		}
	}
	return out, len(l.Entries)
}
