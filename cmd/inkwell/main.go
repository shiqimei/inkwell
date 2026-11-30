// Command inkwell is a demand-sensing harness for local models: it watches a project's signals (feedback, crashes,
// CI, issues), tells demand from noise, and writes proposals that coding agents can work on once the owner picks them.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/shiqimei/inkwell/internal/agent"
	"github.com/shiqimei/inkwell/internal/config"
	"github.com/shiqimei/inkwell/internal/llm"
	"github.com/shiqimei/inkwell/internal/sense"
	"github.com/shiqimei/inkwell/internal/tools"
)

const usage = `inkwell - demand sensing on a local model

It watches a project's signals, tells demand from noise, and writes proposals
for coding agents. You pick; they work.

Usage:
  inkwell [-c] [prompt]              Interactive agent in this directory (-c: continue)
  inkwell init [dir]                 Create inkwell.json and CHARTER.md in dir
  inkwell sense [-d dir] [-q]        Run one pass: gather new events, write proposals
  inkwell watch [-d dir] [-every 30m] Run a pass, sleep, repeat
  inkwell list [-d dir] [-all]       List open proposals (-all: every proposal)
  inkwell show [-d dir] <id>         Print one proposal
  inkwell accept [-d dir] <id> [note]
  inkwell reject [-d dir] <id> <reason>

The desk directory (default .) holds inkwell.json, CHARTER.md and .inkwell/.
The model server is set in ~/.inkwell/config.json or INKWELL_BASE_URL,
INKWELL_MODEL, INKWELL_API_KEY, INKWELL_THINKING (default: oMLX on
127.0.0.1:8000, key from ~/.omlx/api-key).`

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, "inkwell:", err)
		os.Exit(1)
	}
}

// version is set at release build time with -ldflags "-X main.version=v0.1.0".
var version = "dev"

func run(args []string) error {
	if len(args) > 0 && (args[0] == "--version" || args[0] == "-v" || args[0] == "version") {
		fmt.Println("inkwell", version)
		return nil
	}
	if len(args) == 0 || strings.HasPrefix(args[0], "-") && args[0] != "-h" && args[0] != "--help" {
		return chat(args)
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		fmt.Println(usage)
		return nil
	}
	cmd, rest := args[0], args[1:]
	fs := flag.NewFlagSet(cmd, flag.ContinueOnError)
	dir := fs.String("d", ".", "desk directory")
	quiet := fs.Bool("q", false, "do not stream the model's output")
	every := fs.Duration("every", 0, "time between passes (watch)")
	all := fs.Bool("all", false, "list every proposal")
	switch cmd {
	case "init":
		target := "."
		if len(rest) > 0 {
			target = rest[0]
		}
		return initDesk(target)
	case "chat":
		return chat(rest)
	case "sense", "watch", "list", "show", "accept", "reject":
	default:
		// Anything else is the first prompt of an interactive session.
		return chat(args)
	}
	if err := fs.Parse(rest); err != nil {
		return err
	}
	desk, err := config.LoadDesk(*dir)
	if err != nil {
		return err
	}
	switch cmd {
	case "sense":
		return senseLoop(desk, *quiet, 0)
	case "watch":
		interval := *every
		if interval == 0 {
			interval = 30 * time.Minute
			if desk.Every != "" {
				if interval, err = time.ParseDuration(desk.Every); err != nil {
					return fmt.Errorf("inkwell.json every: %w", err)
				}
			}
		}
		return senseLoop(desk, *quiet, interval)
	case "list":
		return list(desk, *all)
	}
	ledger, err := sense.LoadLedger(desk)
	if err != nil {
		return err
	}
	pos := fs.Args()
	if len(pos) == 0 {
		return fmt.Errorf("%s needs a proposal id", cmd)
	}
	id := normalizeID(pos[0])
	note := strings.Join(pos[1:], " ")
	switch cmd {
	case "show":
		p, ok := ledger.Find(id)
		if !ok {
			return fmt.Errorf("no proposal %s", id)
		}
		fmt.Print(p.Markdown())
		return nil
	case "accept":
		return ledger.Decide(id, sense.Accepted, note)
	default:
		if note == "" {
			return errors.New("reject needs a one-line reason: it is how inkwell learns your taste")
		}
		return ledger.Decide(id, sense.Rejected, note)
	}
}

func normalizeID(id string) string {
	id = strings.ToUpper(id)
	if !strings.HasPrefix(id, "P-") {
		var n int
		if _, err := fmt.Sscan(id, &n); err == nil {
			return fmt.Sprintf("P-%04d", n)
		}
		return "P-" + id
	}
	return id
}

func list(desk config.Desk, all bool) error {
	ledger, err := sense.LoadLedger(desk)
	if err != nil {
		return err
	}
	shown := 0
	for _, it := range ledger.Items() {
		if !all && it.Status != sense.Proposed {
			continue
		}
		shown++
		line := fmt.Sprintf("%s  %-8s  %s", it.ID, it.Status, it.Title)
		if it.Note != "" {
			line += "  (" + it.Note + ")"
		}
		fmt.Println(line)
	}
	if shown == 0 {
		fmt.Println("no open proposals")
	}
	if acc, dec := ledger.Acceptance(); dec > 0 {
		fmt.Printf("\naccepted %d of %d decided\n", acc, dec)
	}
	return nil
}

