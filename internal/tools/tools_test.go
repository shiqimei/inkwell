package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCaps(t *testing.T) {
	text := "a\nb\nc\nd"
	if c := CapHead(text, Limits{MaxLines: 2, MaxBytes: 100}); c.Text != "a\nb" || !c.Truncated {
		t.Fatalf("head %+v", c)
	}
	if c := CapTail(text, Limits{MaxLines: 2, MaxBytes: 100}); c.Text != "c\nd" || c.TotalLines != 4 {
		t.Fatalf("tail %+v", c)
	}
	if c := CapTail(text, Limits{MaxLines: 10, MaxBytes: 4}); c.Text != "c\nd" {
		t.Fatalf("tail bytes %+v", c)
	}
}

func TestBashSpillsLongOutput(t *testing.T) {
	bash := Set(t.TempDir(), Limits{MaxLines: 5, MaxBytes: 1000})[1]
	out, err := bash.Run(context.Background(), "c1", json.RawMessage(`{"command":"seq 1 50; exit 3"}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(out, "50\n[exit 3]") || !strings.Contains(out, "showing last 5 of 50 lines") {
		t.Fatalf("output %q", out)
	}
	file := strings.TrimSuffix(strings.SplitN(strings.SplitN(out, "full output: ", 2)[1], "]", 2)[0], "")
	data, err := os.ReadFile(file)
	if err != nil || !strings.HasPrefix(string(data), "1\n2\n") {
		t.Fatalf("spill file %q: %v", file, err)
	}
}

func TestReadPages(t *testing.T) {
	dir := t.TempDir()
	var lines []string
	for i := 1; i <= 30; i++ {
		lines = append(lines, fmt.Sprint("line", i))
	}
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte(strings.Join(lines, "\n")), 0o644); err != nil {
		t.Fatal(err)
	}
	read := Set(dir, Limits{MaxLines: 10, MaxBytes: 1000})[0]
	out, err := read.Run(context.Background(), "c", json.RawMessage(`{"path":"f.txt","offset":5}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(out, "5\tline5") || !strings.HasSuffix(out, "[lines 5-14 of 30; continue with offset=15]") {
		t.Fatalf("read %q", out)
	}
	if _, err := read.Run(context.Background(), "c", json.RawMessage(`{"path":"f.txt","offset":99}`)); err == nil {
		t.Fatal("offset past the end should fail")
	}
}
