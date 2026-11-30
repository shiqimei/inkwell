// Package tools holds the model's tools: read and bash. Every byte a tool returns is prefilled once and then stays
// in the context, so on a local server (~500 tok/s prefill) a 50 KB dump costs ~25 s now and context space for the
// rest of the session. Results are capped; bash spills its full output to a file the model can page through.
package tools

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

	"github.com/shiqimei/inkwell/internal/llm"
)

// Limits caps one tool result.
type Limits struct {
	MaxLines int `json:"maxLines"`
	MaxBytes int `json:"maxBytes"`
}

// DefaultLimits is about 2k tokens, or ~4 s of prefill, per result at most.
var DefaultLimits = Limits{MaxLines: 200, MaxBytes: 8 * 1024}

// Capped is text cut to Limits.
type Capped struct {
	Text       string
	TotalLines int
	KeptLines  int
	Truncated  bool
}

// CapHead keeps the first lines of text within limits (for files, where the start orients the reader).
func CapHead(text string, limits Limits) Capped {
	lines := strings.Split(text, "\n")
	kept, bytes := 0, 0
	for _, line := range lines {
		size := len(line) + 1
		if kept >= limits.MaxLines || bytes+size > limits.MaxBytes {
			break
		}
		kept++
		bytes += size
	}
	return Capped{strings.Join(lines[:kept], "\n"), len(lines), kept, kept < len(lines)}
}

// CapTail keeps the last lines of text within limits (for command output, where errors and results come last).
func CapTail(text string, limits Limits) Capped {
	lines := strings.Split(text, "\n")
	kept, bytes := 0, 0
	for i := len(lines) - 1; i >= 0; i-- {
		size := len(lines[i]) + 1
		if kept >= limits.MaxLines || bytes+size > limits.MaxBytes {
			break
		}
		kept++
		bytes += size
	}
	return Capped{strings.Join(lines[len(lines)-kept:], "\n"), len(lines), kept, kept < len(lines)}
}

// Tool is one tool the model can call.
type Tool struct {
	Decl llm.Tool
	// Run executes the call. A returned error is shown to the model as the result text.
	Run func(ctx context.Context, callID string, args json.RawMessage) (string, error)
}

// Set returns the tools for a session in cwd: read and bash.
func Set(cwd string, limits Limits) []Tool {
	return []Tool{readTool(cwd, limits), bashTool(cwd, limits)}
}

func decl(name, description string, props map[string]any, required ...string) llm.Tool {
	return llm.Tool{Type: "function", Function: llm.ToolFunction{
		Name:        name,
		Description: description,
		Parameters:  map[string]any{"type": "object", "properties": props, "required": required},
	}}
}

func readTool(cwd string, limits Limits) Tool {
	return Tool{
		Decl: decl("read",
			fmt.Sprintf("Read a text file. Returns at most %d lines / %d bytes per call with line numbers; page with offset and limit. Prefer reading the part you need over whole files.", limits.MaxLines, limits.MaxBytes),
			map[string]any{
				"path":   map[string]any{"type": "string", "description": "File path, absolute or relative to the working directory"},
				"offset": map[string]any{"type": "integer", "minimum": 1, "description": "First line to read (1-based). Default 1"},
				"limit":  map[string]any{"type": "integer", "minimum": 1, "description": "Maximum lines to return"},
			}, "path"),
		Run: func(_ context.Context, _ string, raw json.RawMessage) (string, error) {
			var args struct {
				Path   string `json:"path"`
				Offset int    `json:"offset"`
				Limit  int    `json:"limit"`
			}
			if err := json.Unmarshal(raw, &args); err != nil {
				return "", fmt.Errorf("bad arguments: %w", err)
			}
			if args.Path == "" {
				return "", errors.New("path is required")
			}
			path := args.Path
			if !filepath.IsAbs(path) {
				path = filepath.Join(cwd, path)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return "", err
			}
			lines := strings.Split(string(data), "\n")
			start := max(args.Offset, 1) - 1
			if start >= len(lines) {
				return "", fmt.Errorf("offset %d is past the end of the file (%d lines)", args.Offset, len(lines))
			}
			limit := args.Limit
			if limit <= 0 {
				limit = limits.MaxLines
			}
			end := min(len(lines), start+limit)
			numbered := make([]string, 0, end-start)
			for i := start; i < end; i++ {
				numbered = append(numbered, fmt.Sprintf("%d\t%s", i+1, lines[i]))
			}
			capped := CapHead(strings.Join(numbered, "\n"), limits)
			text := capped.Text
			if last := start + capped.KeptLines; last < len(lines) {
				text += fmt.Sprintf("\n[lines %d-%d of %d; continue with offset=%d]", start+1, last, len(lines), last+1)
			}
			return text, nil
		},
	}
}

func bashTool(cwd string, limits Limits) Tool {
	spillDir := ""
	return Tool{
		Decl: decl("bash",
			fmt.Sprintf("Run a shell command. Returns the exit code and the last %d lines / %d bytes of combined stdout+stderr; longer output is saved to a file you can read. Filter noisy commands (grep, head, tail, jq).", limits.MaxLines, limits.MaxBytes),
			map[string]any{
				"command": map[string]any{"type": "string", "description": "Shell command, run with bash -c in the working directory"},
				"timeout": map[string]any{"type": "integer", "minimum": 1, "description": "Timeout in seconds. Default 300"},
			}, "command"),
		Run: func(ctx context.Context, callID string, raw json.RawMessage) (string, error) {
			var args struct {
				Command string `json:"command"`
				Timeout int    `json:"timeout"`
			}
			if err := json.Unmarshal(raw, &args); err != nil {
				return "", fmt.Errorf("bad arguments: %w", err)
			}
			if args.Command == "" {
				return "", errors.New("command is required")
			}
			timeout := time.Duration(args.Timeout) * time.Second
			if timeout <= 0 {
				timeout = 300 * time.Second
			}
			output, code := RunShell(ctx, cwd, args.Command, timeout)
			capped := CapTail(output, limits)
			text := capped.Text
			if capped.Truncated {
				if spillDir == "" {
					dir, err := os.MkdirTemp("", "inkwell-")
					if err != nil {
						return "", err
					}
					spillDir = dir
				}
				file := filepath.Join(spillDir, sanitize(callID)+".log")
				if err := os.WriteFile(file, []byte(output), 0o600); err != nil {
					return "", err
				}
				text = fmt.Sprintf("[showing last %d of %d lines; full output: %s]\n%s", capped.KeptLines, capped.TotalLines, file, text)
			}
			return fmt.Sprintf("%s\n[exit %s]", text, code), nil
		},
	}
}

// RunShell runs command with bash -c in dir and returns its combined output (trailing whitespace trimmed) and exit
// status as text: a number, or "timeout"/"killed".
func RunShell(ctx context.Context, dir, command string, timeout time.Duration) (string, string) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", command)
	cmd.Dir = dir
	cmd.WaitDelay = 5 * time.Second
	out, err := cmd.CombinedOutput()
	text := strings.TrimRight(string(out), " \t\r\n")
	if err == nil {
		return text, "0"
	}
	if ctx.Err() == context.DeadlineExceeded {
		return text, "timeout"
	}
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		if code := exitErr.ExitCode(); code >= 0 {
			return text, fmt.Sprint(code)
		}
		return text, "killed"
	}
	return strings.TrimSpace(text + "\n" + err.Error()), "error"
}

func sanitize(id string) string {
	return strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == '.' {
			return '_'
		}
		return r
	}, id)
}
