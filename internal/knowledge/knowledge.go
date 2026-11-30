// Package knowledge keeps a desk's OKF bundle (https://github.com/GoogleCloudPlatform/knowledge-catalog/blob/main/okf/SPEC.md):
// one markdown file per concept with YAML front matter, and an INDEX.md.
//
// The harness owns the bundle instead of asking an agent to keep it tidy. In Fennec, where the prompt only says
// "maintain the bundle", entries without type hid the whole list, the index went stale, one entry grew into a long
// log, and recall depended on the agent thinking to search. Here every write is validated, the index is rebuilt on
// every write, an id is replaced rather than appended to, oversized entries are refused, and edits the owner made by
// hand are noticed.
package knowledge

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/shiqimei/inkwell/internal/store"
)

// Entry types the harness knows. Others are allowed; these drive recall.
const (
	TypeCharter = "Charter"
	TypeTaste   = "Taste"
	TypeWatcher = "Watcher"
	TypeCase    = "Case"
	TypeFact    = "Fact"
)

// MaxBody is the largest entry body accepted from the agent. A bigger one has to be split: a long entry is usually
// several concepts, and recall pushes whole entries into prompts.
const MaxBody = 4096

// Entry is one concept.
type Entry struct {
	ID          string
	Type        string
	Title       string
	Description string
	Tags        []string
	Sources     []string
	// Status is empty or "deprecated". Deprecated entries stay on disk but leave recall.
	Status  string
	Updated string
	Body    string
}

// Active reports whether the entry takes part in recall.
func (e Entry) Active() bool { return e.Status != "deprecated" }

var idRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]*(/[a-z0-9][a-z0-9_-]*){0,3}$`)

// Bundle is a knowledge directory plus the record of what inkwell wrote to it.
type Bundle struct {
	Dir string
	// State is the JSONL file of hashes inkwell wrote or has seen; a file whose hash differs was edited by the owner.
	State string
	now   func() time.Time
}

// New returns the bundle in dir, tracking writes in state.
func New(dir, state string) *Bundle { return &Bundle{Dir: dir, State: state, now: time.Now} }

type hashRecord struct {
	ID   string `json:"id"`
	Hash string `json:"hash"`
	By   string `json:"by"`
	At   string `json:"at"`
}

// Parse reads an entry from a file's contents. It is lenient: a missing field is left empty, so the owner's own
// files are still listed.
func Parse(id string, data []byte) Entry {
	e := Entry{ID: id}
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	if !strings.HasPrefix(text, "---\n") {
		e.Body = strings.TrimSpace(text)
		return e
	}
	end := strings.Index(text[4:], "\n---")
	if end < 0 {
		e.Body = strings.TrimSpace(text)
		return e
	}
	front := text[4 : 4+end]
	rest := text[4+end+4:]
	rest = strings.TrimPrefix(rest, "\n")
	e.Body = strings.TrimSpace(rest)
	for _, line := range strings.Split(front, "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if i := strings.Index(v, " #"); i >= 0 && !strings.HasPrefix(v, `"`) {
			v = strings.TrimSpace(v[:i])
		}
		switch k {
		case "type":
			e.Type = unquote(v)
		case "title":
			e.Title = unquote(v)
		case "description":
			e.Description = unquote(v)
		case "tags":
			e.Tags = list(v)
		case "sources":
			e.Sources = list(v)
		case "status":
			e.Status = unquote(v)
		case "updated":
			e.Updated = unquote(v)
		}
	}
	return e
}

func unquote(v string) string {
	if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
		return v[1 : len(v)-1]
	}
	return v
}

func list(v string) []string {
	v = strings.TrimSpace(v)
	v = strings.TrimPrefix(v, "[")
	v = strings.TrimSuffix(v, "]")
	var out []string
	for _, s := range strings.Split(v, ",") {
		if s = unquote(strings.TrimSpace(s)); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func quote(s string) string {
	if s == "" || strings.ContainsAny(s, ":#[]{},\"'&*!|>%@`") || strings.TrimSpace(s) != s {
		return `"` + strings.ReplaceAll(s, `"`, `\"`) + `"`
	}
	return s
}

func listText(items []string) string {
	q := make([]string, len(items))
	for i, s := range items {
		q[i] = quote(s)
	}
	return "[" + strings.Join(q, ", ") + "]"
}

// Render writes an entry as a file.
func Render(e Entry) string {
	var b strings.Builder
	b.WriteString("---\n")
	fmt.Fprintf(&b, "type: %s\n", quote(e.Type))
	fmt.Fprintf(&b, "title: %s\n", quote(e.Title))
	fmt.Fprintf(&b, "description: %s\n", quote(e.Description))
	if len(e.Tags) > 0 {
		fmt.Fprintf(&b, "tags: %s\n", listText(e.Tags))
	}
	if len(e.Sources) > 0 {
		fmt.Fprintf(&b, "sources: %s\n", listText(e.Sources))
	}
	if e.Status != "" {
		fmt.Fprintf(&b, "status: %s\n", quote(e.Status))
	}
	if e.Updated != "" {
		fmt.Fprintf(&b, "updated: %s\n", e.Updated)
	}
	b.WriteString("---\n\n")
	b.WriteString(strings.TrimSpace(e.Body))
	b.WriteString("\n")
	return b.String()
}

func (b *Bundle) path(id string) string { return filepath.Join(b.Dir, filepath.FromSlash(id)+".md") }

// Load returns every entry in the bundle, sorted by id. INDEX.md is not an entry.
func (b *Bundle) Load() ([]Entry, error) {
	var entries []Entry
	err := filepath.WalkDir(b.Dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return filepath.SkipAll
			}
			return err
		}
		if d.IsDir() || !strings.HasSuffix(p, ".md") || d.Name() == "INDEX.md" {
			return nil
		}
		rel, err := filepath.Rel(b.Dir, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		entries = append(entries, Parse(strings.TrimSuffix(filepath.ToSlash(rel), ".md"), data))
		return nil
	})
	sort.Slice(entries, func(i, j int) bool { return entries[i].ID < entries[j].ID })
	return entries, err
}

