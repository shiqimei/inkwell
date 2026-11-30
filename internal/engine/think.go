package engine

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/shiqimei/inkwell/internal/desk"
	"github.com/shiqimei/inkwell/internal/knowledge"
	"github.com/shiqimei/inkwell/internal/pass"
	"github.com/shiqimei/inkwell/internal/store"
)

// Record is one pass in .inkwell/passes.jsonl: a "started" line, then an "ended" line with what it did.
type Record struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	At      string `json:"at"`
	Trigger string `json:"trigger,omitempty"`
	// Events is how many events the log held when the pass started; the next pass starts after them.
	Events    int      `json:"events"`
	Status    string   `json:"status,omitempty"` // "ok" or "failed"
	Error     string   `json:"error,omitempty"`
	Filed     []string `json:"filed,omitempty"`
	Attached  []string `json:"attached,omitempty"`
	Watchers  []string `json:"watchers,omitempty"`
	Knowledge []string `json:"knowledge,omitempty"`
	Digested  []string `json:"digested,omitempty"`
	Problems  []string `json:"problems,omitempty"`
	Noise     string   `json:"noise,omitempty"`
	Waiting   []string `json:"waiting,omitempty"`
	Held      []string `json:"held,omitempty"`
	Blamed    []string `json:"blamed,omitempty"`
	Ranked    []string `json:"ranked,omitempty"`
	// Wake is when this pass asked to be looked at again, and why.
	Wake       string `json:"wake,omitempty"`
	WakeReason string `json:"wakeReason,omitempty"`
}

// Passes returns every pass, merged so each appears once with its latest state, oldest first.
func Passes(d *desk.Desk) ([]Record, error) {
	recs, err := store.Read[Record](d.StatePath("passes.jsonl"))
	if err != nil {
		return nil, err
	}
	var out []Record
	index := map[string]int{}
	for _, r := range recs {
		if i, ok := index[r.ID]; ok {
			out[i] = r
			continue
		}
		index[r.ID] = len(out)
		out = append(out, r)
	}
	return out, nil
}

// lastEnded is the latest finished pass.
func lastEnded(d *desk.Desk) (Record, bool) {
	ps, err := Passes(d)
	if err != nil {
		return Record{}, false
	}
	for i := len(ps) - 1; i >= 0; i-- {
		if ps[i].Kind == "ended" {
			return ps[i], true
		}
	}
	return Record{}, false
}

// quiet reports whether an event should not by itself wake a pass: a run starting or working is progress, not news.
func quiet(e desk.Event) bool {
	if e.Watcher != "runs" {
		return false
	}
	for _, s := range []string{":started", ":starting:", ":working:"} {
		if strings.Contains(e.Key, s) {
			return true
		}
	}
	return false
}

func since(at string) time.Duration {
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return 0
	}
	return time.Since(t)
}

// Due returns why a pass should run now, or "".
func (e *Engine) Due() string { return e.due() }

func (e *Engine) due() string {
	last, ok := lastEnded(e.D)
	if !ok {
		return "first look at this desk: learn the project, propose the watchers it needs"
	}
	if last.Status == "failed" && since(last.At) < 5*time.Minute {
		return ""
	}
	events, err := e.D.Events()
	if err != nil {
		return ""
	}
	var pending []desk.Event
	if last.Events < len(events) {
		for _, ev := range events[last.Events:] {
			if !quiet(ev) {
				pending = append(pending, ev)
			}
		}
	}
	if len(pending) > 0 {
		debounce := desk.Duration(e.D.Config.Debounce, 30*time.Second)
		maxWait := desk.Duration(e.D.Config.MaxWait, 5*time.Minute)
		if since(pending[len(pending)-1].At) >= debounce || since(pending[0].At) >= maxWait {
			return fmt.Sprintf("%d new events", len(pending))
		}
		return ""
	}
	if und, err := e.D.Undigested(); err == nil {
		for _, it := range und {
			if it.Updated > last.At {
				return "the owner rejected " + it.ID
			}
		}
	}
	if edits, err := e.KB.OwnerEdits(); err == nil && len(edits) > 0 {
		return "the owner edited knowledge"
	}
	if ps, err := Passes(e.D); err == nil {
		for _, p := range ps {
			if p.Wake != "" && p.Wake > last.At && p.Wake <= time.Now().UTC().Format(desk.Stamp) {
				return fmt.Sprintf("%s asked to look again: %s", p.ID, p.WakeReason)
			}
		}
	}
	if since(last.At) >= desk.Duration(e.D.Config.Review, 6*time.Hour) {
		return "periodic review: look at the watchers' scoreboard and what is not watched yet"
	}
	return ""
}

