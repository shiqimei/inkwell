// Command inkwell finds work for coding agents. With no arguments it opens the TUI on the desk in the current
// directory.
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"

	"github.com/shiqimei/inkwell/internal/backend"
	"github.com/shiqimei/inkwell/internal/desk"
	"github.com/shiqimei/inkwell/internal/dev"
	"github.com/shiqimei/inkwell/internal/engine"
	"github.com/shiqimei/inkwell/internal/knowledge"
	"github.com/shiqimei/inkwell/internal/store"
	"github.com/shiqimei/inkwell/internal/tui"
)

const usage = `inkwell - finds work for coding agents

Usage:
  inkwell [-d dir]                         the TUI: type a request, watch runs, decide, attach
  inkwell dev [-d dir]                     the TUI built from the source here, reloaded when the source changes
  inkwell init [dir]                       write inkwell.json and knowledge/charter.md
  inkwell request [-d dir] [-agent a] <text>   run the owner's request now (- reads stdin)
  inkwell list [-d dir]                    proposals
  inkwell show [-d dir] <id>
  inkwell propose [-d dir] -event E-1 [-event E-2] -title T -task T [-why W] [-check C]
  inkwell accept [-d dir] <id> [note]
  inkwell reject [-d dir] <id> <reason>
  inkwell runs [-d dir]                    runs and their state
  inkwell serve [-d dir]                   run the watchers and passes without the TUI
  inkwell pass [-d dir] [reason]           think once now and print what it did
  inkwell passes [-d dir]                  past passes
  inkwell watchers [-d dir]                watchers with their scoreboard
  inkwell watcher add [-d dir] -command C -purpose P <id>   (C runs in watchers/<id>/)
  inkwell watcher retire [-d dir] <id>
  inkwell knowledge [-d dir] [id]          knowledge entries, or one entry
  inkwell events [-d dir]
  inkwell emit [-d dir] [-key K] <watcher> <text>   one event; "-" reads one event per stdin line
  inkwell attach [-d dir] <run>            take over a run's terminal (ctrl+\ detaches)

Runs go through herdr-core (hc). Flags go before arguments.
`

var version = "dev"

func main() {
	err := run(os.Args[1:])
	if errors.Is(err, tui.ErrReload) {
		os.Exit(dev.ExitReload)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "inkwell:", err)
		os.Exit(1)
	}
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func open(dir string) (*desk.Desk, error) {
	return desk.Open(dir, backend.NewHC())
}

