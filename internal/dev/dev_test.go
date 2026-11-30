package dev

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func write(t *testing.T, path, data string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}
}

// tree makes a tiny module that looks like inkwell: go.mod with the module path and a cmd/inkwell main.
func tree(t *testing.T) string {
	t.Helper()
	src := t.TempDir()
	write(t, filepath.Join(src, "go.mod"), "module github.com/shiqimei/inkwell\n\ngo 1.22\n")
	write(t, filepath.Join(src, "cmd", "inkwell", "main.go"), "package main\n\nfunc main() {}\n")
	return src
}

func TestFindSource(t *testing.T) {
	src := tree(t)
	got, err := FindSource(filepath.Join(src, "cmd", "inkwell"))
	if err != nil || got != src {
		t.Fatalf("FindSource = %q %v", got, err)
	}
	if _, err := FindSource(t.TempDir()); err == nil {
		t.Fatal("found a source outside the module")
	}
}

func TestFingerprintSeesCodeOnly(t *testing.T) {
	src := tree(t)
	fp := Fingerprint(src)
	write(t, filepath.Join(src, ".inkwell", "events.jsonl"), "{}\n")
	write(t, filepath.Join(src, "README.md"), "docs")
	write(t, filepath.Join(src, "cmd", "inkwell", "main_test.go"), "package main\n")
	write(t, filepath.Join(src, "watchers", "x", "watch.go"), "package x\n")
	if got := Fingerprint(src); got != fp {
		t.Fatal("state, docs, tests or watcher code changed the fingerprint")
	}
	write(t, filepath.Join(src, "internal", "x", "x.go"), "package x\n")
	if Fingerprint(src) == fp {
		t.Fatal("a new .go file did not change the fingerprint")
	}
}

func TestWaitForChangeWaitsForQuiet(t *testing.T) {
	src := tree(t)
	fp := Fingerprint(src)
	go func() {
		time.Sleep(300 * time.Millisecond)
		write(t, filepath.Join(src, "a.go"), "package main\n")
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	got, err := WaitForChange(ctx, src, fp)
	if err != nil || got == fp || got != Fingerprint(src) {
		t.Fatalf("WaitForChange = %q %v", got, err)
	}
}

func TestBuild(t *testing.T) {
	if _, err := Go(); err != nil {
		t.Skip(err)
	}
	src := tree(t)
	out := filepath.Join(src, ".inkwell", "dev", "inkwell")
	if err := Build(context.Background(), src, out); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(src, "cmd", "inkwell", "main.go"), "package main\n\nfunc main() { undefined() }\n")
	err := Build(context.Background(), src, out)
	if err == nil || !strings.Contains(err.Error(), "undefined") {
		t.Fatalf("broken build: %v", err)
	}
	if _, err := os.Stat(out); err != nil {
		t.Fatal("a failed build removed the working binary")
	}
}

func TestRunRefusesASecondCopy(t *testing.T) {
	src := tree(t)
	dir := filepath.Join(src, ".inkwell", "dev")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(dir, "lock.pid"), []byte("4242"), 0o644)
	if err := Run(src, nil); err == nil || !strings.Contains(err.Error(), "already running") || !strings.Contains(err.Error(), "4242") {
		t.Fatalf("second copy: %v", err)
	}
}