// Pass thinks once: it builds the prompt, runs the thinker, and applies the answer.
func (e *Engine) Pass(ctx context.Context, trigger string) (Record, error) {
	ps, err := Passes(e.D)
	if err != nil {
		return Record{}, err
	}
	id := fmt.Sprintf("pass-%04d", len(ps)+1)
	e.mu.Lock()
	if e.thinking != "" {
		e.mu.Unlock()
		return Record{}, fmt.Errorf("%s is running", e.thinking)
	}
	e.thinking = id
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		e.thinking = ""
		e.mu.Unlock()
	}()

	in, nEvents, err := e.input(id, trigger)
	if err != nil {
		return Record{}, err
	}
	rec := Record{Kind: "started", ID: id, At: time.Now().UTC().Format(desk.Stamp), Trigger: trigger, Events: nEvents}
	if err := store.Append(e.D.StatePath("passes.jsonl"), rec); err != nil {
		return rec, err
	}
	e.Log.Printf("%s: %s", id, trigger)
	prompt := pass.Prompt(in)
	dir := e.D.StatePath("passes")
	_ = os.MkdirAll(dir, 0o755)
	_ = os.WriteFile(filepath.Join(dir, id+".prompt.md"), []byte(prompt), 0o644)

	answer, err := e.think(ctx, prompt)
	_ = os.WriteFile(filepath.Join(dir, id+".answer.md"), []byte(answer), 0o644)
	rec.Kind, rec.At = "ended", time.Now().UTC().Format(desk.Stamp)
	if err != nil {
		rec.Status, rec.Error = "failed", err.Error()
		_ = store.Append(e.D.StatePath("passes.jsonl"), rec)
		return rec, err
	}
	e.apply(ctx, in, pass.Parse(answer), &rec)
	rec.Status = "ok"
	if err := store.Append(e.D.StatePath("passes.jsonl"), rec); err != nil {
		return rec, err
	}
	e.Log.Printf("%s: filed %v attached %v watchers %v knowledge %v problems %d", id, rec.Filed, rec.Attached, rec.Watchers, rec.Knowledge, len(rec.Problems))
	return rec, nil
}

