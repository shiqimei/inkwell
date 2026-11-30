package main

// The interactive mode: a plain inline terminal agent, so inkwell can run where coding agents run (a Fennec
// session in a herdr-core terminal) and take requests typed or pasted into it.
//
// Problem: a request pasted into a line-based prompt arrives with newlines in it, and a line reader would send each
// line as its own prompt. Solution: bracketed paste is turned on, and text between the paste markers is kept as
// one input; only Enter outside a paste submits.
//
// The terminal is told what the agent is doing through OSC 7501 (working, idle, error), the status protocol
// herdr-core reads, so a scheduler knows when a turn ends without guessing from the screen.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/shiqimei/inkwell/internal/agent"
	"github.com/shiqimei/inkwell/internal/config"
	"github.com/shiqimei/inkwell/internal/llm"
	"github.com/shiqimei/inkwell/internal/tools"
)

// chatSystemPrompt is the head of an interactive session. Like the desk prompt it holds nothing that changes during
// the session; the working directory is fixed per session.
func chatSystemPrompt(cwd string) string {
	parts := []string{
		"You are inkwell, an agent working in a local directory through the tools read and bash. You run on a local model server: reading input costs about 2 ms per token and writing about 20 ms per token.",
		"- Keep tool output small: grep, head, tail, wc and specific line ranges instead of whole files or full logs.",
		"- Change files with python in bash (read the file, str.replace the exact old text, write it back) or a heredoc for new files.",
		"- Think briefly and act. Do not restate file contents or plans you already wrote.",
		"- When done, reply with a short summary of what you did and how you checked it.",
		"",
		"Working directory: " + cwd,
	}
	for _, name := range []string{"AGENTS.md", "CLAUDE.md"} {
		data, err := os.ReadFile(filepath.Join(cwd, name))
		if err != nil {
			continue
		}
		text := strings.TrimSpace(string(data))
		if text == "" || strings.HasPrefix(text, "@") {
			continue
		}
		parts = append(parts, "", "Instructions ("+name+"):", text)
		break
	}
	return strings.Join(parts, "\n")
}

// sessionPath picks the session file for cwd: the latest one with -c, else a new one.
func sessionPath(cwd string, resume bool) string {
	sum := sha256.Sum256([]byte(cwd))
	dir := filepath.Join(config.Home(), "sessions", hex.EncodeToString(sum[:6]))
	if resume {
		files, _ := filepath.Glob(filepath.Join(dir, "*.jsonl"))
		sort.Strings(files)
		if len(files) > 0 {
			return files[len(files)-1]
		}
	}
	return filepath.Join(dir, time.Now().UTC().Format("20060102-150405")+fmt.Sprintf("-%d.jsonl", os.Getpid()))
}

func chat(args []string) error {
	fs := flag.NewFlagSet("chat", flag.ContinueOnError)
	resume := fs.Bool("c", false, "continue the latest session in this directory")
	if err := fs.Parse(args); err != nil {
		return err
	}
	model, err := config.LoadModel()
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	client := &llm.Client{BaseURL: model.BaseURL, APIKey: model.APIKey, Model: model.Model}
	a, err := agent.New(client, model, tools.Set(cwd, model.ToolOutput), chatSystemPrompt(cwd), sessionPath(cwd, *resume))
	if err != nil {
		return err
	}
	ui := newChatUI()
	defer ui.close()
	a.OnEvent = ui.event
	if *resume && a.Resumed() {
		ui.note(fmt.Sprintf("continuing %s (%d messages)", filepath.Base(a.Session.Path), len(a.Messages)))
	}
	ui.note(fmt.Sprintf("inkwell · %s · %s", model.Model, model.BaseURL))

	pending := []string{}
	if first := strings.TrimSpace(strings.Join(fs.Args(), " ")); first != "" {
		pending = append(pending, first)
	} else {
		ui.mu.Lock()
		ui.prompt()
		ui.mu.Unlock()
	}
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGHUP)
	for {
		if len(pending) == 0 {
			ui.status("idle", "")
			select {
			case in, ok := <-ui.inputs:
				if !ok {
					return nil
				}
				pending = append(pending, in)
			case <-sigs:
				return nil
			case <-ui.quit:
				return nil
			}
			continue
		}
		prompt := pending[0]
		pending = pending[1:]
		ctx, cancel := context.WithCancel(context.Background())
		ui.startTurn(cancel)
		ui.status("working", "")
		_, err := a.Prompt(ctx, prompt)
		interrupted := ctx.Err() != nil
		cancel()
		queued := ui.endTurn()
		switch {
		case interrupted:
			ui.note("interrupted")
		case err != nil:
			ui.note("error: " + err.Error())
			ui.status("error", err.Error())
			// The error state stays until the next input arrives.
			select {
			case in, ok := <-ui.inputs:
				if !ok {
					return nil
				}
				pending = append(pending, in)
			case <-sigs:
				return nil
			case <-ui.quit:
				return nil
			}
		}
		pending = append(pending, queued...)
	}
}

