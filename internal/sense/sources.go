// Package sense turns events from a desk's sources into demand proposals: it gathers what is new since the last
// pass, asks the model to tell demand from noise, and files what survives as proposals with their signal attached.
package sense

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/shiqimei/inkwell/internal/config"
	"github.com/shiqimei/inkwell/internal/tools"
)

// Batch is what one source produced in a pass.
type Batch struct {
	Source string
	// New holds events not seen in earlier passes, at most the source's MaxNew.
	New []string
	// Waiting counts new events held back for the next pass by MaxNew.
	Waiting int
	// Failed is set when the command failed: its exit status and the tail of its output.
	Failed string
}

// maxEventBytes cuts a single long event line; the model can fetch the rest itself.
const maxEventBytes = 600

// Gather runs every source and returns the events that are new since the last committed pass. A source prints one
// event per line; an event is "seen" once a pass that showed it has finished, so output that repeats (a list of open
// issues) only reaches the model when a line changes.
func Gather(ctx context.Context, desk config.Desk) []Batch {
	batches := make([]Batch, 0, len(desk.Sources))
	for _, src := range desk.Sources {
		timeout := time.Duration(src.TimeoutSeconds) * time.Second
		if timeout <= 0 {
			timeout = 120 * time.Second
		}
		out, code := tools.RunShell(ctx, desk.Dir, src.Command, timeout)
		b := Batch{Source: src.Name}
		if code != "0" {
			b.Failed = fmt.Sprintf("exit %s: %s", code, tools.CapTail(out, tools.Limits{MaxLines: 5, MaxBytes: 500}).Text)
			batches = append(batches, b)
			continue
		}
		seen := loadSeen(desk, src.Name)
		limit := src.MaxNew
		if limit <= 0 {
			limit = 50
		}
		dup := map[string]bool{}
		for _, line := range strings.Split(out, "\n") {
			line = strings.TrimSpace(line)
			key := eventKey(line)
			if line == "" || seen[key] || dup[key] {
				continue
			}
			dup[key] = true
			if len(b.New) >= limit {
				b.Waiting++
				continue
			}
			if len(line) > maxEventBytes {
				line = strings.ToValidUTF8(line[:maxEventBytes], "") + " […]"
			}
			b.New = append(b.New, line)
		}
		batches = append(batches, b)
	}
	return batches
}

// Commit marks the events in batches as seen, so later passes skip them.
func Commit(desk config.Desk, batches []Batch) error {
	dir := filepath.Join(desk.StateDir(), "seen")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	for _, b := range batches {
		if len(b.New) == 0 {
			continue
		}
		f, err := os.OpenFile(filepath.Join(dir, b.Source+".txt"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		if err != nil {
			return err
		}
		w := bufio.NewWriter(f)
		for _, line := range b.New {
			fmt.Fprintln(w, eventKey(strings.TrimSuffix(line, " […]")))
		}
		err = errors.Join(w.Flush(), f.Close())
		if err != nil {
			return err
		}
	}
	return nil
}

// eventKey identifies an event line. A cut line is keyed by its kept prefix, which is what Commit sees.
func eventKey(line string) string {
	if len(line) > maxEventBytes {
		line = strings.ToValidUTF8(line[:maxEventBytes], "")
	}
	sum := sha256.Sum256([]byte(line))
	return hex.EncodeToString(sum[:12])
}

func loadSeen(desk config.Desk, source string) map[string]bool {
	seen := map[string]bool{}
	data, err := os.ReadFile(filepath.Join(desk.StateDir(), "seen", source+".txt"))
	if err != nil {
		return seen
	}
	for _, key := range strings.Fields(string(data)) {
		seen[key] = true
	}
	return seen
}