func (e *Engine) input(id, trigger string) (pass.Input, int, error) {
	d := e.D
	in := pass.Input{ID: id, Trigger: trigger, Desk: d.Dir, Workdir: d.Workdir(), KnowledgeDir: d.KnowledgeDir(), MaxProposals: d.Config.MaxProposals}
	last, _ := lastEnded(d)
	in.Feedback = last.Problems

	entries, err := e.KB.Load()
	if err != nil {
		return in, 0, err
	}
	for _, en := range entries {
		switch {
		case !en.Active():
		case en.Type == knowledge.TypeCharter:
			in.Charter = append(in.Charter, en)
		case en.Type == knowledge.TypeTaste:
			in.Taste = append(in.Taste, en)
		default:
			in.Index = append(in.Index, en)
		}
	}
	if in.OwnerEdits, err = e.KB.OwnerEdits(); err != nil {
		return in, 0, err
	}
	if in.Watchers, err = d.Watchers(); err != nil {
		return in, 0, err
	}
	items, err := d.Items()
	if err != nil {
		return in, 0, err
	}
	for _, it := range items {
		switch {
		case it.Open():
			in.Open = append(in.Open, it)
		case it.Status == desk.Waiting:
			in.Waiting = append(in.Waiting, it)
		case len(in.Recent) < 20:
			in.Recent = append(in.Recent, it)
		}
		if it.DecidedAt > last.At && !it.FromRequest() {
			in.Decisions = append(in.Decisions, it)
		}
	}
	if in.Undigested, err = d.Undigested(); err != nil {
		return in, 0, err
	}
	if in.Budget, in.Used, err = d.Budget(d.Config.Budget); err != nil {
		return in, 0, err
	}
	events, err := d.Events()
	if err != nil {
		return in, 0, err
	}
	var fresh []desk.Event
	if last.Events < len(events) {
		for _, ev := range events[last.Events:] {
			if !quiet(ev) {
				fresh = append(fresh, ev)
			}
		}
	}
	const maxEvents = 150
	if len(fresh) > maxEvents {
		in.OlderEvents = len(fresh) - maxEvents
		fresh = fresh[len(fresh)-maxEvents:]
	}
	in.Events = fresh
	return in, len(events), nil
}

// think runs the thinker command with the prompt on stdin and returns what it printed.
func (e *Engine) think(ctx context.Context, prompt string) (string, error) {
	argv := e.D.Config.Thinker
	if len(argv) == 0 {
		return "", errors.New("no thinker configured")
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...)
	cmd.Dir = e.D.Workdir()
	cmd.Stdin = strings.NewReader(prompt)
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 500 {
			msg = msg[len(msg)-500:]
		}
		return stdout.String(), fmt.Errorf("%s: %v: %s", argv[0], err, msg)
	}
	return stdout.String(), nil
}