// chatUI owns the terminal: raw-ish input with a small line editor, streamed output, and status reports.
type chatUI struct {
	tty    bool
	saved  string
	inputs chan string
	// quit closes when the user exits (ctrl+d, ctrl+c twice, /exit). Closing stdin would not wake a blocked read
	// on a terminal, so exit is signalled here instead.
	quit     chan struct{}
	quitOnce sync.Once

	mu       sync.Mutex
	buf      []byte
	working  bool
	cancel   context.CancelFunc
	queued   []string
	thinking bool
	midLine  bool
	lastStop time.Time
}

func newChatUI() *chatUI {
	ui := &chatUI{inputs: make(chan string, 16), quit: make(chan struct{})}
	if info, err := os.Stdin.Stat(); err == nil && info.Mode()&os.ModeCharDevice != 0 {
		if saved, err := stty("-g"); err == nil {
			ui.saved = strings.TrimSpace(saved)
			// No canonical mode, no echo, no signal keys: ctrl+c arrives as a byte and is handled below. Output
			// processing stays on, so "\n" still moves to a new line.
			if _, err := stty("-icanon", "-echo", "-isig", "-ixon", "min", "1", "time", "0"); err == nil {
				ui.tty = true
				os.Stdout.WriteString("\x1b[?2004h")
			}
		}
	}
	go ui.read()
	return ui
}

func stty(args ...string) (string, error) {
	cmd := exec.Command("stty", args...)
	cmd.Stdin = os.Stdin
	out, err := cmd.Output()
	return string(out), err
}

func (ui *chatUI) close() {
	ui.status("idle", "")
	if ui.tty {
		os.Stdout.WriteString("\x1b[?2004l")
		_, _ = stty(ui.saved)
	}
}

// status reports the agent's state to the terminal (OSC 7501). Title and message are base64, as the protocol wants.
func (ui *chatUI) status(state, msg string) {
	if !ui.tty {
		return
	}
	fields := "state=" + state + ":app=inkwell"
	if msg != "" {
		if len(msg) > 200 {
			msg = msg[:200]
		}
		fields += ":msg=" + base64.StdEncoding.EncodeToString([]byte(msg))
	}
	os.Stdout.WriteString("\x1b]7501;" + fields + "\x1b\\")
}

func (ui *chatUI) exit() { ui.quitOnce.Do(func() { close(ui.quit) }) }

func (ui *chatUI) out(s string) {
	os.Stdout.WriteString(s)
}

func (ui *chatUI) dim(s string) string {
	if ui.tty {
		return "\x1b[2m" + s + "\x1b[0m"
	}
	return s
}

func (ui *chatUI) breakLine() {
	if ui.midLine {
		ui.out("\n")
		ui.midLine = false
	}
}

func (ui *chatUI) note(s string) {
	ui.mu.Lock()
	defer ui.mu.Unlock()
	ui.breakLine()
	ui.out(ui.dim("["+s+"]") + "\n")
}

