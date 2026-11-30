// Package tui is inkwell's terminal interface: type a request and it runs, watch runs, decide on proposals, attach to
// any run and take over.
package tui

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/shiqimei/inkwell/internal/desk"
	"github.com/shiqimei/inkwell/internal/dev"
	"github.com/shiqimei/inkwell/internal/engine"
	"github.com/shiqimei/inkwell/internal/knowledge"
)

const (
	viewProposals = iota
	viewRuns
	viewWatchers
	viewKnowledge
	viewEvents
	viewCount
)

var viewNames = [viewCount]string{"Proposals", "Runs", "Watchers", "Knowledge", "Events"}

const (
	focusInput = iota
	focusList
)

type snapshot struct {
	items    []desk.Item
	runs     []desk.RunView
	watchers []desk.WatcherView
	events   []desk.Event
	entries  []knowledge.Entry
	budget   int
	used     int
	// thinking is the pass running now, here or in another process.
	thinking string
	screen   string // the selected run's screen
	screenOf string
	err      error
}

type app struct {
	d   *desk.Desk
	t   *term
	eng *engine.Engine
	// engineAt says where the engine runs: "here", "elsewhere" (inkwell serve), or an error.
	engineAt string
	rows     int
	cols     int
	view     int
	focus    int
	sel      [viewCount]int

	input  []rune
	cursor int
	// rejecting holds the proposal id while the input line asks for a rejection reason.
	rejecting string

	// devSrc is the source tree in dev mode; reload is set when a new binary is built and waits for a running pass.
	devSrc string
	reload bool
	// devErr is the last failed dev build; it stays in the footer until a build succeeds.
	devErr string

	snap    snapshot
	message string
	msgErr  bool
	msgAt   time.Time
	busy    bool
	quit    bool
}

// ErrReload is returned in dev mode when a new binary is built and the TUI should be restarted on it.
var ErrReload = errors.New("reload")

type viewState struct {
	View int            `json:"view"`
	Sel  [viewCount]int `json:"sel"`
}