// Get returns one entry.
func (b *Bundle) Get(id string) (Entry, bool) {
	data, err := os.ReadFile(b.path(id))
	if err != nil {
		return Entry{}, false
	}
	return Parse(id, data), true
}

// Validate checks an entry the agent wants to write.
func Validate(e Entry) error {
	var problems []string
	if !idRE.MatchString(e.ID) {
		problems = append(problems, fmt.Sprintf("id %q must be lowercase a-z 0-9 _ -, up to 4 folders", e.ID))
	}
	if strings.TrimSpace(e.Type) == "" {
		problems = append(problems, "type is required")
	}
	if strings.TrimSpace(e.Title) == "" {
		problems = append(problems, "title is required")
	}
	if strings.TrimSpace(e.Description) == "" {
		problems = append(problems, "description is required")
	}
	if e.Status != "" && e.Status != "deprecated" {
		problems = append(problems, fmt.Sprintf("status %q: only deprecated (or nothing) is allowed", e.Status))
	}
	if n := len(strings.TrimSpace(e.Body)); n > MaxBody {
		problems = append(problems, fmt.Sprintf("body is %d bytes; the limit is %d, split it into several entries", n, MaxBody))
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// Write validates e and writes it, replacing any entry with the same id, then rebuilds the index. by is "inkwell"
// for the agent; the agent may not write the owner's charter.
func (b *Bundle) Write(e Entry, by string) error {
	if err := Validate(e); err != nil {
		return err
	}
	if old, ok := b.Get(e.ID); ok && old.Type == TypeCharter && by != "owner" {
		return fmt.Errorf("%s is the owner's charter; propose changes to it instead of writing it", e.ID)
	}
	if e.Type == TypeCharter && by != "owner" {
		return errors.New("only the owner writes a Charter")
	}
	e.Updated = b.now().UTC().Format("2006-01-02")
	data := Render(e)
	p := b.path(e.ID)
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return err
	}
	if err := os.WriteFile(p, []byte(data), 0o644); err != nil {
		return err
	}
	if err := b.record(e.ID, data, by); err != nil {
		return err
	}
	return b.Reindex()
}

func hash(data string) string {
	sum := sha256.Sum256([]byte(data))
	return hex.EncodeToString(sum[:12])
}

func (b *Bundle) record(id, data, by string) error {
	return store.Append(b.State, hashRecord{ID: id, Hash: hash(data), By: by, At: b.now().UTC().Format(time.RFC3339)})
}

// Reindex rewrites INDEX.md from the entries: active ones first, grouped by type, then deprecated ones.
func (b *Bundle) Reindex() error {
	entries, err := b.Load()
	if err != nil {
		return err
	}
	order := []string{TypeCharter, TypeTaste, TypeWatcher, TypeCase, TypeFact}
	rank := func(t string) int {
		for i, o := range order {
			if o == t {
				return i
			}
		}
		return len(order)
	}
	sort.SliceStable(entries, func(i, j int) bool { return rank(entries[i].Type) < rank(entries[j].Type) })
	var active, old []string
	for _, e := range entries {
		title := e.Title
		if title == "" {
			title = e.ID
		}
		line := fmt.Sprintf("- [%s](%s.md)", title, e.ID)
		if e.Type != "" {
			line += " (" + e.Type + ")"
		}
		if e.Description != "" {
			line += " — " + e.Description
		}
		if e.Active() {
			active = append(active, line)
		} else {
			old = append(old, line)
		}
	}
	var s strings.Builder
	s.WriteString("# Knowledge\n\nMaintained by inkwell; edit entries freely, inkwell notices.\n\n")
	s.WriteString(strings.Join(active, "\n"))
	s.WriteString("\n")
	if len(old) > 0 {
		s.WriteString("\n## Deprecated\n\n" + strings.Join(old, "\n") + "\n")
	}
	if err := os.MkdirAll(b.Dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(b.Dir, "INDEX.md"), []byte(s.String()), 0o644)
}

// OwnerEdits returns the entries whose file differs from the last version inkwell wrote or saw: edited or added by
// the owner by hand.
func (b *Bundle) OwnerEdits() ([]Entry, error) {
	recs, err := store.Read[hashRecord](b.State)
	if err != nil {
		return nil, err
	}
	known := map[string]string{}
	for _, r := range recs {
		known[r.ID] = r.Hash
	}
	entries, err := b.Load()
	if err != nil {
		return nil, err
	}
	var out []Entry
	for _, e := range entries {
		data, err := os.ReadFile(b.path(e.ID))
		if err != nil {
			continue
		}
		if known[e.ID] != hash(string(data)) {
			out = append(out, e)
		}
	}
	return out, nil
}

// MarkSeen records the current version of ids as seen, so an owner edit is reported once.
func (b *Bundle) MarkSeen(ids []string) error {
	for _, id := range ids {
		data, err := os.ReadFile(b.path(id))
		if err != nil {
			continue
		}
		if err := b.record(id, string(data), "owner"); err != nil {
			return err
		}
	}
	return nil
}
