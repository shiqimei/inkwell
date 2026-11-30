// Package agentprep gets an agent's working folder ready before inkwell starts it, so an unattended run doesn't
// stop at a question nobody is there to answer. Claude Code asks "Quick safety check: do you trust this folder?"
// the first time it runs in a folder; inkwell runs it in folders the owner set up (the desk's workdir), so it records
// the folder as trusted first, as Fennec does for its own launches.
package agentprep

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
)

var mu sync.Mutex

// IsClaude reports whether argv starts Claude Code, possibly behind env and VAR=value.
func IsClaude(argv []string) bool {
	for _, a := range argv {
		if filepath.Base(a) == "claude" {
			return true
		}
	}
	return false
}

// ClaudeProfile is the global config Claude Code reads: $CLAUDE_CONFIG_DIR/.claude.json, else ~/.claude.json.
func ClaudeProfile() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if dir := os.Getenv("CLAUDE_CONFIG_DIR"); dir != "" && filepath.Clean(dir) != filepath.Join(home, ".claude") {
		return filepath.Join(dir, ".claude.json"), nil
	}
	return filepath.Join(home, ".claude.json"), nil
}

// TrustClaude records in profile that Claude Code may work in dirs without its trust prompt. Each folder is recorded
// as written and with links followed, since Claude Code keys projects by its real working directory. Every other key
// is kept; a file that can't be parsed (Claude Code may be mid-write) is left alone and reported.
func TrustClaude(profile string, dirs ...string) error {
	mu.Lock()
	defer mu.Unlock()
	top := map[string]json.RawMessage{}
	b, err := os.ReadFile(profile)
	switch {
	case os.IsNotExist(err):
	case err != nil:
		return err
	default:
		if err := json.Unmarshal(b, &top); err != nil || top == nil {
			return fmt.Errorf("%s can't be read: %v", profile, err)
		}
	}
	projects := map[string]json.RawMessage{}
	if raw, ok := top["projects"]; ok && !bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		if err := json.Unmarshal(raw, &projects); err != nil {
			return fmt.Errorf("%s has projects that aren't an object", profile)
		}
	}
	changed := false
	for _, dir := range dirs {
		if dir == "" {
			continue
		}
		keys := []string{filepath.Clean(dir)}
		if real, err := filepath.EvalSymlinks(dir); err == nil && filepath.Clean(real) != keys[0] {
			keys = append(keys, filepath.Clean(real))
		}
		for _, key := range keys {
			entry := map[string]json.RawMessage{}
			if raw, ok := projects[key]; ok {
				if json.Unmarshal(raw, &entry) != nil || entry == nil {
					entry = map[string]json.RawMessage{}
				}
			}
			var trusted bool
			if json.Unmarshal(entry["hasTrustDialogAccepted"], &trusted) == nil && trusted {
				continue
			}
			entry["hasTrustDialogAccepted"] = json.RawMessage("true")
			raw, err := json.Marshal(entry)
			if err != nil {
				return err
			}
			projects[key] = raw
			changed = true
		}
	}
	if !changed {
		return nil
	}
	raw, err := json.Marshal(projects)
	if err != nil {
		return err
	}
	top["projects"] = raw
	out, err := json.Marshal(top)
	if err != nil {
		return err
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, out, "", "  "); err != nil {
		return err
	}
	pretty.WriteByte('\n')
	return write(profile, pretty.Bytes())
}

// write replaces path atomically, keeping its permissions.
func write(path string, data []byte) error {
	mode := os.FileMode(0o600)
	if info, err := os.Stat(path); err == nil {
		mode = info.Mode().Perm()
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	f, err := os.CreateTemp(filepath.Dir(path), ".claude.json-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
