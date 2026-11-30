package agent

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/shiqimei/inkwell/internal/llm"
)

// Session is an append-only JSONL file: one line per transcript message, plus a compaction record that replaces the
// transcript. A resumed session sends exactly the bytes the server saw last time, so it can hit the server's KV
// cache (oMLX keeps it on SSD across restarts).
type Session struct {
	Path string
	// ID names the session in metrics.
	ID string
}

type record struct {
	Kind      string            `json:"kind"`
	Head      string            `json:"head,omitempty"`
	CreatedAt string            `json:"createdAt,omitempty"`
	Message   *json.RawMessage  `json:"message,omitempty"`
	Summary   string            `json:"summary,omitempty"`
	Messages  []json.RawMessage `json:"messages,omitempty"`
}

// HeadHash fingerprints what must stay fixed for a session: the system prompt, tool declarations and reasoning
// level. A different head means the server's cache cannot be reused, so a new session starts.
func HeadHash(system string, tools []llm.Tool, thinking string) string {
	h := sha256.New()
	decls, _ := json.Marshal(tools)
	fmt.Fprintf(h, "%s\x00%s\x00%s", system, decls, thinking)
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// OpenSession opens the session at path if its head matches, and returns its transcript. Otherwise the old file
// (if any) is moved aside and a new session is started; the transcript is then empty.
func OpenSession(path, head string) (*Session, []llm.Message, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, nil, err
	}
	s := &Session{Path: path}
	messages, oldHead, createdAt, err := load(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, nil, err
	case oldHead == head:
		s.ID = sessionID(path, createdAt)
		return s, messages, nil
	default:
		aside := strings.TrimSuffix(path, ".jsonl") + "-" + strings.NewReplacer(":", "-", ".", "-").Replace(createdAt) + ".jsonl"
		if err := os.Rename(path, aside); err != nil {
			return nil, nil, err
		}
	}
	createdAt = time.Now().UTC().Format(time.RFC3339Nano)
	s.ID = sessionID(path, createdAt)
	return s, nil, s.write(record{Kind: "header", Head: head, CreatedAt: createdAt})
}

func sessionID(path, createdAt string) string {
	return filepath.Base(filepath.Dir(filepath.Dir(path))) + "@" + createdAt
}

// Append records messages.
func (s *Session) Append(messages ...llm.Message) error {
	for _, m := range messages {
		raw, err := json.Marshal(m.Stored())
		if err != nil {
			return err
		}
		msg := json.RawMessage(raw)
		if err := s.write(record{Kind: "message", Message: &msg}); err != nil {
			return err
		}
	}
	return nil
}

// Compacted records that the transcript was replaced by messages.
func (s *Session) Compacted(summary string, messages []llm.Message) error {
	raws := make([]json.RawMessage, len(messages))
	for i, m := range messages {
		raw, err := json.Marshal(m.Stored())
		if err != nil {
			return err
		}
		raws[i] = raw
	}
	return s.write(record{Kind: "compaction", Summary: summary, Messages: raws})
}

func (s *Session) write(r record) error {
	line, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(s.Path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.Write(append(line, '\n'))
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

func load(path string) (messages []llm.Message, head, createdAt string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, "", "", err
	}
	defer f.Close()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), 64*1024*1024)
	for n := 1; scanner.Scan(); n++ {
		if len(scanner.Bytes()) == 0 {
			continue
		}
		var r record
		if err := json.Unmarshal(scanner.Bytes(), &r); err != nil {
			return nil, "", "", fmt.Errorf("%s:%d: %w", path, n, err)
		}
		switch r.Kind {
		case "header":
			head, createdAt = r.Head, r.CreatedAt
		case "message":
			var m llm.Message
			if r.Message == nil {
				return nil, "", "", fmt.Errorf("%s:%d: message record without message", path, n)
			}
			if err := json.Unmarshal(*r.Message, &m); err != nil {
				return nil, "", "", fmt.Errorf("%s:%d: %w", path, n, err)
			}
			messages = append(messages, m)
		case "compaction":
			messages = messages[:0:0]
			for _, raw := range r.Messages {
				var m llm.Message
				if err := json.Unmarshal(raw, &m); err != nil {
					return nil, "", "", fmt.Errorf("%s:%d: %w", path, n, err)
				}
				messages = append(messages, m)
			}
		}
	}
	return messages, head, createdAt, scanner.Err()
}