// Run starts the TUI on d and returns when the owner quits.
func Run(d *desk.Desk) error {
	t, err := openTerm()
	if err != nil {
		return err
	}
	defer t.close()
	defer func() {
		if r := recover(); r != nil {
			t.close()
			panic(r)
		}
	}()

	a := &app{d: d, t: t, eng: engine.New(d), engineAt: "here", devSrc: os.Getenv(dev.EnvSrc)}
	a.rows, a.cols = size()
	statePath := d.StatePath("tui.json")
	if a.devSrc != "" {
		if data, err := os.ReadFile(statePath); err == nil {
			var vs viewState
			if json.Unmarshal(data, &vs) == nil && vs.View >= 0 && vs.View < viewCount {
				a.view, a.sel = vs.View, vs.Sel
			}
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	engineDone := make(chan error, 1)
	go func() { engineDone <- a.eng.Run(ctx) }()
	a.snap = a.load(context.Background(), "")

	winch := make(chan os.Signal, 1)
	signal.Notify(winch, syscall.SIGWINCH)
	defer signal.Stop(winch)

	refreshed := make(chan snapshot, 1)
	results := make(chan func(), 8)
	refreshing := false
	refresh := func() {
		if refreshing {
			return
		}
		refreshing = true
		addr := a.selectedTerminal()
		go func() {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := d.Sync(ctx)
			s := a.load(ctx, addr)
			if s.err == nil {
				s.err = err
			}
			refreshed <- s
		}()
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	refresh()

	built := make(chan error, 1)
	if a.devSrc != "" {
		go func() {
			fp := dev.Fingerprint(a.devSrc)
			for {
				next, err := dev.WaitForChange(ctx, a.devSrc, fp)
				if err != nil {
					return
				}
				fp = next
				err = dev.Build(ctx, a.devSrc, os.Getenv(dev.EnvNext))
				select {
				case built <- err:
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	for !a.quit {
		a.draw()
		select {
		case k := <-t.keys:
			a.handle(k, results)
			if a.wantsRefresh() {
				refresh()
			}
		case s := <-refreshed:
			refreshing = false
			a.snap = s
			a.clamp()
		case f := <-results:
			f()
			refresh()
		case <-winch:
			a.rows, a.cols = size()
			os.Stdout.WriteString("\x1b[2J")
		case err := <-engineDone:
			if err == engine.ErrElsewhere {
				a.engineAt = "elsewhere"
			} else if err != nil {
				a.engineAt = "error: " + err.Error()
			}
		case err := <-built:
			if err != nil {
				first := err.Error()
				for _, line := range strings.Split(first, "\n") {
					if line = strings.TrimSpace(line); line != "" && !strings.HasPrefix(line, "#") {
						first = line // go build starts with "# package"; the error is the next line
						break
					}
				}
				a.devErr = "dev: build failed, still on the old version: " + first
			} else {
				a.devErr, a.reload = "", true
			}
		case <-tick.C:
			refresh()
		}
		// A reload waits for a running pass: restarting would kill the thinker halfway.
		if a.reload {
			if th := a.eng.Thinking(); th != "" {
				a.say(false, "dev: new build ready; reloading after %s", th)
			} else {
				data, _ := json.Marshal(viewState{View: a.view, Sel: a.sel})
				_ = os.WriteFile(statePath, data, 0o644)
				return ErrReload
			}
		}
	}
	return nil
}

// load reads the desk's records and, if a run is selected, its screen.
func (a *app) load(ctx context.Context, addr string) snapshot {
	var s snapshot
	var err error
	if s.items, err = a.d.Items(); err != nil {
		s.err = err
	}
	if s.runs, err = a.d.Runs(); err != nil {
		s.err = err
	}
	if s.watchers, err = a.d.Watchers(); err != nil {
		s.err = err
	}
	events, err := a.d.Events()
	if err != nil {
		s.err = err
	}
	for i := len(events) - 1; i >= 0; i-- {
		s.events = append(s.events, events[i])
	}
	if s.entries, err = engine.Bundle(a.d).Load(); err != nil {
		s.err = err
	}
	s.budget, s.used, _ = a.d.Budget(a.d.Config.Budget)
	if t := a.eng.Thinking(); t != "" {
		s.thinking = t
	} else if ps, err := engine.Passes(a.d); err == nil && len(ps) > 0 && ps[len(ps)-1].Kind == "started" {
		s.thinking = ps[len(ps)-1].ID
	}
	if addr != "" {
		if screen, err := a.d.Backend.Screen(ctx, addr, 200); err == nil {
			s.screen, s.screenOf = screen, addr
		}
	}
	return s
}

func (a *app) count(view int) int {
	switch view {
	case viewProposals:
		return len(a.snap.items)
	case viewRuns:
		return len(a.snap.runs)
	case viewWatchers:
		return len(a.snap.watchers)
	case viewKnowledge:
		return len(a.snap.entries)
	case viewEvents:
		return len(a.snap.events)
	}
	return 0
}

func (a *app) clamp() {
	for v := 0; v < viewCount; v++ {
		if n := a.count(v); a.sel[v] >= n {
			a.sel[v] = max(0, n-1)
		}
	}
}

// selectedTerminal is the terminal whose screen the detail pane shows: the selected run, or the selected
// proposal's latest run.
func (a *app) selectedTerminal() string {
	if r := a.selectedRun(); r != nil {
		return r.Terminal
	}
	return ""
}

func (a *app) selectedRun() *desk.RunView {
	switch a.view {
	case viewRuns:
		if i := a.sel[viewRuns]; i < len(a.snap.runs) {
			return &a.snap.runs[i]
		}
	case viewProposals:
		if it := a.selectedItem(); it != nil {
			return a.latestRun(it.ID)
		}
	}
	return nil
}

func (a *app) selectedItem() *desk.Item {
	if a.view == viewProposals {
		if i := a.sel[viewProposals]; i < len(a.snap.items) {
			return &a.snap.items[i]
		}
	}
	return nil
}

func (a *app) latestRun(proposal string) *desk.RunView {
	for i := range a.snap.runs {
		if a.snap.runs[i].Proposal == proposal {
			return &a.snap.runs[i] // runs are newest first
		}
	}
	return nil
}

func (a *app) say(err bool, format string, args ...any) {
	a.message, a.msgErr, a.msgAt = fmt.Sprintf(format, args...), err, time.Now()
}

func (a *app) wantsRefresh() bool { return true }

func (a *app) handle(k key, results chan<- func()) {
	if k.kind == keyCtrl && k.r == 'c' {
		if len(a.input) > 0 || a.rejecting != "" {
			a.input, a.cursor, a.rejecting = nil, 0, ""
			return
		}
		a.quit = true
		return
	}
	if a.focus == focusList && a.rejecting == "" {
		a.handleList(k)
		return
	}
	switch k.kind {
	case keyEsc:
		if a.rejecting != "" {
			a.rejecting, a.input, a.cursor = "", nil, 0
			a.say(false, "Not rejected.")
			return
		}
		a.focus = focusList
	case keyEnter:
		a.submit(results)
	case keyTab:
		if len(a.input) == 0 {
			a.view = (a.view + 1) % viewCount
		}
	case keyBacktab:
		a.view = (a.view + viewCount - 1) % viewCount
	case keyUp:
		a.move(-1)
	case keyDown:
		a.move(1)
	case keyLeft:
		if a.cursor > 0 {
			a.cursor--
		}
	case keyRight:
		if a.cursor < len(a.input) {
			a.cursor++
		}
	case keyHome:
		a.cursor = 0
	case keyEnd:
		a.cursor = len(a.input)
	case keyBackspace:
		if a.cursor > 0 {
			a.input = append(a.input[:a.cursor-1], a.input[a.cursor:]...)
			a.cursor--
		}
	case keyDelete:
		if a.cursor < len(a.input) {
			a.input = append(a.input[:a.cursor], a.input[a.cursor+1:]...)
		}
	case keyCtrl:
		switch k.r {
		case 'a':
			a.cursor = 0
		case 'e':
			a.cursor = len(a.input)
		case 'u':
			a.input = append([]rune(nil), a.input[a.cursor:]...)
			a.cursor = 0
		case 'k':
			a.input = a.input[:a.cursor]
		case 'w':
			i := a.cursor
			for i > 0 && a.input[i-1] == ' ' {
				i--
			}
			for i > 0 && a.input[i-1] != ' ' {
				i--
			}
			a.input = append(a.input[:i], a.input[a.cursor:]...)
			a.cursor = i
		case 'd':
			if len(a.input) == 0 {
				a.quit = true
			}
		}
	case keyRune:
		a.insert(string(k.r))
	case keyPaste:
		a.insert(strings.ReplaceAll(strings.ReplaceAll(k.text, "\r\n", "\n"), "\r", "\n"))
	}
}

func (a *app) insert(s string) {
	r := []rune(s)
	a.input = append(a.input[:a.cursor], append(r, a.input[a.cursor:]...)...)
	a.cursor += len(r)
}

func (a *app) move(delta int) {
	n := a.count(a.view)
	if n == 0 {
		return
	}
	a.sel[a.view] = min(max(a.sel[a.view]+delta, 0), n-1)
}

func (a *app) handleList(k key) {
	switch k.kind {
	case keyUp:
		a.move(-1)
	case keyDown:
		a.move(1)
	case keyTab, keyRight:
		a.view = (a.view + 1) % viewCount
	case keyBacktab, keyLeft:
		a.view = (a.view + viewCount - 1) % viewCount
	case keyEnter:
		a.attach()
	case keyEsc:
		a.focus = focusInput
	case keyRune:
		switch k.r {
		case 'k':
			a.move(-1)
		case 'j':
			a.move(1)
		case '1', '2', '3', '4', '5':
			a.view = int(k.r - '1')
		case 'a':
			a.decide(true)
		case 'r':
			if it := a.selectedItem(); it != nil && it.Decidable() {
				a.rejecting, a.input, a.cursor, a.focus = it.ID, nil, 0, focusInput
			} else {
				a.say(true, "Select a proposed item to reject.")
			}
		case 'o':
			a.attach()
		case 'q':
			a.quit = true
		case 'i', '/', 'n':
			a.focus = focusInput
		default:
			a.focus = focusInput
			a.insert(string(k.r))
		}
	}
}

func (a *app) submit(results chan<- func()) {
	text := strings.TrimSpace(string(a.input))
	if text == "" {
		if a.rejecting == "" {
			a.attach()
		}
		return
	}
	if a.rejecting != "" {
		id := a.rejecting
		a.rejecting, a.input, a.cursor = "", nil, 0
		if _, _, err := a.d.Decide(context.Background(), id, false, text); err != nil {
			a.say(true, "%v", err)
			return
		}
		a.say(false, "Rejected %s; reason recorded.", id)
		return
	}
	agent := ""
	if strings.HasPrefix(text, "@") {
		name, rest, _ := strings.Cut(text[1:], " ")
		if _, ok := a.d.Config.Agents[name]; !ok {
			a.say(true, "No agent %q. Agents: %s", name, strings.Join(a.agentNames(), ", "))
			return
		}
		agent, text = name, strings.TrimSpace(rest)
		if text == "" {
			a.say(true, "Write the request after @%s.", name)
			return
		}
	}
	a.input, a.cursor = nil, 0
	a.busy = true
	a.say(false, "Starting…")
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		it, run, err := a.d.Request(ctx, text, agent)
		results <- func() {
			a.busy = false
			if err != nil {
				a.say(true, "%s: %v", it.ID, err)
				return
			}
			a.view, a.sel[viewProposals] = viewProposals, 0
			a.say(false, "%s is running as %s on %s (%s). Enter to attach.", it.ID, run.ID, run.Agent, run.Terminal)
		}
	}()
}

func (a *app) agentNames() []string {
	var names []string
	for n := range a.d.Config.Agents {
		names = append(names, n)
	}
	return names
}

func (a *app) decide(accept bool) {
	it := a.selectedItem()
	if it == nil || !it.Decidable() {
		a.say(true, "Select a proposed item to accept.")
		return
	}
	_, run, err := a.d.Decide(context.Background(), it.ID, accept, "")
	switch {
	case err != nil:
		a.say(true, "%v", err)
	case run != nil:
		a.say(false, "Accepted %s; running as %s on %s.", it.ID, run.ID, run.Agent)
	default:
		a.say(false, "Accepted %s.", it.ID)
	}
}

// attach hands the terminal to the selected run until the owner detaches with ctrl+\.
func (a *app) attach() {
	if a.view == viewWatchers {
		a.attachWatcher()
		return
	}
	r := a.selectedRun()
	if r == nil {
		a.say(true, "Nothing to attach to: select a run, or a proposal that has one.")
		return
	}
	if !live(r) {
		a.say(true, "%s has ended (%s).", r.ID, r.State)
		return
	}
	a.t.suspend()
	fmt.Fprintf(os.Stdout, "inkwell: attaching to %s (%s, %s). ctrl+\\ comes back.\r\n", r.ID, r.Agent, r.Terminal)
	err := a.d.Backend.Attach(r.Terminal)
	if rerr := a.t.resume(); rerr != nil && err == nil {
		err = rerr
	}
	a.rows, a.cols = size()
	if err != nil {
		a.say(true, "attach %s: %v", r.Terminal, err)
		return
	}
	a.say(false, "Back from %s.", r.ID)
}

// Styles.
const (
	sReset  = "\x1b[0m"
	sBold   = "\x1b[1m"
	sDim    = "\x1b[2m"
	sRev    = "\x1b[7m"
	sRed    = "\x1b[31m"
	sGreen  = "\x1b[32m"
	sYellow = "\x1b[33m"
	sCyan   = "\x1b[36m"
	sAccent = "\x1b[38;5;208m"
)

// row builds one screen line, cutting at the width and ignoring escape codes when measuring.
type row struct {
	b     strings.Builder
	w     int
	max   int
	style string
}

func (r *row) add(style, text string) {
	if style != r.style {
		r.b.WriteString(sReset + style)
		r.style = style
	}
	for _, c := range clean(strings.ReplaceAll(text, "\n", " ⏎ ")) {
		cw := runeWidth(c)
		if r.w+cw > r.max {
			return
		}
		r.b.WriteRune(c)
		r.w += cw
	}
}

func (r *row) pad(style string) {
	r.add(style, strings.Repeat(" ", max(0, r.max-r.w)))
}

func (r *row) String() string { return r.b.String() + sReset }

func statusStyle(s string) string {
	switch s {
	case desk.Proposed:
		return sAccent
	case desk.Running, desk.RunWorking, desk.RunStarting:
		return sCyan
	case desk.Done, desk.RunExited, desk.Accepted:
		return sGreen
	case desk.Held:
		return sGreen + sBold
	case desk.Recurred:
		return sYellow + sBold
	case desk.Rejected, desk.RunGone, desk.Waiting:
		return sDim
	case desk.Failed, desk.RunError:
		return sRed
	case desk.RunBlocked:
		return sYellow
	}
	return ""
}

func pad(s string, n int) string {
	if w := textWidth(s); w < n {
		return s + strings.Repeat(" ", n-w)
	}
	return s
}

func short(at string) string {
	t, err := time.Parse(time.RFC3339, at)
	if err != nil {
		return at
	}
	t = t.Local()
	if time.Since(t) < 24*time.Hour {
		return t.Format("15:04")
	}
	return t.Format("Jan 02")
}

func (a *app) draw() {
	W, H := a.cols, a.rows
	if W < 20 || H < 10 {
		os.Stdout.WriteString("\x1b[H\x1b[2Jinkwell: window too small")
		return
	}
	var lines []string
	newRow := func() *row { return &row{max: W} }

	// Header.
	running, toDecide := 0, 0
	for _, r := range a.snap.runs {
		if r.State == desk.RunWorking || r.State == desk.RunStarting || r.State == desk.RunBlocked {
			running++
		}
	}
	for _, it := range a.snap.items {
		if it.Open() {
			toDecide++
		}
	}
	state := "watching"
	if a.devSrc != "" {
		state = "dev · watching"
	}
	switch {
	case a.snap.thinking != "":
		state = strings.TrimSuffix(state, "watching") + "thinking (" + a.snap.thinking + ")"
	case a.engineAt == "elsewhere":
		state = "engine in another process"
	case a.engineAt != "here":
		state = a.engineAt
	}
	waiting := 0
	for _, it := range a.snap.items {
		if it.Status == desk.Waiting {
			waiting++
		}
	}
	budget := ""
	if a.snap.budget > 0 {
		budget = fmt.Sprintf(" · today %d/%d", a.snap.used, a.snap.budget)
		if waiting > 0 {
			budget += fmt.Sprintf(" (+%d waiting)", waiting)
		}
	}
	right := fmt.Sprintf("%s · %s · %d running · %d to decide%s ", state, a.d.Config.Agent, running, toDecide, budget)
	h := newRow()
	h.add(sBold+sAccent, " inkwell ")
	h.add(sDim, " "+tail(home(a.d.Dir), W-h.w-textWidth(right)-2))
	h.add("", strings.Repeat(" ", max(1, W-h.w-textWidth(right))))
	h.add(sDim, right)
	lines = append(lines, h.String())

	// Tabs.
	tr := newRow()
	tr.add("", " ")
	for v := 0; v < viewCount; v++ {
		label := fmt.Sprintf(" %d %s %d ", v+1, viewNames[v], a.count(v))
		if v == a.view {
			tr.add(sRev+sBold, label)
		} else {
			tr.add(sDim, label)
		}
		tr.add("", " ")
	}
	lines = append(lines, tr.String())
	sep := sDim + strings.Repeat("─", W) + sReset
	lines = append(lines, sep)

	rest := H - 7
	listH := max(3, rest*2/5)
	detailH := rest - listH

	// List, scrolled to keep the selection visible.
	list := a.listRows(W)
	sel := a.sel[a.view]
	top := 0
	if sel >= listH {
		top = sel - listH + 1
	}
	for i := 0; i < listH; i++ {
		j := top + i
		if j < len(list) {
			lines = append(lines, list[j])
		} else if j == 0 {
			r := newRow()
			r.add(sDim, a.empty())
			lines = append(lines, r.String())
		} else {
			lines = append(lines, "")
		}
	}
	lines = append(lines, sep)

	detail := a.detail(W - 2)
	if len(detail) > detailH {
		if a.screenShown() {
			detail = append(detail[:2], detail[len(detail)-(detailH-2):]...) // keep the header, show the newest lines
		} else {
			detail = detail[:detailH]
		}
	}
	for i := 0; i < detailH; i++ {
		if i < len(detail) {
			lines = append(lines, " "+fit(detail[i], W-1))
		} else {
			lines = append(lines, "")
		}
	}
	lines = append(lines, sep)

	// Input.
	prompt := "› "
	promptStyle := sAccent + sBold
	if a.rejecting != "" {
		prompt = "why reject " + a.rejecting + "? › "
		promptStyle = sYellow + sBold
	}
	in := newRow()
	in.add(promptStyle, prompt)
	avail := W - in.w - 1
	text := a.input
	// Scroll the input so the cursor stays visible.
	start := 0
	for textWidth(string(text[start:a.cursor])) > avail {
		start++
	}
	if len(text) == 0 && a.rejecting == "" {
		if a.focus == focusInput {
			in.add(sDim, "type a request and press Enter (@codex … picks the agent)")
		} else {
			in.add(sDim, "esc or i to type a request")
		}
	} else {
		in.add("", strings.ReplaceAll(string(text[start:]), "\n", "⏎"))
	}
	cursorCol := textWidth(prompt) + textWidth(strings.ReplaceAll(string(text[start:a.cursor]), "\n", "⏎")) + 1
	lines = append(lines, in.String())

	// Footer: a message for a while, otherwise the keys that work now.
	f := newRow()
	if a.message != "" && time.Since(a.msgAt) < 8*time.Second {
		style := sDim
		if a.msgErr {
			style = sRed
		}
		f.add(style, " "+a.message)
	} else if a.devErr != "" {
		f.add(sRed, " "+a.devErr)
	} else if a.snap.err != nil {
		f.add(sRed, " "+a.snap.err.Error())
	} else {
		f.add(sDim, " "+a.hints())
	}
	lines = append(lines, f.String())

	var out strings.Builder
	out.WriteString("\x1b[?25l\x1b[H")
	for i, l := range lines {
		if i >= H {
			break
		}
		out.WriteString(l)
		out.WriteString("\x1b[K")
		if i < H-1 {
			out.WriteString("\r\n")
		}
	}
	if a.focus == focusInput || a.rejecting != "" {
		fmt.Fprintf(&out, "\x1b[%d;%dH\x1b[?25h", H-1, cursorCol)
	}
	os.Stdout.WriteString(out.String())
}

func (a *app) hints() string {
	if a.rejecting != "" {
		return "enter reject · esc cancel"
	}
	if a.focus == focusInput {
		return "enter run · ↑↓ select · tab view · esc list keys · ctrl+c quit"
	}
	switch a.view {
	case viewProposals:
		return "a accept · r reject · enter attach · ↑↓ jk select · tab view · i type · q quit"
	case viewRuns:
		return "enter attach (ctrl+\\ back) · ↑↓ jk select · tab view · i type · q quit"
	case viewWatchers:
		return "enter attach to the watcher's process · ↑↓ jk select · tab view · i type · q quit"
	}
	return "↑↓ jk select · tab view · i type · q quit"
}

func (a *app) empty() string {
	switch a.view {
	case viewProposals:
		return "  No proposals yet. Type a request below: it is accepted and runs right away."
	case viewRuns:
		return "  No runs yet."
	case viewEvents:
		return "  No events yet."
	case viewKnowledge:
		return "  No knowledge yet. Passes write it; you can edit the files too."
	}
	return ""
}

func (a *app) listRows(W int) []string {
	var out []string
	mark := func(i int) (*row, string) {
		r := &row{max: W}
		base := ""
		if i == a.sel[a.view] {
			base = sRev
			if a.focus == focusInput {
				base = sBold
			}
			r.add(base, "›")
		} else {
			r.add("", " ")
		}
		return r, base
	}
	switch a.view {
	case viewProposals:
		for i, it := range a.snap.items {
			r, base := mark(i)
			r.add(base, " "+it.ID+"  ")
			r.add(base+statusStyle(it.Status), pad(it.Status, 9))
			r.add(base+sDim, pad(strings.Join(it.Watchers, ","), 10)+" ")
			r.add(base, it.Title)
			r.pad(base)
			out = append(out, r.String())
		}
	case viewRuns:
		for i, rv := range a.snap.runs {
			r, base := mark(i)
			r.add(base, " "+rv.ID+"  ")
			r.add(base+statusStyle(rv.State), pad(rv.State, 9))
			r.add(base+sDim, pad(rv.Agent, 8)+pad(rv.Terminal, 7)+pad(rv.Proposal, 8)+pad(short(rv.Started), 7))
			if it := a.item(rv.Proposal); it != nil {
				r.add(base, it.Title)
			}
			r.pad(base)
			out = append(out, r.String())
		}
	case viewWatchers:
		for i, w := range a.snap.watchers {
			r, base := mark(i)
			r.add(base+sBold, " "+pad(w.ID, 12))
			r.add(base+sDim, pad(w.Kind, 9))
			r.add(base+statusStyle(w.Status), pad(w.Status, 8))
			r.add(base, a.scoreText(w))
			r.pad(base)
			out = append(out, r.String())
		}
	case viewKnowledge:
		for i, e := range a.snap.entries {
			r, base := mark(i)
			style := base
			if !e.Active() {
				style = base + sDim
			}
			r.add(base+sCyan, " "+pad(e.Type, 9))
			r.add(style+sBold, pad(e.ID, 26)+" ")
			r.add(style, e.Title)
			r.pad(base)
			out = append(out, r.String())
		}
	case viewEvents:
		for i, e := range a.snap.events {
			r, base := mark(i)
			r.add(base+sDim, " "+e.ID+"  "+pad(short(e.At), 7))
			r.add(base+sCyan, pad(e.Watcher, 10))
			r.add(base, e.Body)
			r.pad(base)
			out = append(out, r.String())
		}
	}
	return out
}

func (a *app) scoreText(w desk.WatcherView) string {
	s := w.Score
	if w.Kind == desk.KindRuns {
		return "reports runs; makes no proposals"
	}
	rate := "–"
	if w.Kind == desk.KindRequest {
		rate = "100%"
	} else if r, ok := s.Acceptance(); ok {
		rate = fmt.Sprintf("%d%%", r)
	}
	return fmt.Sprintf("acceptance %-4s  %3d proposals  %3d accepted  %3d rejected  %3d wrong fix  %3d held  %3d recurred",
		rate, s.Proposals, s.Accepted, s.Rejected, s.BadFix, s.Held, s.Recurred)
}

func (a *app) item(id string) *desk.Item {
	for i := range a.snap.items {
		if a.snap.items[i].ID == id {
			return &a.snap.items[i]
		}
	}
	return nil
}

func (a *app) screenShown() bool {
	r := a.selectedRun()
	return r != nil && a.snap.screenOf == r.Terminal && (a.view == viewRuns || a.view == viewProposals)
}

// detail renders the pane under the list for the selected row.
func (a *app) detail(W int) []string {
	var out []string
	add := func(s string) { out = append(out, wrap(s, W)...) }
	field := func(name, value string) {
		if strings.TrimSpace(value) == "" {
			return
		}
		lines := wrap(value, W-10)
		for i, l := range lines {
			if i == 0 {
				out = append(out, sDim+pad(name, 10)+sReset+l)
			} else {
				out = append(out, strings.Repeat(" ", 10)+l)
			}
		}
	}
	screen := func(r *desk.RunView) {
		if a.snap.screenOf != r.Terminal {
			return
		}
		lines := strings.Split(strings.TrimRight(clean(a.snap.screen), "\n "), "\n")
		blank := false
		for _, l := range lines {
			// Agents draw on a full-height screen; runs of blank lines would push the content out of the pane.
			if strings.TrimSpace(l) == "" {
				if blank {
					continue
				}
				blank = true
			} else {
				blank = false
			}
			cut := &row{max: W}
			cut.add("", l)
			out = append(out, cut.String())
		}
	}
	switch a.view {
	case viewProposals:
		it := a.selectedItem()
		if it == nil {
			return nil
		}
		if r := a.latestRun(it.ID); r != nil && a.snap.screenOf == r.Terminal {
			out = append(out, sBold+it.ID+" "+it.Title+sReset)
			out = append(out, sDim+fmt.Sprintf("%s on %s in %s · %s%s", r.ID, r.Agent, r.Terminal, r.State, attachHint(r))+sReset)
			screen(r)
			return out
		}
		out = append(out, sBold+it.ID+" "+it.Title+sReset)
		field("status", it.Status)
		if len(it.Events) > 0 {
			field("from", strings.Join(it.Watchers, ", ")+" · "+strings.Join(it.Events, ", "))
		}
		field("why", it.Why)
		field("task", it.Task)
		field("check", it.Check)
		if c := it.Change; c != nil {
			field("watcher", c.Action+" "+c.Watcher.ID+" ("+c.Watcher.Kind+")")
			field("purpose", c.Watcher.Purpose)
			field("command", c.Watcher.Spec["command"])
			field("every", c.Watcher.Spec["every"])
		}
		field("note", it.Note)
		if it.Blame != "" {
			field("blame", it.Blame)
		}
	case viewRuns:
		if i := a.sel[viewRuns]; i < len(a.snap.runs) {
			r := &a.snap.runs[i]
			out = append(out, sBold+r.ID+" "+r.Proposal+sReset)
			out = append(out, sDim+fmt.Sprintf("%s in %s · %s · %s%s", r.Agent, r.Terminal, r.State, home(r.Workdir), attachHint(r))+sReset)
			screen(r)
		}
	case viewWatchers:
		if i := a.sel[viewWatchers]; i < len(a.snap.watchers) {
			w := a.snap.watchers[i]
			out = append(out, sBold+w.ID+sReset)
			field("kind", w.Kind)
			field("purpose", w.Purpose)
			field("by", w.By)
			field("status", w.Status)
			field("command", w.Spec["command"])
			if w.Kind == desk.KindProcess {
				field("files", home(a.d.WatcherDir(w.ID)))
				field("process", "hc terminal "+engine.TerminalName(a.d, w.ID)+" · enter to attach")
			}
		}
	case viewKnowledge:
		if i := a.sel[viewKnowledge]; i < len(a.snap.entries) {
			e := a.snap.entries[i]
			out = append(out, sBold+e.Title+sReset+sDim+"  "+e.ID+".md · "+e.Type+" · "+e.Updated+sReset)
			field("about", e.Description)
			field("sources", strings.Join(e.Sources, ", "))
			if !e.Active() {
				field("status", e.Status)
			}
			add(e.Body)
		}
	case viewEvents:
		if i := a.sel[viewEvents]; i < len(a.snap.events) {
			e := a.snap.events[i]
			out = append(out, sBold+e.ID+sReset+sDim+"  "+e.Watcher+" · "+e.At+sReset)
			add(e.Body)
			for _, ref := range e.Refs {
				add(ref)
			}
		}
	}
	return out
}

func home(p string) string {
	if h, err := os.UserHomeDir(); err == nil {
		if rel, err := filepath.Rel(h, p); err == nil && !strings.HasPrefix(rel, "..") {
			return filepath.Join("~", rel)
		}
	}
	return p
}

func live(r *desk.RunView) bool {
	return r.State != desk.RunGone && r.State != desk.RunExited && r.State != desk.RunFailed
}

func attachHint(r *desk.RunView) string {
	switch {
	case r.State == desk.RunBlocked:
		return " · waiting for you: enter to attach and answer"
	case live(r):
		return " · enter to attach"
	}
	return ""
}

// tail keeps the end of a path that is wider than width, marking the cut with an ellipsis.
func tail(p string, width int) string {
	if width < 2 || textWidth(p) <= width {
		if width < 2 {
			return ""
		}
		return p
	}
	r := []rune(p)
	for len(r) > 0 && textWidth(string(r))+1 > width {
		r = r[1:]
	}
	return "…" + string(r)
}

// attachWatcher puts the owner's terminal on the selected watcher's process, to see what it is doing.
func (a *app) attachWatcher() {
	i := a.sel[viewWatchers]
	if i >= len(a.snap.watchers) || a.snap.watchers[i].Kind != desk.KindProcess {
		a.say(true, "Select a watcher that runs a process.")
		return
	}
	w := a.snap.watchers[i]
	terms, err := a.d.Backend.List(context.Background(), map[string]string{"inkwell.desk": a.d.ID, "inkwell.kind": "watcher"})
	if err != nil {
		a.say(true, "%v", err)
		return
	}
	name := engine.TerminalName(a.d, w.ID)
	for _, t := range terms {
		if t.Name == name && t.State == "live" {
			a.t.suspend()
			fmt.Fprintf(os.Stdout, "inkwell: attaching to watcher %s (%s). ctrl+\\ comes back.\r\n", w.ID, t.Address)
			err := a.d.Backend.Attach(t.Address)
			if rerr := a.t.resume(); rerr != nil && err == nil {
				err = rerr
			}
			a.rows, a.cols = size()
			if err != nil {
				a.say(true, "attach %s: %v", t.Address, err)
			} else {
				a.say(false, "Back from watcher %s.", w.ID)
			}
			return
		}
	}
	a.say(true, "Watcher %s has no live process right now.", w.ID)
}
