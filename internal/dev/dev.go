// Package dev is inkwell's development mode: inkwell runs on its own source and reloads itself when the source
// changes, whether the owner or an agent run changed it.
//
// Two processes share the work. The parent (inkwell dev) builds the binary and runs the TUI as its child; it never
// changes, so a panic in new code can't end the session: the parent waits for the next change and starts again. The
// child watches the source; on a change it test-builds, keeps running and shows the error if the build fails, and
// otherwise exits with ExitReload so the parent swaps the new binary in. Nothing is lost on a reload: desk state is in
// files, and runs and watchers live in hc terminals.
package dev

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"
)

// ExitReload is the child's exit code for "a new binary is built; start it".
const ExitReload = 75

// Env names passed from the parent to the child.
const (
	EnvSrc  = "INKWELL_DEV_SRC"  // the source tree to watch
	EnvNext = "INKWELL_DEV_NEXT" // where the child puts a binary it built
)

const module = "module github.com/shiqimei/inkwell"

// FindSource walks up from dir to the inkwell module's root.
func FindSource(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
		if err == nil && strings.HasPrefix(strings.TrimSpace(string(data)), module) {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("not inside the inkwell source (no go.mod for github.com/shiqimei/inkwell above here)")
		}
		dir = parent
	}
}

// Go finds the go command: INKWELL_GO, PATH, then the usual install places.
func Go() (string, error) {
	if g := os.Getenv("INKWELL_GO"); g != "" {
		return g, nil
	}
	if g, err := exec.LookPath("go"); err == nil {
		return g, nil
	}
	for _, g := range []string{"/opt/homebrew/bin/go", "/usr/local/go/bin/go", "/usr/local/bin/go"} {
		if _, err := os.Stat(g); err == nil {
			return g, nil
		}
	}
	return "", errors.New("go not found: install Go or set INKWELL_GO")
}

// Build compiles cmd/inkwell from src into out. On failure the error holds the compiler's output.
func Build(ctx context.Context, src, out string) error {
	g, err := Go()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	// Its own temp name: two builds at once must not swap halves of each other's binary.
	tmp := fmt.Sprintf("%s.tmp-%d-%d", out, os.Getpid(), time.Now().UnixNano())
	cmd := exec.CommandContext(ctx, g, "build", "-o", tmp, "./cmd/inkwell")
	cmd.Dir = src
	var buf bytes.Buffer
	cmd.Stdout, cmd.Stderr = &buf, &buf
	if err := cmd.Run(); err != nil {
		os.Remove(tmp)
		msg := strings.TrimSpace(buf.String())
		if msg == "" {
			msg = err.Error()
		}
		return errors.New(msg)
	}
	return os.Rename(tmp, out)
}

// Fingerprint summarizes the Go source under src: every .go file, go.mod and go.sum, with size and modification
// time. Hidden directories (.git, .inkwell) and testdata are skipped; test files are skipped too, since they don't
// change the binary.
func Fingerprint(src string) string {
	var lines []string
	_ = filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		name := d.Name()
		if d.IsDir() {
			if p != src && (strings.HasPrefix(name, ".") || name == "testdata" || name == "watchers") {
				return filepath.SkipDir
			}
			return nil
		}
		if !(strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go")) && name != "go.mod" && name != "go.sum" {
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return nil
		}
		lines = append(lines, fmt.Sprintf("%s %d %d", p, info.Size(), info.ModTime().UnixNano()))
		return nil
	})
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:12])
}

// WaitForChange blocks until the source's fingerprint differs from from and has held still for a moment (an editor
// or an agent often writes several files in a row). It returns the new fingerprint.
func WaitForChange(ctx context.Context, src, from string) (string, error) {
	tick := time.NewTicker(700 * time.Millisecond)
	defer tick.Stop()
	seen, stable := from, 0
	for {
		select {
		case <-ctx.Done():
			return from, ctx.Err()
		case <-tick.C:
		}
		fp := Fingerprint(src)
		switch {
		case fp == from:
			seen, stable = from, 0
		case fp == seen:
			stable++
			if stable >= 1 {
				return fp, nil
			}
		default:
			seen, stable = fp, 0
		}
	}
}

// Run is the parent: build, run the TUI, and start it again whenever it asks for a reload or crashes and the source
// changes. args are passed to the child (for example -d <desk>).
func Run(src string, args []string) error {
	dir := filepath.Join(src, ".inkwell", "dev")
	bin := filepath.Join(dir, "inkwell")
	next := filepath.Join(dir, "inkwell.next")
	// One inkwell dev per checkout: a second one would share these files, and one of the two would miss reloads.
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		owner, _ := os.ReadFile(filepath.Join(dir, "lock.pid"))
		return fmt.Errorf("inkwell dev is already running in %s (pid %s); use that one, or quit it first", src, strings.TrimSpace(string(owner)))
	}
	_ = os.WriteFile(filepath.Join(dir, "lock.pid"), []byte(fmt.Sprint(os.Getpid())), 0o644)
	ctx := context.Background()

	fmt.Fprintf(os.Stderr, "inkwell dev: building %s\n", src)
	fp := Fingerprint(src)
	for {
		err := Build(ctx, src, bin)
		if err == nil {
			break
		}
		fmt.Fprintf(os.Stderr, "\ninkwell dev: build failed:\n%s\n\nWaiting for a change to the source…\n", err)
		if fp, err = WaitForChange(ctx, src, fp); err != nil {
			return err
		}
	}
	for {
		fp = Fingerprint(src)
		cmd := exec.Command(bin, args...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		cmd.Env = append(os.Environ(), EnvSrc+"="+src, EnvNext+"="+next)
		// While the child owns the terminal, ctrl+c is its key, not a reason for the parent to die.
		signal.Ignore(syscall.SIGINT)
		err := cmd.Run()
		signal.Reset(syscall.SIGINT)
		code := 0
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			code = exit.ExitCode()
		} else if err != nil {
			return err
		}
		switch code {
		case 0:
			return nil
		case ExitReload:
			if _, err := os.Stat(next); err == nil {
				if err := os.Rename(next, bin); err != nil {
					return err
				}
			}
			continue
		}
		fmt.Fprintf(os.Stderr, "\ninkwell dev: inkwell exited with code %d. Fix it and save; it restarts on the next change (ctrl+c stops).\n", code)
		for {
			if fp, err = WaitForChange(ctx, src, fp); err != nil {
				return err
			}
			if err := Build(ctx, src, bin); err != nil {
				fmt.Fprintf(os.Stderr, "\ninkwell dev: build failed:\n%s\n", err)
				continue
			}
			break
		}
	}
}
