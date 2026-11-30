// Package agent runs the model with tools against a local server, keeping the server's prefix cache warm.
//
// The design follows from the server's speed (oMLX on an M4 Pro: ~500 tok/s prefill, ~50 tok/s decode). A cold
// 128k prompt takes ~6 minutes; appending 1k tokens to a warm 128k prefix takes ~5 seconds. So:
//   - the transcript is append-only; the only rewrite is compaction, which replaces all of it at once;
//   - the head (system prompt, tools, reasoning level) is fixed for a session;
//   - assistant reasoning is replayed exactly as received;
//   - compaction asks for the summary on the warm transcript instead of re-sending the history.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/shiqimei/inkwell/internal/config"
	"github.com/shiqimei/inkwell/internal/llm"
	"github.com/shiqimei/inkwell/internal/tools"
)

// EventKind tells Event values apart.
type EventKind int

// Event kinds.
const (
	EventDelta EventKind = iota
	EventToolStart
	EventToolError
	EventMetrics
	EventCompactionStart
	EventCompactionEnd
)

// Event reports progress to the caller (the CLI prints these).
type Event struct {
	Kind    EventKind
	Delta   llm.Delta
	Tool    string
	Args    string
	Metrics Metrics
	// PromptTokens is the estimated prompt size that triggered a compaction.
	PromptTokens int
}

// Agent is one session with the model.
type Agent struct {
	Client  *llm.Client
	Model   config.Model
	Tools   []tools.Tool
	Session *Session
	// Messages is the transcript; the first message is the system prompt.
	Messages []llm.Message
	// MetricsFile receives one JSON line per request.
	MetricsFile string
	OnEvent     func(Event)
	// CarryOver, if set, returns text appended after the summary when compacting: facts the summary must not lose.
	CarryOver func() string
}

// New starts or resumes the session at sessionPath with the given system prompt.
func New(client *llm.Client, model config.Model, toolSet []tools.Tool, system, sessionPath string) (*Agent, error) {
	decls := make([]llm.Tool, len(toolSet))
	for i, t := range toolSet {
		decls[i] = t.Decl
	}
	session, messages, err := OpenSession(sessionPath, HeadHash(system, decls, model.Thinking))
	if err != nil {
		return nil, err
	}
	a := &Agent{
		Client:      client,
		Model:       model,
		Tools:       toolSet,
		Session:     session,
		Messages:    messages,
		MetricsFile: filepath.Join(config.Home(), "metrics.jsonl"),
	}
	if len(messages) == 0 {
		first := llm.Message{Role: "system", Content: system}
		a.Messages = []llm.Message{first}
		if err := session.Append(first); err != nil {
			return nil, err
		}
	}
	return a, nil
}

// Resumed reports whether the transcript holds more than the system prompt.
func (a *Agent) Resumed() bool { return len(a.Messages) > 1 }

func (a *Agent) emit(e Event) {
	if a.OnEvent != nil {
		a.OnEvent(e)
	}
}

func (a *Agent) decls() []llm.Tool {
	decls := make([]llm.Tool, len(a.Tools))
	for i, t := range a.Tools {
		decls[i] = t.Decl
	}
	return decls
}

func (a *Agent) reasoningEffort() string {
	if a.Model.Thinking == "off" {
		return ""
	}
	return a.Model.Thinking
}

