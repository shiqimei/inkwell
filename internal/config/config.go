// Package config resolves inkwell's settings: where the local model server is, the token budgets that follow from its
// measured speed, and the desk (one project's charter, sources and state).
package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/shiqimei/inkwell/internal/tools"
)

// Model is how to reach the local model and how much of it to use.
type Model struct {
	// BaseURL is an OpenAI-compatible base URL ending in /v1.
	BaseURL    string `json:"baseUrl"`
	Model      string `json:"model"`
	APIKey     string `json:"apiKey,omitempty"`
	APIKeyFile string `json:"apiKeyFile,omitempty"`
	// CompactAt compacts before a request whose prompt would exceed this many tokens. Below the window on purpose:
	// on an M4 Pro 64 GB with Inkling 2 Mini, tg falls from ~50 tok/s at 32k to ~40 at a warm 128k.
	CompactAt int `json:"compactAt"`
	// MaxOutputTokens caps one response, thinking included.
	MaxOutputTokens int `json:"maxOutputTokens"`
	// Thinking is the reasoning effort (off, minimal, low, medium, high), fixed for a session. Inkling's chat
	// template writes it right after the system prompt, so changing it would invalidate almost the whole prefix cache.
	Thinking   string       `json:"thinking"`
	ToolOutput tools.Limits `json:"toolOutput"`
	// MaxTurns caps model requests per prompt, so a confused model cannot loop forever.
	MaxTurns int `json:"maxTurns"`
}

// DefaultModel is oMLX serving Inkling 2 Mini on the local machine.
var DefaultModel = Model{
	BaseURL:         "http://127.0.0.1:8000/v1",
	Model:           "Inkling-2-Mini-oQ4e-mtp",
	CompactAt:       98304,
	MaxOutputTokens: 16384,
	Thinking:        "medium",
	ToolOutput:      tools.DefaultLimits,
	MaxTurns:        100,
}

// Home is inkwell's global directory (~/.inkwell, or $INKWELL_HOME): config.json and metrics.jsonl.
func Home() string {
	if h := os.Getenv("INKWELL_HOME"); h != "" {
		return h
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".inkwell"
	}
	return filepath.Join(home, ".inkwell")
}

// LoadModel reads defaults, then ~/.inkwell/config.json, then INKWELL_* environment variables. The API key comes
// from INKWELL_API_KEY, apiKey, or the file named by apiKeyFile (default ~/.omlx/api-key).
func LoadModel() (Model, error) {
	m := DefaultModel
	if err := readJSON(filepath.Join(Home(), "config.json"), &m); err != nil {
		return m, err
	}
	if v := os.Getenv("INKWELL_BASE_URL"); v != "" {
		m.BaseURL = v
	}
	if v := os.Getenv("INKWELL_MODEL"); v != "" {
		m.Model = v
	}
	if v := os.Getenv("INKWELL_THINKING"); v != "" {
		m.Thinking = v
	}
	if v := os.Getenv("INKWELL_COMPACT_AT"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			return m, fmt.Errorf("INKWELL_COMPACT_AT: %w", err)
		}
		m.CompactAt = n
	}
	if v := os.Getenv("INKWELL_API_KEY"); v != "" {
		m.APIKey = v
	}
	if m.APIKey == "" {
		file := m.APIKeyFile
		if file == "" {
			home, _ := os.UserHomeDir()
			file = filepath.Join(home, ".omlx", "api-key")
		}
		if data, err := os.ReadFile(file); err == nil {
			m.APIKey = strings.TrimSpace(string(data))
		}
	}
	switch m.Thinking {
	case "off", "minimal", "low", "medium", "high":
	default:
		return m, fmt.Errorf("thinking must be off, minimal, low, medium or high, not %q", m.Thinking)
	}
	return m, nil
}

// Source is one place demand comes from: a shell command that prints one event per line.
type Source struct {
	Name    string `json:"name"`
	Command string `json:"command"`
	// TimeoutSeconds bounds the command. Default 120.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
	// MaxNew caps how many new events of this source go into one pass; the rest wait for the next. Default 50.
	MaxNew int `json:"maxNew,omitempty"`
}

// Desk is one project's demand-sensing setup, read from inkwell.json in the desk directory.
type Desk struct {
	// Dir holds inkwell.json, CHARTER.md and the .inkwell/ state directory.
	Dir     string   `json:"-"`
	Sources []Source `json:"sources"`
	// Submit, if set, is a shell command run once per new proposal with the proposal's markdown on stdin and
	// INKWELL_PROPOSAL_ID, INKWELL_PROPOSAL_TITLE and INKWELL_PROPOSAL_FILE in the environment. Use it to file the
	// proposal somewhere people pick from (a queue, an issue tracker).
	Submit string `json:"submit,omitempty"`
	// Every is how often watch runs a pass, as a Go duration ("30m"). Default 30m.
	Every string `json:"every,omitempty"`
	// Workdir is where the model's bash and read run, relative to Dir. Default Dir.
	Workdir string `json:"workdir,omitempty"`
}

// DeskFile is the desk's config file name.
const DeskFile = "inkwell.json"

// CharterFile is the desk's charter: who this is for, what matters, what we won't do.
const CharterFile = "CHARTER.md"

// LoadDesk reads the desk in dir.
func LoadDesk(dir string) (Desk, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return Desk{}, err
	}
	d := Desk{Dir: abs}
	path := filepath.Join(abs, DeskFile)
	if _, err := os.Stat(path); err != nil {
		return d, fmt.Errorf("no %s in %s (run inkwell init)", DeskFile, abs)
	}
	if err := readJSON(path, &d); err != nil {
		return d, err
	}
	if len(d.Sources) == 0 {
		return d, fmt.Errorf("%s: no sources", path)
	}
	seen := map[string]bool{}
	for i, s := range d.Sources {
		if s.Name == "" || s.Command == "" {
			return d, fmt.Errorf("%s: source %d needs a name and a command", path, i+1)
		}
		if strings.ContainsAny(s.Name, "/\\ ") {
			return d, fmt.Errorf("%s: source name %q must not contain spaces or slashes", path, s.Name)
		}
		if seen[s.Name] {
			return d, fmt.Errorf("%s: two sources are named %q", path, s.Name)
		}
		seen[s.Name] = true
	}
	return d, nil
}

// StateDir is where the desk keeps its session, seen events, proposals and feedback.
func (d Desk) StateDir() string { return filepath.Join(d.Dir, ".inkwell") }

// WorkPath is the directory the model's tools run in.
func (d Desk) WorkPath() string {
	if d.Workdir == "" {
		return d.Dir
	}
	if filepath.IsAbs(d.Workdir) {
		return d.Workdir
	}
	return filepath.Join(d.Dir, d.Workdir)
}

// Charter reads CHARTER.md.
func (d Desk) Charter() (string, error) {
	data, err := os.ReadFile(filepath.Join(d.Dir, CharterFile))
	if errors.Is(err, os.ErrNotExist) {
		return "", fmt.Errorf("no %s in %s (run inkwell init)", CharterFile, d.Dir)
	}
	return strings.TrimSpace(string(data)), err
}

func readJSON(path string, into any) error {
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, into); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}