// apply carries out a parsed answer. Anything refused becomes a problem the next pass is told about.
func (e *Engine) apply(ctx context.Context, in pass.Input, res pass.Result, rec *Record) {
	d := e.D
	rec.Problems = append(rec.Problems, res.Problems...)
	rec.Noise = res.Noise
	undigested := map[string]bool{}
	for _, it := range in.Undigested {
		undigested[it.ID] = true
	}
	for _, en := range res.Knowledge {
		en.Sources = union(en.Sources, append([]string{rec.ID}, pass.Mentions(en.Description+" "+en.Body)...))
		if err := e.KB.Write(en, "inkwell"); err != nil {
			rec.Problems = append(rec.Problems, fmt.Sprintf("knowledge %s refused: %v", en.ID, err))
			continue
		}
		rec.Knowledge = append(rec.Knowledge, en.ID)
		for _, p := range pass.Mentions(en.Title + " " + en.Description + " " + en.Body) {
			if undigested[p] {
				if err := d.MarkDigested(p, rec.ID, "knowledge:"+en.ID); err == nil {
					delete(undigested, p)
					rec.Digested = append(rec.Digested, p)
				}
			}
		}
	}
	for _, s := range res.Skips {
		if undigested[s.ID] {
			if err := d.MarkDigested(s.ID, rec.ID, "skip: "+s.Reason); err == nil {
				delete(undigested, s.ID)
				rec.Digested = append(rec.Digested, s.ID)
			}
		}
	}
	for id := range undigested {
		rec.Problems = append(rec.Problems, fmt.Sprintf("rejection %s was not digested: write a Taste entry naming it, or a Skip", id))
	}
	for _, a := range res.Attach {
		if _, err := d.Attach(a.ID, a.Events); err != nil {
			rec.Problems = append(rec.Problems, fmt.Sprintf("attach %s: %v", a.ID, err))
			continue
		}
		rec.Attached = append(rec.Attached, a.ID)
	}
	// The first proposals go to the owner while today's budget lasts; the rest wait, in the order they were filed.
	perPass := max(1, d.Config.MaxProposals)
	room := in.Budget - in.Used
	if budget, used, err := d.Budget(d.Config.Budget); err == nil {
		room = budget - used
	}
	for _, p := range res.Proposals {
		if len(rec.Filed)+len(rec.Waiting) >= perPass {
			rec.Problems = append(rec.Problems, fmt.Sprintf("proposal %q dropped: over the limit of %d per pass", p.Title, perPass))
			continue
		}
		var it desk.Item
		var err error
		if room > 0 {
			it, err = d.Propose(p)
		} else {
			it, err = d.ProposeWaiting(p)
		}
		if err != nil {
			rec.Problems = append(rec.Problems, fmt.Sprintf("proposal %q refused: %v", p.Title, err))
			continue
		}
		if room > 0 {
			room--
			rec.Filed = append(rec.Filed, it.ID)
		} else {
			rec.Waiting = append(rec.Waiting, it.ID)
		}
	}
	for _, b := range res.Blames {
		if err := d.SetBlame(b.ID, b.Blame); err != nil {
			rec.Problems = append(rec.Problems, fmt.Sprintf("blame %s: %v", b.ID, err))
			continue
		}
		rec.Blamed = append(rec.Blamed, b.ID+" "+b.Blame)
	}
	for _, h := range res.Held {
		if err := d.MarkHeld(h.ID, h.Note); err != nil {
			rec.Problems = append(rec.Problems, fmt.Sprintf("held %s: %v", h.ID, err))
			continue
		}
		rec.Held = append(rec.Held, h.ID)
	}
	if len(res.Rank) > 0 {
		var ids []string
		for _, id := range res.Rank {
			if it, err := d.Item(id); err == nil && it.Decidable() {
				ids = append(ids, it.ID)
			} else {
				rec.Problems = append(rec.Problems, fmt.Sprintf("rank: %s is not waiting or open", id))
			}
		}
		if err := d.SetRanks(ids); err != nil {
			rec.Problems = append(rec.Problems, "rank: "+err.Error())
		} else {
			rec.Ranked = ids
		}
	}
	for _, w := range res.Wakes {
		after, err := parseAfter(w.After)
		if err != nil {
			rec.Problems = append(rec.Problems, fmt.Sprintf("wake %q: %v", w.After, err))
			continue
		}
		at := time.Now().Add(after).UTC().Format(desk.Stamp)
		if rec.Wake == "" || at < rec.Wake {
			rec.Wake, rec.WakeReason = at, w.Reason
		}
	}
	for _, p := range res.Watchers {
		it, err := d.Propose(p)
		if err != nil {
			name := ""
			if p.Change != nil {
				name = p.Change.Action + " " + p.Change.Watcher.ID
			}
			rec.Problems = append(rec.Problems, fmt.Sprintf("watcher proposal %q refused: %v", name, err))
			continue
		}
		rec.Watchers = append(rec.Watchers, it.ID)
	}
	var seen []string
	for _, en := range in.OwnerEdits {
		seen = append(seen, en.ID)
	}
	if err := e.KB.MarkSeen(seen); err != nil {
		rec.Problems = append(rec.Problems, "marking owner edits seen: "+err.Error())
	}
	_ = ctx
}

func union(a, b []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, x := range append(append([]string(nil), a...), b...) {
		if x != "" && !seen[x] {
			seen[x] = true
			out = append(out, x)
		}
	}
	return out
}

// parseAfter reads a Go duration, also accepting whole days ("2d").
func parseAfter(s string) (time.Duration, error) {
	s = strings.TrimSpace(s)
	if n, ok := strings.CutSuffix(s, "d"); ok {
		var days int
		if _, err := fmt.Sscanf(n, "%d", &days); err == nil && days > 0 && days <= 90 {
			return time.Duration(days) * 24 * time.Hour, nil
		}
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, err
	}
	if d < time.Minute || d > 90*24*time.Hour {
		return 0, fmt.Errorf("between 1m and 90d")
	}
	return d, nil
}
