// Package engine keeps a desk alive: it runs the watchers, takes ingest requests, follows runs, and decides when to
// think. One process per desk runs it (a lock in .inkwell/ makes sure), either the TUI or `inkwell serve`.
package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/shiqimei/inkwell/internal/desk"
	"github.com/shiqimei/inkwell/internal/knowledge"
	"github.com/shiqimei/inkwell/internal/store"
)

// ErrElsewhere means another process already runs this desk's engine.
var ErrElsewhere = errors.New("the engine for this desk runs in another process")

// Engine runs one desk.
type Engine struct {
	D   *desk.Desk
	KB  *knowledge.Bundle
	Log *log.Logger

	mu       sync.Mutex
	thinking string
	lastPoll map[string]time.Time
	polling  map[string]bool
	streams  map[string]*stream
}

type stream struct {
	command string
	cancel  context.CancelFunc
}

// New returns an engine for d, logging to .inkwell/engine.log.
func New(d *desk.Desk) *Engine {
	logf := io.Discard
	if err := os.MkdirAll(filepath.Dir(d.StatePath("x")), 0o755); err == nil {
		if f, err := os.OpenFile(d.StatePath("engine.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			logf = f
		}
	}
	return &Engine{
		D:        d,
		KB:       Bundle(d),
		Log:      log.New(logf, "", log.LstdFlags),
		lastPoll: map[string]time.Time{},
		polling:  map[string]bool{},
		streams:  map[string]*stream{},
	}
}

// Bundle is the desk's knowledge bundle.
func Bundle(d *desk.Desk) *knowledge.Bundle {
	return knowledge.New(d.KnowledgeDir(), d.StatePath("knowledge.jsonl"))
}

// Thinking returns the pass running now, or "".
func (e *Engine) Thinking() string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.thinking
}

// Run holds the desk's engine lock and works until ctx ends.
func (e *Engine) Run(ctx context.Context) error {
	release, err := store.TryLock(e.D.StatePath("engine.lock"))
	if errors.Is(err, store.ErrLocked) {
		return ErrElsewhere
	}
	if err != nil {
		return err
	}
	defer release()
	e.Log.Printf("engine started on %s", e.D.Dir)
	if e.D.Config.Listen != "" {
		srv := &http.Server{Addr: e.D.Config.Listen, Handler: e.Handler(), ReadHeaderTimeout: 10 * time.Second}
		go func() {
			if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				e.Log.Printf("ingest server: %v", err)
			}
		}()
		defer srv.Close()
	}
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		e.step(ctx)
		select {
		case <-ctx.Done():
			e.stopStreams()
			return nil
		case <-tick.C:
		}
	}
}

func (e *Engine) step(ctx context.Context) {
	if _, err := e.D.Sync(ctx); err != nil {
		e.Log.Printf("sync: %v", err)
	}
	watchers, err := e.D.Watchers()
	if err != nil {
		e.Log.Printf("watchers: %v", err)
		return
	}
	e.superviseStreams(ctx, watchers)
	for _, w := range watchers {
		if w.Kind == desk.KindPoll && running(w.Watcher) {
			e.maybePoll(ctx, w.Watcher)
		}
	}
	if trigger := e.due(); trigger != "" {
		e.mu.Lock()
		busy := e.thinking != ""
		e.mu.Unlock()
		if !busy {
			go func() {
				if _, err := e.Pass(ctx, trigger); err != nil {
					e.Log.Printf("pass: %v", err)
				}
			}()
		}
	}
}

func running(w desk.Watcher) bool {
	return w.Status == desk.WatcherActive || w.Status == desk.WatcherTrial
}

func (e *Engine) maybePoll(ctx context.Context, w desk.Watcher) {
	every := desk.Duration(w.Spec["every"], 10*time.Minute)
	e.mu.Lock()
	if e.polling[w.ID] || time.Since(e.lastPoll[w.ID]) < every {
		e.mu.Unlock()
		return
	}
	e.polling[w.ID] = true
	e.lastPoll[w.ID] = time.Now()
	e.mu.Unlock()
	go func() {
		defer func() {
			e.mu.Lock()
			e.polling[w.ID] = false
			e.mu.Unlock()
		}()
		if _, err := e.Poll(ctx, w); err != nil {
			e.Log.Printf("poll %s: %v", w.ID, err)
		}
	}()
}

