package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/shiqimei/inkwell/internal/config"
	"github.com/shiqimei/inkwell/internal/llm"
	"github.com/shiqimei/inkwell/internal/testserver"
	"github.com/shiqimei/inkwell/internal/tools"
)

func newAgent(t *testing.T, srv *testserver.Server, sessionPath string, model config.Model) *Agent {
	t.Helper()
	t.Setenv("INKWELL_HOME", t.TempDir())
	client := &llm.Client{BaseURL: srv.URL(), Model: "m"}
	a, err := New(client, model, tools.Set(t.TempDir(), tools.DefaultLimits), "system prompt", sessionPath)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func TestToolLoopReplaysReasoningAndResumes(t *testing.T) {
	srv := testserver.New(
		testserver.Reply{Reasoning: "need to look", ToolCalls: [][2]string{{"bash", `{"command":"echo hi"}`}}, Prompt: 100, Output: 10},
		testserver.Reply{Reasoning: "done", Text: "answer one", Prompt: 130, Cached: 110, Output: 5},
		testserver.Reply{Text: "answer two", Prompt: 150, Cached: 140, Output: 5},
	)
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "s", ".inkwell", "session.jsonl")
	a := newAgent(t, srv, path, config.DefaultModel)
	got, err := a.Prompt(context.Background(), "first")
	if err != nil || got != "answer one" {
		t.Fatalf("got %q, %v", got, err)
	}
	// Second request: system, user, assistant (with reasoning and tool call), tool result.
	msgs := srv.Messages(1)
	if len(msgs) != 4 || msgs[2]["reasoning_content"] != "need to look" || msgs[3]["role"] != "tool" {
		t.Fatalf("second request messages: %v", msgs)
	}
	if c := msgs[3]["content"].(string); !strings.Contains(c, "hi") || !strings.Contains(c, "[exit 0]") {
		t.Fatalf("tool result %q", c)
	}
	if srv.Requests[0]["reasoning_effort"] != "medium" {
		t.Fatalf("reasoning_effort %v", srv.Requests[0]["reasoning_effort"])
	}

	// A new process resumes and sends exactly the same prefix.
	b, err := New(a.Client, a.Model, a.Tools, "system prompt", path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(stripUsage(b.Messages), stripUsage(a.Messages)) {
		t.Fatal("resumed transcript differs")
	}
	if _, err := b.Prompt(context.Background(), "second"); err != nil {
		t.Fatal(err)
	}
	prev, next := srv.Messages(1), srv.Messages(2)
	for i := range prev {
		pj, _ := json.Marshal(prev[i])
		nj, _ := json.Marshal(next[i])
		if string(pj) != string(nj) {
			t.Fatalf("message %d changed between requests:\n%s\n%s", i, pj, nj)
		}
	}
}

func stripUsage(ms []llm.Message) []llm.Message {
	out := make([]llm.Message, len(ms))
	for i, m := range ms {
		m.Usage = nil
		out[i] = m
	}
	return out
}

func TestHeadChangeStartsNewSession(t *testing.T) {
	srv := testserver.New(testserver.Reply{Text: "ok", Prompt: 10, Output: 1})
	defer srv.Close()
	path := filepath.Join(t.TempDir(), "session.jsonl")
	a := newAgent(t, srv, path, config.DefaultModel)
	if _, err := a.Prompt(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	b, err := New(a.Client, a.Model, a.Tools, "a different system prompt", path)
	if err != nil {
		t.Fatal(err)
	}
	if b.Resumed() {
		t.Fatal("a changed head must start a new session")
	}
	files, _ := filepath.Glob(filepath.Join(filepath.Dir(path), "session-*.jsonl"))
	if len(files) != 1 {
		t.Fatalf("old session should be moved aside, got %v", files)
	}
}

func TestCompactionUsesWarmPrefix(t *testing.T) {
	srv := testserver.New(
		testserver.Reply{Text: "first answer", Prompt: 900, Output: 200},
		testserver.Reply{Text: "THE SUMMARY", Prompt: 1150, Cached: 1100, Output: 50},
		testserver.Reply{Text: "after", Prompt: 300, Output: 5},
	)
	defer srv.Close()
	model := config.DefaultModel
	model.CompactAt = 1000
	a := newAgent(t, srv, filepath.Join(t.TempDir(), "session.jsonl"), model)
	a.CarryOver = func() string { return "Proposals so far: P-0001" }
	if _, err := a.Prompt(context.Background(), "one"); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Prompt(context.Background(), "two"); err != nil {
		t.Fatal(err)
	}
	// The summary request is the old transcript plus the summary request, with the same system prompt and tools.
	sum := srv.Messages(1)
	if len(sum) != 4 || sum[0]["content"] != "system prompt" || sum[1]["content"] != "one" || sum[3]["content"] != SummaryRequest {
		t.Fatalf("summary request: %v", sum)
	}
	if srv.Requests[1]["tools"] == nil {
		t.Fatal("summary request must keep the tool declarations")
	}
	after := srv.Messages(2)
	if len(after) != 3 || !strings.Contains(after[1]["content"].(string), "THE SUMMARY") ||
		!strings.Contains(after[1]["content"].(string), "P-0001") || after[2]["content"] != "two" {
		t.Fatalf("after compaction: %v", after)
	}
	// The session file replays to the compacted transcript.
	b, err := New(a.Client, a.Model, a.Tools, "system prompt", a.Session.Path)
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Messages) != 4 {
		t.Fatalf("resumed %d messages, want 4", len(b.Messages))
	}
}

func TestUnknownToolIsReported(t *testing.T) {
	srv := testserver.New(
		testserver.Reply{ToolCalls: [][2]string{{"edit", `{}`}}, Prompt: 10, Output: 1},
		testserver.Reply{Text: "ok", Prompt: 20, Output: 1},
	)
	defer srv.Close()
	a := newAgent(t, srv, filepath.Join(t.TempDir(), "session.jsonl"), config.DefaultModel)
	if _, err := a.Prompt(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if !srv.Contains(1, `no tool named "edit"`) {
		t.Fatal("unknown tool error not sent back")
	}
}

func TestMetricsAreRecorded(t *testing.T) {
	srv := testserver.New(testserver.Reply{Text: "ok", Prompt: 1000, Cached: 900, Output: 20})
	defer srv.Close()
	a := newAgent(t, srv, filepath.Join(t.TempDir(), "session.jsonl"), config.DefaultModel)
	if _, err := a.Prompt(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(a.MetricsFile)
	if err != nil {
		t.Fatal(err)
	}
	var m Metrics
	if err := json.Unmarshal(data, &m); err != nil || m.Prompt != 1000 || m.Cached != 900 || m.Prefilled != 100 || m.Kind != "turn" {
		t.Fatalf("metrics %s (%v)", data, err)
	}
}
