// Command inkwell finds work for coding agents. With no arguments it opens the TUI on the desk in the current
// directory.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/shiqimei/inkwell/internal/backend"
	"github.com/shiqimei/inkwell/internal/desk"
	"github.com/shiqimei/inkwell/internal/tui"
)

const usage = `inkwell - finds work for coding agents

Usage:
  inkwell [-d dir]                         the TUI: type a request, watch runs, decide, attach
  inkwell init [dir]                       write inkwell.json and knowledge/charter.md
  inkwell request [-d dir] [-agent a] <text>   run the owner's request now (- reads stdin)
  inkwell list [-d dir]                    proposals
  inkwell show [-d dir] <id>
  inkwell propose [-d dir] -event E-1 [-event E-2] -title T -task T [-why W] [-check C]
  inkwell accept [-d dir] <id> [note]
  inkwell reject [-d dir] <id> <reason>
  inkwell runs [-d dir]                    runs and their state
  inkwell watchers [-d dir]                watchers with their scoreboard
  inkwell events [-d dir]
  inkwell emit [-d dir] [-key K] <watcher> <text>
  inkwell attach [-d dir] <run>            take over a run's terminal (ctrl+\ detaches)

Runs go through herdr-core (hc). Flags go before arguments.
`

var version = "dev"

func main() {
	if err := run(os.Args[1:]); err != nil {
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
	dir := fs.String("d", ".", "desk directory")
	agent := fs.String("agent", "", "agent to run on (default: the desk's)")
	key := fs.String("key", "", "event key for deduplication (default: hash of the text)")
	title := fs.String("title", "", "proposal title")
	task := fs.String("task", "", "proposal task")
	why := fs.String("why", "", "why it matters")
	check := fs.String("check", "", "how we will know it worked")
	var events multi
	fs.Var(&events, "event", "event the proposal cites (repeatable)")
	showVersion := fs.Bool("version", false, "print the version")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *showVersion {
		fmt.Println("inkwell", version)
		return nil
	}
	rest := fs.Args()
	ctx := context.Background()

	switch cmd {
	case "", "tui":
		d, err := open(*dir)
		if err != nil {
			return err
		}
		return tui.Run(d)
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
		if len(rest) < 2 {
			return fmt.Errorf("usage: inkwell emit <watcher> <text>")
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