// Prompt appends a user message and runs the model, calling tools until it answers. It returns the answer text.
func (a *Agent) Prompt(ctx context.Context, text string) (string, error) {
	user := llm.Message{Role: "user", Content: text}
	a.Messages = append(a.Messages, user)
	if err := a.Session.Append(user); err != nil {
		return "", err
	}
	for turn := 0; turn < max(a.Model.MaxTurns, 1); turn++ {
		if err := a.compactIfNeeded(ctx); err != nil {
			return "", err
		}
		res, metrics, err := a.request(ctx, a.Messages)
		if err != nil {
			return "", err
		}
		metrics.Kind = "turn"
		a.record(metrics)
		msg := res.Message
		if len(msg.ToolCalls) == 0 {
			a.Messages = append(a.Messages, msg)
			if err := a.Session.Append(msg); err != nil {
				return "", err
			}
			if res.FinishReason == "length" {
				return msg.Content, errors.New("the answer hit the output token limit")
			}
			return msg.Content, nil
		}
		// The assistant message and its results are appended together, so an interrupted run never leaves a tool
		// call without a result in the transcript.
		batch := []llm.Message{msg}
		for _, call := range msg.ToolCalls {
			batch = append(batch, llm.Message{Role: "tool", ToolCallID: call.ID, Content: a.runTool(ctx, call)})
		}
		a.Messages = append(a.Messages, batch...)
		if err := a.Session.Append(batch...); err != nil {
			return "", err
		}
		if err := ctx.Err(); err != nil {
			return "", err
		}
	}
	return "", fmt.Errorf("stopped after %d model requests without an answer", a.Model.MaxTurns)
}

func (a *Agent) runTool(ctx context.Context, call llm.ToolCall) string {
	a.emit(Event{Kind: EventToolStart, Tool: call.Function.Name, Args: call.Function.Arguments})
	if err := ctx.Err(); err != nil {
		return "[not run: interrupted]"
	}
	for _, t := range a.Tools {
		if t.Decl.Function.Name != call.Function.Name {
			continue
		}
		out, err := t.Run(ctx, call.ID, json.RawMessage(call.Function.Arguments))
		if err != nil {
			a.emit(Event{Kind: EventToolError, Tool: call.Function.Name})
			return "Error: " + err.Error()
		}
		return out
	}
	a.emit(Event{Kind: EventToolError, Tool: call.Function.Name})
	names := make([]string, len(a.Tools))
	for i, t := range a.Tools {
		names[i] = t.Decl.Function.Name
	}
	return fmt.Sprintf("Error: no tool named %q; available: %s", call.Function.Name, strings.Join(names, ", "))
}

func (a *Agent) request(ctx context.Context, messages []llm.Message) (llm.Response, Metrics, error) {
	// Compaction sends the tool declarations too: they are part of the cached prefix.
	req := llm.Request{Messages: messages, Tools: a.decls(), ReasoningEffort: a.reasoningEffort(), MaxTokens: a.Model.MaxOutputTokens}
	start := time.Now()
	var first time.Time
	res, err := a.Client.Stream(ctx, req, func(d llm.Delta) {
		if first.IsZero() {
			first = time.Now()
		}
		a.emit(Event{Kind: EventDelta, Delta: d})
	})
	if err != nil {
		return res, Metrics{}, err
	}
	return res, measure(res.Message.Usage, start, first, time.Now()), nil
}

// SummaryRequest is appended as the last user message of the compaction request.
const SummaryRequest = `Context is nearly full and will be replaced by your summary. Do not call any tools. Write a summary that lets you continue without the history:

1. Open threads: signals you are still watching and why.
2. Proposals you made, by id, and what happened to them.
3. What the owner's feedback says about their taste: what they accept, what they reject and why.
4. Facts you would otherwise have to rediscover (commands that work, where things are, which sources are noisy).

Be specific and terse. Output only the summary.`

// charsPerToken estimates tokens for text that has not been through the tokenizer.
const charsPerToken = 3

// EstimatePromptTokens estimates the next request's prompt: the last assistant message's reported usage (its
// prompt plus its output) and an estimate of what was appended after it.
func EstimatePromptTokens(messages []llm.Message) int {
	i := len(messages) - 1
	for i >= 0 && messages[i].Role != "assistant" {
		i--
	}
	base := 0
	if i >= 0 && messages[i].Usage != nil {
		base = messages[i].Usage.Prompt + messages[i].Usage.Output
	} else {
		i = -1
	}
	chars := 0
	for _, m := range messages[i+1:] {
		chars += len(m.Content) + len(m.ReasoningContent)
		for _, c := range m.ToolCalls {
			chars += len(c.Function.Name) + len(c.Function.Arguments)
		}
	}
	return base + (chars+charsPerToken-1)/charsPerToken
}

