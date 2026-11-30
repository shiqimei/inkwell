package knowledge

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWriteValidatesAndIndexes(t *testing.T) {
	dir := t.TempDir()
	b := New(filepath.Join(dir, "knowledge"), filepath.Join(dir, "state.jsonl"))
	bad := Entry{ID: "Taste One", Title: "x"}
	if err := b.Write(bad, "inkwell"); err == nil || !strings.Contains(err.Error(), "type is required") || !strings.Contains(err.Error(), "lowercase") {
		t.Fatalf("bad entry: %v", err)
	}
	big := Entry{ID: "big", Type: TypeFact, Title: "t", Description: "d", Body: strings.Repeat("x", MaxBody+1)}
	if err := b.Write(big, "inkwell"); err == nil || !strings.Contains(err.Error(), "split") {
		t.Fatalf("big entry: %v", err)
	}
	e := Entry{ID: "taste/no-nits", Type: TypeTaste, Title: "No one-person UI nits", Description: "Rejected twice: a: b", Tags: []string{"ui"}, Sources: []string{"P-0003"}, Body: "Don't propose them."}
	if err := b.Write(e, "inkwell"); err != nil {
		t.Fatal(err)
	}
	got, ok := b.Get("taste/no-nits")
	if !ok || got.Description != "Rejected twice: a: b" || got.Sources[0] != "P-0003" || got.Body != "Don't propose them." || got.Updated == "" {
		t.Fatalf("round trip = %+v", got)
	}
	index, _ := os.ReadFile(filepath.Join(b.Dir, "INDEX.md"))
	if !strings.Contains(string(index), "[No one-person UI nits](taste/no-nits.md) (Taste)") {
		t.Fatalf("index = %s", index)
	}
	e.Status = "deprecated"
	if err := b.Write(e, "inkwell"); err != nil {
		t.Fatal(err)
	}
	index, _ = os.ReadFile(filepath.Join(b.Dir, "INDEX.md"))
	if !strings.Contains(string(index), "## Deprecated") {
		t.Fatalf("index = %s", index)
	}
}

func TestCharterIsTheOwners(t *testing.T) {
	dir := t.TempDir()
	b := New(dir, filepath.Join(dir, ".state"))
	if err := os.WriteFile(filepath.Join(dir, "charter.md"), []byte("---\ntype: Charter\ntitle: Charter\ndescription: d\n---\nFor devs."), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := b.Write(Entry{ID: "charter", Type: TypeFact, Title: "t", Description: "d"}, "inkwell"); err == nil {
		t.Fatal("agent overwrote the charter")
	}
	if err := b.Write(Entry{ID: "other", Type: TypeCharter, Title: "t", Description: "d"}, "inkwell"); err == nil {
		t.Fatal("agent wrote a charter")
	}
}

func TestOwnerEdits(t *testing.T) {
	dir := t.TempDir()
	b := New(dir, filepath.Join(dir, ".state"))
	if err := b.Write(Entry{ID: "fact", Type: TypeFact, Title: "t", Description: "d", Body: "one"}, "inkwell"); err != nil {
		t.Fatal(err)
	}
	if edits, _ := b.OwnerEdits(); len(edits) != 0 {
		t.Fatalf("edits right after writing: %v", edits)
	}
	if err := os.WriteFile(filepath.Join(dir, "fact.md"), []byte("---\ntype: Fact\ntitle: t\ndescription: d\n---\ntwo"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "new.md"), []byte("# Owner note\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	edits, err := b.OwnerEdits()
	if err != nil || len(edits) != 2 || edits[0].ID != "fact" || edits[0].Body != "two" || edits[1].ID != "new" {
		t.Fatalf("edits = %+v %v", edits, err)
	}
	if err := b.MarkSeen([]string{"fact", "new"}); err != nil {
		t.Fatal(err)
	}
	if edits, _ := b.OwnerEdits(); len(edits) != 0 {
		t.Fatalf("edits after MarkSeen: %v", edits)
	}
}

func TestParseLenient(t *testing.T) {
	e := Parse("x", []byte("---\ntype: Playbook   # comment\ntags: [a, \"b c\"]\n---\n\nbody\n"))
	if e.Type != "Playbook" || len(e.Tags) != 2 || e.Tags[1] != "b c" || e.Body != "body" {
		t.Fatalf("parse = %+v", e)
	}
	if e := Parse("y", []byte("no front matter")); e.Body != "no front matter" {
		t.Fatalf("parse = %+v", e)
	}
}
