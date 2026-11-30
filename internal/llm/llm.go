// Package llm is a streaming client for an OpenAI-compatible chat completions server (oMLX, llama.cpp, vLLM).
//
// It only does what inkwell needs, and it keeps the bytes it sends stable: a message is always serialized the same
// way, and assistant reasoning is replayed in reasoning_content exactly as it was received, so the rendered prompt
// matches what the server has in its prefix cache.
package llm

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
)

// Message is one chat message as sent on the wire and as stored in session files.
type Message struct {
	Role             string     `json:"role"`
	Content          string     `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
	// Usage is the server's usage for the request that produced this assistant message. It is stored with the
	// message for compaction estimates and never sent.
	Usage *Usage `json:"-"`
}

// storedMessage is Message plus the fields kept only on disk.
type storedMessage struct {
	Role             string     `json:"role"`
	Content          string     `json:"content"`
	ReasoningContent string     `json:"reasoning_content,omitempty"`
	ToolCalls        []ToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string     `json:"tool_call_id,omitempty"`
	Usage            *Usage     `json:"usage,omitempty"`
}

// Stored returns the message in its on-disk form, which keeps Usage.
func (m Message) Stored() any {
	return storedMessage{m.Role, m.Content, m.ReasoningContent, m.ToolCalls, m.ToolCallID, m.Usage}
}

// UnmarshalJSON reads both the wire form and the stored form.
func (m *Message) UnmarshalJSON(data []byte) error {
	var s storedMessage
	if err := json.Unmarshal(data, &s); err != nil {
		return err
	}
	*m = Message{s.Role, s.Content, s.ReasoningContent, s.ToolCalls, s.ToolCallID, s.Usage}
	return nil
}

// ToolCall is an assistant's request to run a tool.
type ToolCall struct {
	ID       string       `json:"id"`
	Type     string       `json:"type"`
	Function FunctionCall `json:"function"`
}

// FunctionCall names the tool and carries its arguments as a JSON object in text form.
type FunctionCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// Tool declares a tool to the model.
type Tool struct {
	Type     string       `json:"type"`
	Function ToolFunction `json:"function"`
}

// ToolFunction is a tool's name, description and JSON schema.
type ToolFunction struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	Parameters  map[string]any `json:"parameters"`
}

// Usage is the server's token accounting for one request.
type Usage struct {
	// Prompt is all prompt tokens, cached ones included.
	Prompt int `json:"prompt"`
	// Cached is the prompt tokens served from the prefix cache.
	Cached int `json:"cached"`
	Output int `json:"output"`
}

// Request is one chat completion request.
type Request struct {
	Messages []Message
	Tools    []Tool
	// ReasoningEffort is sent as reasoning_effort; empty sends nothing (thinking off or server default).
	ReasoningEffort string
	MaxTokens       int
}

// Delta is one streamed piece of a response, passed to the caller as it arrives.
type Delta struct {
	Text      string
	Reasoning string
	// ToolCall is the name of a tool call that just started.
	ToolCall string
}

// Response is a finished assistant message.
type Response struct {
	Message      Message
	FinishReason string
}

// Client talks to one server and model.
type Client struct {
	BaseURL string
	APIKey  string
	Model   string
	HTTP    *http.Client
}

type wireRequest struct {
	Model           string         `json:"model"`
	Messages        []Message      `json:"messages"`
	Tools           []Tool         `json:"tools,omitempty"`
	Stream          bool           `json:"stream"`
	StreamOptions   map[string]any `json:"stream_options"`
	MaxTokens       int            `json:"max_tokens,omitempty"`
	ReasoningEffort string         `json:"reasoning_effort,omitempty"`
}

type wireChunk struct {
	Choices []struct {
		Delta struct {
			Content          string `json:"content"`
			ReasoningContent string `json:"reasoning_content"`
			Reasoning        string `json:"reasoning"`
			ToolCalls        []struct {
				Index    int    `json:"index"`
				ID       string `json:"id"`
				Function struct {
					Name      string `json:"name"`
					Arguments string `json:"arguments"`
				} `json:"function"`
			} `json:"tool_calls"`
		} `json:"delta"`
		FinishReason *string `json:"finish_reason"`
	} `json:"choices"`
	Usage *struct {
		PromptTokens        int `json:"prompt_tokens"`
		CompletionTokens    int `json:"completion_tokens"`
		CachedTokens        int `json:"cached_tokens"`
		PromptTokensDetails *struct {
			CachedTokens int `json:"cached_tokens"`
		} `json:"prompt_tokens_details"`
	} `json:"usage"`
	Error *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// Stream sends req and calls onDelta for each streamed piece. It returns the assembled assistant message.
func (c *Client) Stream(ctx context.Context, req Request, onDelta func(Delta)) (Response, error) {
	body, err := json.Marshal(wireRequest{
		Model:           c.Model,
		Messages:        req.Messages,
		Tools:           req.Tools,
		Stream:          true,
		StreamOptions:   map[string]any{"include_usage": true},
		MaxTokens:       req.MaxTokens,
		ReasoningEffort: req.ReasoningEffort,
	})
	if err != nil {
		return Response{}, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(c.BaseURL, "/")+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return Response{}, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "text/event-stream")
	if c.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.APIKey)
	}
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	res, err := httpClient.Do(httpReq)
	if err != nil {
		return Response{}, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		return Response{}, fmt.Errorf("server returned %s: %s", res.Status, strings.TrimSpace(string(msg)))
	}
	return readStream(res.Body, onDelta)
}

func readStream(r io.Reader, onDelta func(Delta)) (Response, error) {
	var text, reasoning strings.Builder
	var calls []ToolCall
	var usage *Usage
	finish := ""
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		line := scanner.Text()
		data, ok := strings.CutPrefix(line, "data:")
		if !ok {
			continue
		}
		data = strings.TrimSpace(data)
		if data == "[DONE]" {
			break
		}
		var chunk wireChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return Response{}, fmt.Errorf("bad stream chunk: %w", err)
		}
		if chunk.Error != nil {
			return Response{}, errors.New(chunk.Error.Message)
		}
		if u := chunk.Usage; u != nil {
			cached := u.CachedTokens
			if u.PromptTokensDetails != nil && u.PromptTokensDetails.CachedTokens > 0 {
				cached = u.PromptTokensDetails.CachedTokens
			}
			usage = &Usage{Prompt: u.PromptTokens, Cached: cached, Output: u.CompletionTokens}
		}
		for _, choice := range chunk.Choices {
			d := choice.Delta
			// Some servers send the same reasoning in two fields; take the first non-empty one.
			r := d.ReasoningContent
			if r == "" {
				r = d.Reasoning
			}
			if r != "" {
				reasoning.WriteString(r)
				onDelta(Delta{Reasoning: r})
			}
			if d.Content != "" {
				text.WriteString(d.Content)
				onDelta(Delta{Text: d.Content})
			}
			for _, tc := range d.ToolCalls {
				for len(calls) <= tc.Index {
					calls = append(calls, ToolCall{Type: "function"})
				}
				call := &calls[tc.Index]
				if tc.ID != "" {
					call.ID = tc.ID
				}
				if tc.Function.Name != "" {
					call.Function.Name += tc.Function.Name
					onDelta(Delta{ToolCall: tc.Function.Name})
				}
				call.Function.Arguments += tc.Function.Arguments
			}
			if choice.FinishReason != nil {
				finish = *choice.FinishReason
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return Response{}, err
	}
	for i := range calls {
		if calls[i].ID == "" {
			calls[i].ID = fmt.Sprintf("call_%d", i)
		}
		if strings.TrimSpace(calls[i].Function.Arguments) == "" {
			calls[i].Function.Arguments = "{}"
		}
	}
	msg := Message{Role: "assistant", Content: text.String(), ReasoningContent: reasoning.String(), ToolCalls: calls, Usage: usage}
	return Response{Message: msg, FinishReason: finish}, nil
}