// Poll runs a poll watcher once and records the lines it has not seen before. A failing command becomes an event
// too (once per distinct failure): a broken watcher is something the next pass should see.
func (e *Engine) Poll(ctx context.Context, w desk.Watcher) ([]desk.Event, error) {
	limit := 50
	if n, err := strconv.Atoi(w.Spec["maxNew"]); err == nil && n > 0 {
		limit = n
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, "bash", "-c", w.Spec["command"])
	cmd.Dir = e.D.Workdir()
	cmd.WaitDelay = 5 * time.Second
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if len(msg) > 300 {
			msg = msg[len(msg)-300:]
		}
		body := fmt.Sprintf("watcher %s failed: %v: %s", w.ID, err, msg)
		sum := sha256.Sum256([]byte(body))
		_, _ = e.D.EmitMany(w.ID, []desk.Signal{{Key: "failed:" + hex.EncodeToString(sum[:8]), Body: body}}, 0)
		return nil, errors.New(body)
	}
	var signals []desk.Signal
	for _, line := range strings.Split(stdout.String(), "\n") {
		if line = strings.TrimSpace(line); line != "" {
			if len(line) > 2000 {
				line = line[:2000] + " […]"
			}
			signals = append(signals, desk.Signal{Body: line})
		}
	}
	return e.D.EmitMany(w.ID, signals, limit)
}

func (e *Engine) superviseStreams(ctx context.Context, watchers []desk.WatcherView) {
	want := map[string]string{}
	for _, w := range watchers {
		if w.Kind == desk.KindStream && running(w.Watcher) {
			want[w.ID] = w.Spec["command"]
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, s := range e.streams {
		if want[id] != s.command {
			s.cancel()
			delete(e.streams, id)
		}
	}
	for id, command := range want {
		if _, ok := e.streams[id]; ok {
			continue
		}
		sctx, cancel := context.WithCancel(ctx)
		e.streams[id] = &stream{command: command, cancel: cancel}
		go e.runStream(sctx, id, command)
	}
}

func (e *Engine) stopStreams() {
	e.mu.Lock()
	defer e.mu.Unlock()
	for id, s := range e.streams {
		s.cancel()
		delete(e.streams, id)
	}
}

// runStream keeps a stream watcher's command running; each line it prints is an event.
func (e *Engine) runStream(ctx context.Context, id, command string) {
	for ctx.Err() == nil {
		start := time.Now()
		cmd := exec.CommandContext(ctx, "bash", "-c", command)
		cmd.Dir = e.D.Workdir()
		cmd.WaitDelay = 5 * time.Second
		out, err := cmd.StdoutPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err == nil {
			buf := make([]byte, 0, 64*1024)
			sc := newScanner(out, buf)
			n := 0
			for sc.Scan() {
				n++
				line := strings.TrimSpace(sc.Text())
				if line == "" {
					continue
				}
				key := fmt.Sprintf("%d:%d", start.Unix(), n)
				if _, err := e.D.EmitMany(id, []desk.Signal{{Key: key, Body: line}}, 0); err != nil {
					e.Log.Printf("stream %s: %v", id, err)
				}
			}
			err = cmd.Wait()
		}
		if ctx.Err() != nil {
			return
		}
		e.Log.Printf("stream %s ended: %v", id, err)
		wait := 30 * time.Second
		if time.Since(start) > 10*time.Minute {
			wait = 2 * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Handler serves POST /v1/ingest/<watcher> for ingest watchers. The body is either JSON {"body", "key"?} or plain
// text (one event). A watcher with a token in its spec requires "Authorization: Bearer <token>".
func (e *Engine) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/ingest/{watcher}", func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("watcher")
		var watcher *desk.Watcher
		if views, err := e.D.Watchers(); err == nil {
			for _, v := range views {
				if v.ID == id && v.Kind == desk.KindIngest && running(v.Watcher) {
					watcher = &v.Watcher
				}
			}
		}
		if watcher == nil {
			http.Error(w, "no ingest watcher "+id, http.StatusNotFound)
			return
		}
		if tok := watcher.Spec["token"]; tok != "" && r.Header.Get("Authorization") != "Bearer "+tok {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		data, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		sig := desk.Signal{Body: strings.TrimSpace(string(data))}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			var in struct {
				Key  string `json:"key"`
				Body string `json:"body"`
			}
			if err := json.Unmarshal(data, &in); err != nil || strings.TrimSpace(in.Body) == "" {
				http.Error(w, `want {"body": "...", "key": "..."}`, http.StatusBadRequest)
				return
			}
			sig = desk.Signal{Key: in.Key, Body: in.Body}
		}
		if sig.Body == "" {
			http.Error(w, "empty event", http.StatusBadRequest)
			return
		}
		events, err := e.D.EmitMany(id, []desk.Signal{sig}, 0)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if len(events) == 0 {
			_ = json.NewEncoder(w).Encode(map[string]any{"new": false})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"new": true, "id": events[0].ID})
	})
	return mux
}