func senseLoop(deskCfg config.Desk, quiet bool, interval time.Duration) error {
	model, err := config.LoadModel()
	if err != nil {
		return err
	}
	client := &llm.Client{BaseURL: model.BaseURL, APIKey: model.APIKey, Model: model.Model}
	out := newPrinter(quiet)
	desk, err := sense.Open(deskCfg, func(system, sessionPath string, toolSet []tools.Tool) (*agent.Agent, error) {
		a, err := agent.New(client, model, toolSet, system, sessionPath)
		if a != nil {
			a.OnEvent = out.event
		}
		return a, err
	}, model.ToolOutput)
	if err != nil {
		return err
	}
	desk.Log = func(format string, args ...any) { out.status(fmt.Sprintf(format, args...)) }
	if desk.Agent.Resumed() {
		out.status(fmt.Sprintf("resuming session %s (%d messages)", desk.Agent.Session.ID, len(desk.Agent.Messages)))
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	for {
		res, err := desk.Pass(ctx)
		out.endAnswer()
		switch {
		case ctx.Err() != nil:
			return nil
		case err != nil && interval == 0:
			return err
		case err != nil:
			out.status("pass failed: " + err.Error())
		case res.Skipped:
			out.status("nothing new")
		default:
			out.status(fmt.Sprintf("%d new events -> %d proposals (%d submitted, %d dropped)", res.Events, len(res.Filed), res.Submitted, len(res.Dropped)))
			for _, p := range res.Filed {
				fmt.Printf("%s  %s\n", p.ID, p.Title)
			}
		}
		if interval == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}

// printer streams the model's answer and status lines to stderr; stdout gets only the filed proposals, so scripts
// can read it.
type printer struct {
	quiet    bool
	tty      bool
	thinking bool
	midLine  bool
}

func newPrinter(quiet bool) *printer {
	info, err := os.Stderr.Stat()
	return &printer{quiet: quiet, tty: err == nil && info.Mode()&os.ModeCharDevice != 0}
}

func (p *printer) dim(s string) string {
	if p.tty {
		return "\x1b[2m" + s + "\x1b[0m"
	}
	return s
}

func (p *printer) status(s string) {
	p.endAnswer()
	fmt.Fprintln(os.Stderr, p.dim("["+s+"]"))
}

func (p *printer) endAnswer() {
	if p.midLine {
		fmt.Fprintln(answerOut(p.quiet))
		p.midLine = false
	}
}

func answerOut(quiet bool) io.Writer {
	if quiet {
		return io.Discard
	}
	return os.Stderr
}

func (p *printer) event(e agent.Event) {
	switch e.Kind {
	case agent.EventDelta:
		if e.Delta.Reasoning != "" && !p.thinking {
			p.thinking = true
			if !p.quiet {
				fmt.Fprint(os.Stderr, p.dim("thinking… "))
			}
		}
		if e.Delta.Text != "" {
			p.thinking = false
			fmt.Fprint(answerOut(p.quiet), e.Delta.Text)
			p.midLine = !strings.HasSuffix(e.Delta.Text, "\n")
		}
	case agent.EventToolStart:
		p.thinking = false
		p.status("· " + e.Tool + " " + summarize(e.Args))
	case agent.EventToolError:
		p.status("  (" + e.Tool + " error)")
	case agent.EventMetrics:
		p.thinking = false
		tag := ""
		if e.Metrics.Kind == "compaction" {
			tag = "compaction · "
		}
		p.status(tag + e.Metrics.Format())
	case agent.EventCompactionStart:
		p.status(fmt.Sprintf("compacting at ~%dk tokens", e.PromptTokens/1000))
	}
}

func summarize(args string) string {
	text := strings.Join(strings.Fields(args), " ")
	if len(text) > 100 {
		text = text[:97] + "..."
	}
	return text
}

const deskTemplate = `{
  "sources": [
    {
      "name": "github-issues",
      "command": "gh issue list --state open --limit 50 --json number,title,updatedAt,comments --jq '.[] | \"#\\(.number) \\(.title) (updated \\(.updatedAt), \\(.comments | length) comments)\"'"
    },
    {
      "name": "ci",
      "command": "gh run list --limit 20 --json databaseId,workflowName,conclusion,headBranch,createdAt --jq '.[] | select(.conclusion == \"failure\") | \"run \\(.databaseId) \\(.workflowName) failed on \\(.headBranch) at \\(.createdAt)\"'"
    }
  ],
  "every": "30m"
}
`

const charterTemplate = `# Charter

Who this is for:
- (the people who use this project, and what they use it for)

What matters:
- (what makes them stay: speed, correctness, a specific workflow)

What we won't do:
- (out of scope, even if someone asks)
`

func initDesk(dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for name, content := range map[string]string{config.DeskFile: deskTemplate, config.CharterFile: charterTemplate} {
		path := filepath.Join(dir, name)
		if _, err := os.Stat(path); err == nil {
			fmt.Fprintf(os.Stderr, "kept existing %s\n", path)
			continue
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			return err
		}
		fmt.Fprintf(os.Stderr, "wrote %s\n", path)
	}
	gitignore := filepath.Join(dir, ".gitignore")
	data, _ := os.ReadFile(gitignore)
	if !strings.Contains(string(data), ".inkwell/") {
		f, err := os.OpenFile(gitignore, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		defer f.Close()
		if _, err := f.WriteString(".inkwell/\n"); err != nil {
			return err
		}
	}
	fmt.Fprintln(os.Stderr, "Edit CHARTER.md and the sources in inkwell.json, then run: inkwell sense")
	return nil
}