func (a *Agent) compactIfNeeded(ctx context.Context) error {
	tokens := EstimatePromptTokens(a.Messages)
	if tokens <= a.Model.CompactAt {
		return nil
	}
	// Prompts just sent stay out of the summary and are re-appended verbatim after it.
	split := len(a.Messages)
	for split > 0 && a.Messages[split-1].Role == "user" {
		split--
	}
	head, pending := a.Messages[:split], a.Messages[split:]
	hasAnswer := false
	for _, m := range head {
		hasAnswer = hasAnswer || m.Role == "assistant"
	}
	// Nothing to summarize yet (a large first prompt): compacting would only lose the system prompt.
	if !hasAnswer {
		return nil
	}
	a.emit(Event{Kind: EventCompactionStart, PromptTokens: tokens})
	request := append(head[:len(head):len(head)], llm.Message{Role: "user", Content: SummaryRequest})
	res, metrics, err := a.request(ctx, request)
	if err != nil {
		return fmt.Errorf("compaction failed: %w", err)
	}
	metrics.Kind = "compaction"
	a.record(metrics)
	summary := strings.TrimSpace(res.Message.Content)
	if summary == "" {
		return errors.New("compaction failed: the model returned no summary text")
	}
	carried := "The earlier part of this session was compacted. Summary:\n\n" + summary
	if a.CarryOver != nil {
		if extra := strings.TrimSpace(a.CarryOver()); extra != "" {
			carried += "\n\n" + extra
		}
	}
	next := []llm.Message{a.Messages[0], {Role: "user", Content: carried + "\n\nContinue from here."}}
	next = append(next, pending...)
	if err := a.Session.Compacted(summary, next); err != nil {
		return err
	}
	a.Messages = next
	a.emit(Event{Kind: EventCompactionEnd})
	return nil
}

// Metrics is one request's speed and cache numbers.
type Metrics struct {
	Kind      string  `json:"kind"`
	Prompt    int     `json:"prompt"`
	Cached    int     `json:"cached"`
	Prefilled int     `json:"prefilled"`
	Output    int     `json:"output"`
	TTFTMs    int64   `json:"ttftMs"`
	DecodeTPS float64 `json:"decodeTps"`
}

func measure(u *llm.Usage, start, first, end time.Time) Metrics {
	if first.IsZero() {
		first = end
	}
	m := Metrics{TTFTMs: first.Sub(start).Milliseconds()}
	if u != nil {
		m.Prompt, m.Cached, m.Prefilled, m.Output = u.Prompt, u.Cached, u.Prompt-u.Cached, u.Output
	}
	// A response that arrives in one burst (a short tool call) has no meaningful decode rate.
	if secs := end.Sub(first).Seconds(); m.Output > 1 && secs >= 0.25 {
		m.DecodeTPS = float64(int(float64(m.Output-1)/secs*10)) / 10
	}
	return m
}

func (a *Agent) record(m Metrics) {
	a.emit(Event{Kind: EventMetrics, Metrics: m})
	if a.MetricsFile == "" {
		return
	}
	line, err := json.Marshal(struct {
		At      string `json:"at"`
		Session string `json:"session"`
		Metrics
	}{time.Now().UTC().Format(time.RFC3339), a.Session.ID, m})
	if err != nil {
		return
	}
	if err := os.MkdirAll(filepath.Dir(a.MetricsFile), 0o755); err != nil {
		return
	}
	f, err := os.OpenFile(a.MetricsFile, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	_, _ = f.Write(append(line, '\n'))
}

// Format renders one status line, e.g. "ctx 41.2k (cache 98%) · ttft 1.4s · 47.3 tok/s".
func (m Metrics) Format() string {
	hit := 0
	if m.Prompt > 0 {
		hit = m.Cached * 100 / m.Prompt
	}
	return fmt.Sprintf("ctx %.1fk (cache %d%%) · ttft %.1fs · %.1f tok/s", float64(m.Prompt)/1000, hit, float64(m.TTFTMs)/1000, m.DecodeTPS)
}
