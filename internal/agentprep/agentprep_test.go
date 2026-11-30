package agentprep

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestTrustClaudeKeepsTheRest(t *testing.T) {
	dir := t.TempDir()
	profile := filepath.Join(dir, ".claude.json")
	work := filepath.Join(dir, "work")
	if err := os.MkdirAll(work, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "link")
	if err := os.Symlink(work, link); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(profile, []byte(`{"userID":"x","projects":{"/other":{"allowedTools":["Bash"]}}}`), 0o640); err != nil {
		t.Fatal(err)
	}
	if err := TrustClaude(profile, link); err != nil {
		t.Fatal(err)
	}
	var got struct {
		UserID   string                    `json:"userID"`
		Projects map[string]map[string]any `json:"projects"`
	}
	data, _ := os.ReadFile(profile)
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	real, _ := filepath.EvalSymlinks(work)
	if got.UserID != "x" || got.Projects["/other"]["allowedTools"] == nil || got.Projects[link]["hasTrustDialogAccepted"] != true || got.Projects[real]["hasTrustDialogAccepted"] != true {
		t.Fatalf("profile = %s", data)
	}
	if st, _ := os.Stat(profile); st.Mode().Perm() != 0o640 {
		t.Fatalf("mode = %v", st.Mode())
	}
	if err := os.WriteFile(profile, []byte(`{broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := TrustClaude(profile, work); err == nil {
		t.Fatal("rewrote a profile it couldn't parse")
	}
}

func TestIsClaude(t *testing.T) {
	if !IsClaude([]string{"env", "IS_SANDBOX=1", "/usr/local/bin/claude", "--permission-mode", "bypassPermissions"}) || IsClaude([]string{"codex"}) {
		t.Fatal("IsClaude")
	}
}