func (ui *chatUI) prompt() {
	ui.out("\n> ")
	ui.out(strings.ReplaceAll(string(ui.buf), "\n", "\n  "))
}

func (ui *chatUI) startTurn(cancel context.CancelFunc) {
	ui.mu.Lock()
	defer ui.mu.Unlock()
	ui.working, ui.cancel, ui.thinking, ui.midLine = true, cancel, false, false
	ui.out("\n")
}

// endTurn returns prompts submitted while the turn ran, and shows the prompt again.
func (ui *chatUI) endTurn() []string {
	ui.mu.Lock()
	defer ui.mu.Unlock()
	ui.working, ui.cancel = false, nil
	ui.breakLine()
	queued := ui.queued
	ui.queued = nil
	if len(queued) == 0 {
		ui.prompt()
	}
	return queued
}

func (ui *chatUI) event(e agent.Event) {
	ui.mu.Lock()
	defer ui.mu.Unlock()
	switch e.Kind {
	case agent.EventDelta:
		if e.Delta.Reasoning != "" && !ui.thinking {
			ui.thinking = true
			ui.breakLine()
			ui.out(ui.dim("thinking…"))
			ui.midLine = true
		}
		if e.Delta.Text != "" {
			if ui.thinking {
				ui.thinking = false
				ui.breakLine()
			}
			ui.out(e.Delta.Text)
			ui.midLine = !strings.HasSuffix(e.Delta.Text, "\n")
		}
	case agent.EventToolStart:
		ui.thinking = false
		ui.breakLine()
		ui.out(ui.dim("· "+e.Tool+" "+summarize(e.Args)) + "\n")
	case agent.EventToolError:
		ui.out(ui.dim("  ("+e.Tool+" error)") + "\n")
	case agent.EventMetrics:
		ui.thinking = false
		ui.breakLine()
		tag := ""
		if e.Metrics.Kind == "compaction" {
			tag = "compaction · "
		}
		ui.out(ui.dim("["+tag+e.Metrics.Format()+"]") + "\n")
	case agent.EventCompactionStart:
		ui.breakLine()
		ui.out(ui.dim(fmt.Sprintf("[compacting at ~%dk tokens]", e.PromptTokens/1000)) + "\n")
	}
}

// read parses terminal input: bracketed pastes, Enter, backspace, ctrl+c, ctrl+d and a lone Esc (stop).
func (ui *chatUI) read() {
	defer close(ui.inputs)
	chunk := make([]byte, 4096)
	var pending []byte
	pasting := false
	var esc *time.Timer
	for {
		n, err := os.Stdin.Read(chunk)
		if esc != nil && !esc.Stop() {
			// The lone Esc already counted as a key.
			pending = pending[:0]
		}
		esc = nil
		if n > 0 {
			pending = append(pending, chunk[:n]...)
			pending, pasting = ui.feed(pending, pasting)
		}
		if !pasting && len(pending) == 1 && pending[0] == 0x1b {
			esc = time.AfterFunc(50*time.Millisecond, ui.stop)
		}
		if err != nil {
			if text := strings.TrimSpace(string(ui.buf)); text != "" && !ui.tty {
				ui.inputs <- text
			}
			return
		}
	}
}

const (
	pasteStart = "\x1b[200~"
	pasteEnd   = "\x1b[201~"
)