func run(args []string) error {
	cmd := ""
	if len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		cmd, args = args[0], args[1:]
	}
	fs := flag.NewFlagSet("inkwell "+cmd, flag.ContinueOnError)
	fs.Usage = func() { fmt.Fprint(os.Stderr, usage) }
	// A watcher's process gets INKWELL_DESK, so a bare "$INKWELL emit" finds its desk from any directory.
	defaultDir := "."
	if env := os.Getenv("INKWELL_DESK"); env != "" {
		defaultDir = env
	}
	dir := fs.String("d", defaultDir, "desk directory (default: $INKWELL_DESK or .)")
	agent := fs.String("agent", "", "agent to run on (default: the desk's)")
	key := fs.String("key", "", "event key for deduplication (default: hash of the text)")
	title := fs.String("title", "", "proposal title")
	task := fs.String("task", "", "proposal task")
	why := fs.String("why", "", "why it matters")
	check := fs.String("check", "", "how we will know it worked")
	command := fs.String("command", "", "watcher command, run in watchers/<id>/")
	purpose := fs.String("purpose", "", "what the watcher is for")
	var events multi
	fs.Var(&events, "event", "event the proposal cites (repeatable)")
	showVersion := fs.Bool("version", false, "print the version")
	// "inkwell watcher add -kind poll ... <id>": the subcommand comes before the flags.
	sub := ""
	if cmd == "watcher" && len(args) > 0 && !strings.HasPrefix(args[0], "-") {
		sub, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		fmt.Println("inkwell", version)
		return nil
	}
	rest := fs.Args()
	if sub != "" {
		rest = append([]string{sub}, rest...)
	}
	ctx := context.Background()

	switch cmd {
	case "", "tui":
		d, err := open(*dir)
		if err != nil {
			return err
		}
		return tui.Run(d)
	case "dev":
		src, err := dev.FindSource(".")
		if err != nil {
			return err
		}
		return dev.Run(src, []string{"-d", *dir})
	case "help", "-h", "--help":
		fmt.Print(usage)
		return nil
	case "version":
		fmt.Println("inkwell", version)
		return nil
	case "init":
		target := *dir
		if len(rest) > 0 {
			target = rest[0]
		}
		wrote, err := desk.Init(target)
		for _, p := range wrote {
			fmt.Println("wrote", p)
		}
		return err
	}

	d, err := open(*dir)
	if err != nil {
		return err
	}
	switch cmd {
	case "request":
		text := strings.Join(rest, " ")
		if text == "-" {
			data, err := io.ReadAll(os.Stdin)
			if err != nil {
				return err
			}
			text = string(data)
		}
		it, r, err := d.Request(ctx, text, *agent)
		if err != nil {
			return err
		}
		fmt.Printf("%s running as %s on %s in %s (inkwell attach %s)\n", it.ID, r.ID, r.Agent, r.Terminal, r.ID)
	case "list":
		_, _ = d.Sync(ctx)
		items, err := d.Items()
		if err != nil {
			return err
		}
		for _, it := range items {
			fmt.Printf("%s  %-9s %-10s %s\n", it.ID, it.Status, strings.Join(it.Watchers, ","), it.Title)
		}
	case "show":
		if len(rest) != 1 {
			return fmt.Errorf("usage: inkwell show <id>")
		}
		_, _ = d.Sync(ctx)
		it, err := d.Item(rest[0])
		if err != nil {
			return err
		}
		return printJSON(it)
	case "propose":
		it, err := d.Propose(desk.Proposal{Events: events, Title: *title, Task: *task, Why: *why, Check: *check, Agent: *agent})
		if err != nil {
			return err
		}
		fmt.Println(it.ID)
	case "accept", "reject":
		if len(rest) < 1 {
			return fmt.Errorf("usage: inkwell %s <id> [note]", cmd)
		}
		it, r, err := d.Decide(ctx, rest[0], cmd == "accept", strings.Join(rest[1:], " "))
		if err != nil {
			return err
		}
		if r != nil {
			fmt.Printf("%s %s; running as %s on %s in %s\n", it.ID, it.Status, r.ID, r.Agent, r.Terminal)
		} else {
			fmt.Printf("%s %s\n", it.ID, it.Status)
		}
	case "runs":
		if _, err := d.Sync(ctx); err != nil {
			fmt.Fprintln(os.Stderr, "inkwell:", err)
		}
		runs, err := d.Runs()
		if err != nil {
			return err
		}
		for _, r := range runs {
			fmt.Printf("%s  %-8s %-7s %-6s %s  %s\n", r.ID, r.State, r.Agent, r.Terminal, r.Proposal, r.Started)
		}
	case "serve":
		e := engine.New(d)
		fmt.Fprintf(os.Stderr, "inkwell: serving %s (log: %s)\n", d.Dir, d.StatePath("engine.log"))
		ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
		defer stop()
		return e.Run(ctx)
	case "pass":
		release, err := store.TryLock(d.StatePath("engine.lock"))
		if err != nil {
			return fmt.Errorf("%w: the running engine thinks on its own", engine.ErrElsewhere)
		}
		defer release()
		e := engine.New(d)
		reason := strings.Join(rest, " ")
		if reason == "" {
			reason = e.Due()
		}
		if reason == "" {
			reason = "the owner asked for a pass"
		}
		rec, err := e.Pass(ctx, reason)
		if err != nil {
			return err
		}
		return printJSON(rec)
	case "passes":
		ps, err := engine.Passes(d)
		if err != nil {
			return err
		}
		for _, p := range ps {
			status := p.Status
			if p.Kind == "started" {
				status = "running"
			}
			fmt.Printf("%s  %s  %-7s filed %v watchers %v knowledge %v digested %v  %s\n", p.ID, p.At, status, p.Filed, p.Watchers, p.Knowledge, p.Digested, p.Trigger)
			for _, pr := range p.Problems {
				fmt.Printf("    problem: %s\n", pr)
			}
		}
	case "watcher":
		if len(rest) < 2 {
			return fmt.Errorf("usage: inkwell watcher add|retire [flags] <id>")
		}
		switch rest[0] {
		case "add":
			if err := d.AddWatcher(desk.Watcher{ID: rest[1], Kind: desk.KindProcess, Spec: map[string]string{"command": *command}, Purpose: *purpose}); err != nil {
				return err
			}
			fmt.Println("added", rest[1])
		case "retire":
			if err := d.SetWatcherStatus(rest[1], desk.WatcherRetired); err != nil {
				return err
			}
			fmt.Println("retired", rest[1])
		default:
			return fmt.Errorf("usage: inkwell watcher add|retire [flags] <id>")
		}
	case "knowledge":
		kb := engine.Bundle(d)
		if len(rest) == 1 {
			e, ok := kb.Get(rest[0])
			if !ok {
				return fmt.Errorf("no entry %s", rest[0])
			}
			fmt.Print(knowledge.Render(e))
			return nil
		}
		entries, err := kb.Load()
		if err != nil {
			return err
		}
		for _, e := range entries {
			fmt.Printf("%-9s %-30s %s\n", e.Type, e.ID, e.Title)
		}
	case "watchers":
		ws, err := d.Watchers()
		if err != nil {
			return err
		}
		for _, w := range ws {
			s := w.Score
			fmt.Printf("%-12s %-8s %-7s proposals %d  accepted %d  rejected %d  open %d\n", w.ID, w.Kind, w.Status, s.Proposals, s.Accepted, s.Rejected, s.Open)
		}
	case "events":
		events, err := d.Events()
		if err != nil {
			return err
		}
		for _, e := range events {
			fmt.Printf("%s  %s  %-10s %s\n", e.ID, e.At, e.Watcher, strings.ReplaceAll(e.Body, "\n", " ⏎ "))
		}
	case "emit":
		if len(rest) == 0 && os.Getenv("INKWELL_WATCHER") != "" {
			rest = []string{os.Getenv("INKWELL_WATCHER"), "-"}
		}
		if len(rest) < 2 {
			return fmt.Errorf("usage: inkwell emit <watcher> <text>|-")
		}
		if len(rest) == 2 && rest[1] == "-" {
			var signals []desk.Signal
			sc := bufio.NewScanner(os.Stdin)
			sc.Buffer(make([]byte, 64*1024), 1<<20)
			for sc.Scan() {
				if line := strings.TrimSpace(sc.Text()); line != "" {
					signals = append(signals, desk.Signal{Body: line})
				}
			}
			if err := sc.Err(); err != nil {
				return err
			}
			if !d.Running(rest[0]) {
				return fmt.Errorf("no running watcher %q", rest[0])
			}
			events, err := d.EmitMany(rest[0], signals, 0)
			if err != nil {
				return err
			}
			for _, e := range events {
				fmt.Println(e.ID)
			}
			return nil
		}
		e, isNew, err := d.Emit(rest[0], *key, strings.Join(rest[1:], " "))
		if err != nil {
			return err
		}
		if isNew {
			fmt.Println(e.ID)
		} else {
			fmt.Println(e.ID, "(seen)")
		}
	case "attach":
		if len(rest) != 1 {
			return fmt.Errorf("usage: inkwell attach <run>")
		}
		runs, err := d.Runs()
		if err != nil {
			return err
		}
		id := desk.NormalizeID("R", rest[0])
		for _, r := range runs {
			if r.ID == id {
				return d.Backend.Attach(r.Terminal)
			}
		}
		return fmt.Errorf("no run %s", id)
	default:
		return fmt.Errorf("unknown command %q (inkwell help)", cmd)
	}
	return nil
}

func printJSON(v any) error {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
