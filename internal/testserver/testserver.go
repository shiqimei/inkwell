// Package testserver is a scripted OpenAI-compatible streaming server for tests: each request gets the next
// scripted response, and the request bodies are kept for inspection.
package testserver

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
)

// Reply is one scripted response.
type Reply struct {
	Reasoning string
	Text      string
	// ToolCalls are name and JSON arguments pairs.
	ToolCalls [][2]string
	Prompt    int
	Cached    int
	Output    int
}

// Server serves Replies in order.
type Server struct {
	*httptest.Server
	mu       sync.Mutex
	replies  []Reply
	Requests []map[string]any
}

// New starts a server with the given replies.
func New(replies ...Reply) *Server {
	s := &Server{replies: replies}
	s.Server = httptest.NewServer(http.HandlerFunc(s.handle))
	return s
}

// URL is the base URL ending in /v1.
func (s *Server) URL() string { return s.Server.URL + "/v1" }

func (s *Server) handle(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var req map[string]any
	_ = json.Unmarshal(body, &req)
	s.mu.Lock()
	s.Requests = append(s.Requests, req)
	if len(s.replies) == 0 {
		s.mu.Unlock()
		http.Error(w, "no scripted reply left", http.StatusInternalServerError)
		return
	}
	rep := s.replies[0]
	s.replies = s.replies[1:]
	s.mu.Unlock()
	w.Header().Set("Content-Type", "text/event-stream")
	send := func(v any) {
		data, _ := json.Marshal(v)
		fmt.Fprintf(w, "data: %s\n\n", data)
	}
	delta := func(d map[string]any) { send(map[string]any{"choices": []any{map[string]any{"delta": d}}}) }
	if rep.Reasoning != "" {
		for _, part := range splitHalf(rep.Reasoning) {
			delta(map[string]any{"reasoning_content": part})
		}
	}
	for _, part := range splitHalf(rep.Text) {
		delta(map[string]any{"content": part})
	}
	for i, tc := range rep.ToolCalls {
		args := splitHalf(tc[1])
		delta(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": fmt.Sprintf("call-%d", i), "function": map[string]any{"name": tc[0], "arguments": args[0]}}}})
		if len(args) > 1 {
			delta(map[string]any{"tool_calls": []any{map[string]any{"index": i, "function": map[string]any{"arguments": args[1]}}}})
		}
	}
	finish := "stop"
	if len(rep.ToolCalls) > 0 {
		finish = "tool_calls"
	}
	send(map[string]any{"choices": []any{map[string]any{"delta": map[string]any{}, "finish_reason": finish}}})
	send(map[string]any{"choices": []any{}, "usage": map[string]any{
		"prompt_tokens": rep.Prompt, "completion_tokens": rep.Output,
		"prompt_tokens_details": map[string]any{"cached_tokens": rep.Cached},
	}})
	fmt.Fprint(w, "data: [DONE]\n\n")
}

func splitHalf(s string) []string {
	if s == "" {
		return nil
	}
	n := len(s) / 2
	for n > 0 && !utf8Start(s[n]) {
		n--
	}
	if n == 0 {
		return []string{s}
	}
	return []string{s[:n], s[n:]}
}

func utf8Start(b byte) bool { return b&0xC0 != 0x80 }

// Messages returns the messages of request i.
func (s *Server) Messages(i int) []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	raw, _ := s.Requests[i]["messages"].([]any)
	out := make([]map[string]any, len(raw))
	for j, m := range raw {
		out[j], _ = m.(map[string]any)
	}
	return out
}

// Contains reports whether any message of request i contains text.
func (s *Server) Contains(i int, text string) bool {
	for _, m := range s.Messages(i) {
		if c, _ := m["content"].(string); strings.Contains(c, text) {
			return true
		}
	}
	return false
}