// feed consumes complete keys from data and returns what is left (an incomplete escape or UTF-8 sequence).
func (ui *chatUI) feed(data []byte, pasting bool) ([]byte, bool) {
	for len(data) > 0 {
		if pasting {
			end := bytes.Index(data, []byte(pasteEnd))
			if end < 0 {
				// Keep a possible partial end marker for the next read.
				keep := 0
				for k := len(pasteEnd) - 1; k > 0; k-- {
					if bytes.HasSuffix(data, []byte(pasteEnd[:k])) {
						keep = k
						break
					}
				}
				ui.insert(data[:len(data)-keep])
				return data[len(data)-keep:], true
			}
			ui.insert(data[:end])
			data, pasting = data[end+len(pasteEnd):], false
			continue
		}
		b := data[0]
		switch {
		case b == 0x1b:
			if bytes.HasPrefix(data, []byte(pasteStart)) {
				data, pasting = data[len(pasteStart):], true
				continue
			}
			if len(data) == 1 {
				// Esc alone, or the start of a sequence split across reads: read decides after a short wait.
				return data, false
			}
			if len(data) < len(pasteStart) && bytes.HasPrefix([]byte(pasteStart), data) {
				return data, false
			}
			// Another escape sequence (arrows, focus): skip it.
			i := 1
			if data[1] == '[' || data[1] == 'O' {
				i = 2
				for i < len(data) && (data[i] < 0x40 || data[i] > 0x7e) {
					i++
				}
				if i == len(data) {
					return data, false
				}
				i++
			}
			data = data[i:]
		case b == '\r' || b == '\n':
			ui.submit()
			data = data[1:]
		case b == 0x7f || b == 0x08:
			ui.backspace()
			data = data[1:]
		case b == 0x03:
			ui.interrupt()
			data = data[1:]
		case b == 0x04:
			ui.mu.Lock()
			empty := len(ui.buf) == 0 && !ui.working
			ui.mu.Unlock()
			if empty {
				ui.exit()
				return nil, false
			}
			data = data[1:]
		case b < 0x20 && b != '\t':
			data = data[1:]
		default:
			if !utf8.FullRune(data) {
				return data, false
			}
			_, size := utf8.DecodeRune(data)
			ui.insert(data[:size])
			data = data[size:]
		}
	}
	return nil, pasting
}

func (ui *chatUI) insert(text []byte) {
	if len(text) == 0 {
		return
	}
	text = bytes.ReplaceAll(text, []byte("\r\n"), []byte("\n"))
	text = bytes.ReplaceAll(text, []byte("\r"), []byte("\n"))
	ui.mu.Lock()
	defer ui.mu.Unlock()
	ui.buf = append(ui.buf, text...)
	if ui.tty && !ui.working {
		ui.out(strings.ReplaceAll(string(text), "\n", "\n  "))
	}
}

func (ui *chatUI) backspace() {
	ui.mu.Lock()
	defer ui.mu.Unlock()
	if len(ui.buf) == 0 {
		return
	}
	_, size := utf8.DecodeLastRune(ui.buf)
	last := ui.buf[len(ui.buf)-size:]
	ui.buf = ui.buf[:len(ui.buf)-size]
	if ui.tty && !ui.working {
		if string(last) == "\n" {
			// Redraw rather than move the cursor up a line.
			ui.out("\r\x1b[J")
			ui.prompt()
		} else {
			ui.out("\b \b")
		}
	}
}

func (ui *chatUI) submit() {
	ui.mu.Lock()
	text := strings.TrimSpace(string(ui.buf))
	ui.buf = nil
	working := ui.working
	if text != "" && working {
		ui.queued = append(ui.queued, text)
		ui.breakLine()
		ui.out(ui.dim("[queued for after this turn]") + "\n")
	}
	ui.mu.Unlock()
	if text == "" || working {
		return
	}
	if text == "/exit" || text == "/quit" {
		ui.exit()
		return
	}
	ui.inputs <- text
}

// stop interrupts a running turn (Esc).
func (ui *chatUI) stop() {
	ui.mu.Lock()
	defer ui.mu.Unlock()
	if ui.working && ui.cancel != nil {
		ui.cancel()
	}
}

// interrupt is ctrl+c: stop a running turn, else clear the line, else (pressed twice) exit.
func (ui *chatUI) interrupt() {
	ui.mu.Lock()
	defer ui.mu.Unlock()
	switch {
	case ui.working && ui.cancel != nil:
		ui.cancel()
	case len(ui.buf) > 0:
		ui.buf = nil
		ui.out("\r\x1b[J> ")
	case time.Since(ui.lastStop) < 2*time.Second:
		ui.exit()
	default:
		ui.lastStop = time.Now()
		ui.out(ui.dim("  (ctrl+c again to exit)"))
	}
}
