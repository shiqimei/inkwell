// Package engine keeps a desk alive: it keeps the watchers' processes running, takes ingest requests, follows runs,
// and decides when to think. One process per desk runs it (a lock in .inkwell/ makes sure), either the TUI or
// `inkwell serve`.
package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/shiqimei/inkwell/internal/backend"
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
	// Bin is the inkwell executable watchers call to emit events.
	Bin string

	mu       sync.Mutex
	thinking string
	procs    map[string]*proc
	// tidied is when the engine last promoted waiting proposals and marked quiet work held.
	tidied time.Time
}

// proc is what the engine knows about one watcher's process.
type proc struct {
	address   string
	rev       string
	started   time.Time
	fails     int
	nextStart time.Time
	// stopped is a terminal the engine killed on purpose (to restart it on a new definition); its exit is not a crash.
	stopped string
}

// New returns an engine for d, logging to .inkwell/engine.log.
func New(d *desk.Desk) *Engine {
	logf := io.Discard
	if err := os.MkdirAll(filepath.Dir(d.StatePath("x")), 0o755); err == nil {
		if f, err := os.OpenFile(d.StatePath("engine.log"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644); err == nil {
			logf = f
		}
	}
	bin, err := os.Executable()
	if err != nil {
		bin = "inkwell"
	}
	return &Engine{D: d, KB: Bundle(d), Log: log.New(logf, "", log.LstdFlags), Bin: bin, procs: map[string]*proc{}}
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

// Run holds the desk's engine lock and works until ctx ends. Watcher processes keep running in hc when the engine
// stops; the next engine adopts them.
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
	if err := e.Supervise(ctx, watchers); err != nil {
		e.Log.Printf("supervise: %v", err)
	}
	if time.Since(e.tidied) >= time.Minute {
		e.tidied = time.Now()
		e.Tidy()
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
	return w.Kind == desk.KindProcess && (w.Status == desk.WatcherActive || w.Status == desk.WatcherTrial)
}

// TerminalName is the hc name of a watcher's process.
func TerminalName(d *desk.Desk, id string) string { return "iw-" + d.ID[:6] + "-" + id }

func backoff(fails int) time.Duration {
	d := 30 * time.Second
	for i := 1; i < fails && d < 30*time.Minute; i++ {
		d *= 2
	}
	return min(d, 30*time.Minute)
}

// Supervise makes the watchers' processes match the watcher set: start what should run, restart what crashed
// (with backoff, and an event saying how it ended), restart what was redefined, stop what was retired.
func (e *Engine) Supervise(ctx context.Context, watchers []desk.WatcherView) error {
	b := e.D.Backend
	stop, canStop := b.(backend.Stopper)
	terms, err := b.List(ctx, map[string]string{"inkwell.desk": e.D.ID, "inkwell.kind": "watcher"})
	if err != nil {
		return err
	}
	live := map[string]backend.Terminal{}
	var finished []backend.Terminal
	for _, t := range terms {
		if t.State == "live" {
			live[t.Name] = t
		} else {
			finished = append(finished, t)
		}
	}
	want := map[string]desk.Watcher{}
	for _, w := range watchers {
		if running(w.Watcher) {
			want[TerminalName(e.D, w.ID)] = w.Watcher
		}
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	// How each finished process ended is news for the next pass; then it makes room for a restart.
	for _, t := range finished {
		id := strings.TrimPrefix(t.Name, "iw-"+e.D.ID[:6]+"-")
		if p := e.proc(id); p.stopped == t.Address {
			p.stopped = ""
		} else if w, ok := want[t.Name]; ok {
			// Crashing again soon after a start backs off further; a process that ran for a while starts over.
			if !p.started.IsZero() && time.Since(p.started) < 10*time.Minute {
				p.fails++
			} else {
				p.fails = 1
			}
			p.nextStart = time.Now().Add(backoff(p.fails))
			code := "unknown"
			if t.ExitCode != nil {
				code = fmt.Sprint(*t.ExitCode)
			}
			tail, _ := b.Screen(ctx, t.Address, 15)
			tail = strings.TrimSpace(tail)
			if len(tail) > 1500 {
				tail = tail[len(tail)-1500:]
			}
			body := fmt.Sprintf("watcher %s stopped (exit %s); restarting in %s. Last output: %s", w.ID, code, backoff(p.fails), tail)
			if _, err := e.D.EmitMany(w.ID, []desk.Signal{{Key: "exit:" + t.Address, Body: body}}, 0); err != nil {
				e.Log.Printf("watcher %s: %v", w.ID, err)
			}
		}
		if canStop {
			_ = stop.Remove(ctx, t.Address)
		}
	}

	for name, w := range want {
		p := e.proc(w.ID)
		if t, ok := live[name]; ok {
			if p.address != t.Address {
				// A process from an earlier engine: adopt it as the current definition.
				p.address, p.rev, p.started = t.Address, w.Rev, time.Now()
			}
			if p.rev != w.Rev && canStop {
				e.Log.Printf("watcher %s redefined; restarting", w.ID)
				_ = stop.Kill(ctx, t.Address)
				p.stopped, p.nextStart = t.Address, time.Time{}
			}
			continue
		}
		if time.Now().Before(p.nextStart) {
			continue
		}
		t, err := e.start(ctx, w, name)
		if err != nil {
			p.fails++
			p.nextStart = time.Now().Add(backoff(p.fails))
			e.Log.Printf("watcher %s: start: %v", w.ID, err)
			continue
		}
		p.address, p.rev, p.started = t.Address, w.Rev, time.Now()
		e.Log.Printf("watcher %s started in %s", w.ID, t.Address)
	}

	if canStop {
		for name, t := range live {
			if _, ok := want[name]; !ok {
				e.Log.Printf("watcher terminal %s (%s) is no longer wanted; stopping", name, t.Address)
				_ = stop.Kill(ctx, t.Address)
			}
		}
	}
	return nil
}

func (e *Engine) proc(id string) *proc {
	p, ok := e.procs[id]
	if !ok {
		p = &proc{}
		e.procs[id] = p
	}
	return p
}

// Env is what a watcher's process gets to report events: the inkwell binary and its own name, so
// `$INKWELL emit $INKWELL_WATCHER <text>` (or lines on stdin with `-`) is all it needs.
func (e *Engine) Env(w desk.Watcher) []string {
	env := []string{
		"INKWELL=" + e.Bin,
		"INKWELL_DESK=" + e.D.Dir,
		"INKWELL_WATCHER=" + w.ID,
		"INKWELL_WATCHER_DIR=" + e.D.WatcherDir(w.ID),
		"INKWELL_WORKDIR=" + e.D.Workdir(),
	}
	if e.D.Config.Listen != "" {
		env = append(env, "INKWELL_INGEST=http://"+e.D.Config.Listen+"/v1/ingest/"+w.ID)
	}
	return env
}

func (e *Engine) start(ctx context.Context, w desk.Watcher, name string) (backend.Terminal, error) {
	dir := e.D.WatcherDir(w.ID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return backend.Terminal{}, err
	}
	argv := append([]string{"env"}, e.Env(w)...)
	argv = append(argv, "bash", "-c", w.Spec["command"])
	return e.D.Backend.Start(ctx, backend.Spec{
		Name:    name,
		Workdir: dir,
		Argv:    argv,
		Labels:  map[string]string{"inkwell.desk": e.D.ID, "inkwell.kind": "watcher", "inkwell.watcher": w.ID},
	})
}

// Handler serves POST /v1/ingest/<watcher>: the HTTP form of inkwell emit, for watchers on other machines and for
// webhooks. The body is JSON {"body", "key"?} or plain text (one event).
func (e *Engine) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/ingest/{watcher}", func(w http.ResponseWriter, r *http.Request) {
		if tok := e.D.Config.IngestToken; tok != "" && r.Header.Get("Authorization") != "Bearer "+tok {
			http.Error(w, "bad token", http.StatusUnauthorized)
			return
		}
		id := r.PathValue("watcher")
		ok := false
		if views, err := e.D.Watchers(); err == nil {
			for _, v := range views {
				if v.ID == id && running(v.Watcher) {
					ok = true
				}
			}
		}
		if !ok {
			http.Error(w, "no running watcher "+id, http.StatusNotFound)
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

// Tidy marks done work held when nothing came back about it for holdAfter, and promotes waiting proposals while
// today's budget has room.
func (e *Engine) Tidy() {
	if held, err := e.D.HoldQuiet(desk.Duration(e.D.Config.HoldAfter, 72*time.Hour)); err != nil {
		e.Log.Printf("hold: %v", err)
	} else if len(held) > 0 {
		e.Log.Printf("held (quiet): %v", held)
	}
	if promoted, err := e.D.Promote(e.D.Config.Budget); err != nil {
		e.Log.Printf("promote: %v", err)
	} else if len(promoted) > 0 {
		e.Log.Printf("promoted from waiting: %v", promoted)
	}
}
