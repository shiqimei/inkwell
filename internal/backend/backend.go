// Package backend starts agent runs and reports on them. inkwell never talks to a model itself: accepted work runs
// as a coding agent CLI (Claude Code, Codex, ...) in a terminal that herdr-core (hc) keeps alive, so the owner can
// attach to any run and take over.
package backend

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"
)

// Spec is one run to start.
type Spec struct {
	// Name is unique among live terminals: 1-32 of a-z 0-9 - _.
	Name    string
	Workdir string
	// Argv is the agent command, with the task as its last argument.
	Argv   []string
	Labels map[string]string
}

// Terminal is what the backend knows about one run's terminal.
type Terminal struct {
	Address string `json:"address"`
	Name    string `json:"name"`
	Agent   string `json:"agent"`
	// State is "live" or "finished".
	State string `json:"state"`
	// Status is the agent's own report: "working", "idle", "done", "blocked", "error". Empty for plain programs.
	Status   string `json:"status"`
	Turn     int    `json:"turn"`
	ExitCode *int   `json:"exit_code"`
	Reason   string `json:"reason"`
}

// Backend runs agents.
type Backend interface {
	Start(ctx context.Context, s Spec) (Terminal, error)
	// List returns the terminals carrying all of labels, finished ones included.
	List(ctx context.Context, labels map[string]string) ([]Terminal, error)
	// Screen returns the last lines of a terminal's screen and history.
	Screen(ctx context.Context, address string, lines int) (string, error)
	// Attach hands the caller's terminal to the run until the owner detaches.
	Attach(address string) error
}

// HC drives herdr-core through its CLI.
type HC struct {
	Bin string
}

// NewHC finds hc on PATH (or INKWELL_HC).
func NewHC() HC {
	if bin := os.Getenv("INKWELL_HC"); bin != "" {
		return HC{Bin: bin}
	}
	return HC{Bin: "hc"}
}

func (h HC) run(ctx context.Context, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, h.Bin, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = strings.TrimSpace(string(out))
		}
		return nil, fmt.Errorf("hc %s: %v: %s", args[0], err, msg)
	}
	return out, nil
}

func labelArgs(labels map[string]string) []string {
	var args []string
	for k, v := range labels {
		args = append(args, "--label", k+"="+v)
	}
	return args
}

// Start runs the agent in a new background terminal. --no-parent keeps it independent of whatever terminal inkwell
// itself runs in: closing the TUI must not end the work.
func (h HC) Start(ctx context.Context, s Spec) (Terminal, error) {
	if len(s.Argv) == 0 {
		return Terminal{}, fmt.Errorf("empty agent command")
	}
	args := []string{"run", "--bg", "--json", "--no-parent", "--outlive-parent", "--name", s.Name, "--cwd", s.Workdir}
	args = append(args, labelArgs(s.Labels)...)
	args = append(args, "--")
	args = append(args, s.Argv...)
	out, err := h.run(ctx, args...)
	if err != nil {
		return Terminal{}, err
	}
	var t Terminal
	if err := json.Unmarshal(bytes.TrimSpace(out), &t); err != nil {
		return Terminal{}, fmt.Errorf("hc run: unexpected output %q: %w", out, err)
	}
	if t.Address == "" {
		return Terminal{}, fmt.Errorf("hc run: no address in %q", out)
	}
	return t, nil
}

// List asks hc for the desk's terminals.
func (h HC) List(ctx context.Context, labels map[string]string) ([]Terminal, error) {
	args := append([]string{"ls", "--all", "--json"}, labelArgs(labels)...)
	out, err := h.run(ctx, args...)
	if err != nil {
		return nil, err
	}
	var res struct {
		Terminals []Terminal `json:"terminals"`
	}
	if err := json.Unmarshal(out, &res); err != nil {
		return nil, fmt.Errorf("hc ls: %w", err)
	}
	return res.Terminals, nil
}

// Screen reads a terminal's last lines as plain text.
func (h HC) Screen(ctx context.Context, address string, lines int) (string, error) {
	out, err := h.run(ctx, "read", address, "--lines", fmt.Sprint(lines))
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// Attach runs hc attach in the foreground with the caller's stdio. ctrl+\ detaches.
func (h HC) Attach(address string) error {
	cmd := exec.Command(h.Bin, "attach", address)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

// Stopper can end and remove terminals; the engine uses it to stop watchers.
type Stopper interface {
	Kill(ctx context.Context, address string) error
	Remove(ctx context.Context, address string) error
}

// Kill ends the terminal's program.
func (h HC) Kill(ctx context.Context, address string) error {
	_, err := h.run(ctx, "kill", address)
	return err
}

// Remove deletes a finished terminal.
func (h HC) Remove(ctx context.Context, address string) error {
	_, err := h.run(ctx, "rm", address)
	return err
}
