package desk

// Event is one observation from one watcher.
type Event struct {
	ID      string   `json:"id"`
	Watcher string   `json:"watcher"`
	At      string   `json:"at"`
	Key     string   `json:"key"`
	Body    string   `json:"body"`
	Refs    []string `json:"refs,omitempty"`
}

// Watcher kinds. request and runs are built in. Every other watcher is a process: a program the agent wrote, in any
// language, that inkwell keeps running and that reports events through the ingest interface (inkwell emit or HTTP).
// inkwell owns no monitoring logic of its own.
const (
	KindRequest = "request"
	KindRuns    = "runs"
	KindProcess = "process"
)

// Watcher keeps looking at one part of the world and reports events.
type Watcher struct {
	ID   string `json:"id"`
	Kind string `json:"kind"`
	// Spec holds "command": the shell command that starts the process, run in the watcher's directory.
	Spec    map[string]string `json:"spec,omitempty"`
	Purpose string            `json:"purpose"`
	By      string            `json:"by"`
	Status  string            `json:"status"`
	// Rev changes whenever the watcher is (re)defined, so the engine knows to restart its process.
	Rev string `json:"rev,omitempty"`
}

// builtin are the watchers every desk has. They cannot be retired.
var builtin = []Watcher{
	{ID: "request", Kind: KindRequest, Purpose: "The owner's own requests: accepted at 100%, straight to a run.", By: "inkwell", Status: "active"},
	{ID: "runs", Kind: KindRuns, Purpose: "Every agent run's progress and result, so inkwell sees its own work.", By: "inkwell", Status: "active"},
}

type watcherRecord struct {
	Kind    string   `json:"kind"` // "defined" or "status"
	At      string   `json:"at"`
	Watcher *Watcher `json:"watcher,omitempty"`
	ID      string   `json:"id,omitempty"`
	Status  string   `json:"status,omitempty"`
}

// Proposal kinds.
const (
	ProposalWork    = "work"
	ProposalWatcher = "watcher"
)

// Proposal statuses.
const (
	Proposed = "proposed"
	Accepted = "accepted"
	Rejected = "rejected"
	Running  = "running"
	Done     = "done"
	Failed   = "failed"
	// Recurred is a done proposal whose problem came back: new events were attached to it. It is open again.
	Recurred = "recurred"
	// Held is a done proposal whose fix held: its check passed, or nothing about it came back for a while.
	Held = "held"
	// Waiting is a proposal over today's budget: filed, ranked, and offered to the owner when there is room.
	Waiting = "waiting"
)

// Blame says what a rejection counts against: "this kind of thing doesn't matter" is the watcher's fault, "the fix is
// wrong" is the proposal's. Only watcher blame lowers a watcher's acceptance.
const (
	BlameWatcher  = "watcher"
	BlameProposal = "proposal"
)

// Watcher statuses.
const (
	WatcherTrial   = "trial"
	WatcherActive  = "active"
	WatcherRetired = "retired"
)

// Watcher change actions, carried by watcher proposals.
const (
	ChangeCreate = "create"
	ChangeTune   = "tune"
	ChangeRetire = "retire"
)

// WatcherChange is what a watcher proposal does when accepted.
type WatcherChange struct {
	Action  string  `json:"action"`
	Watcher Watcher `json:"watcher"`
	// Files are written into the watcher's directory when the change is accepted: the program itself.
	Files map[string]string `json:"files,omitempty"`
}

// Proposal is a piece of work the owner can decide on at a glance and an agent can start on.
type Proposal struct {
	ID       string   `json:"id"`
	Kind     string   `json:"kind"`
	Events   []string `json:"events"`
	Watchers []string `json:"watchers"`
	Title    string   `json:"title"`
	Why      string   `json:"why,omitempty"`
	Task     string   `json:"task"`
	Check    string   `json:"check,omitempty"`
	// Agent names the backend agent to run it on; empty means the desk default.
	Agent string `json:"agent,omitempty"`
	// Change is set on watcher proposals.
	Change *WatcherChange `json:"change,omitempty"`
}

type proposalRecord struct {
	Kind     string    `json:"kind"` // "proposed", "status" or "attached"
	At       string    `json:"at"`
	Proposal *Proposal `json:"proposal,omitempty"`
	ID       string    `json:"id,omitempty"`
	Status   string    `json:"status,omitempty"`
	Note     string    `json:"note,omitempty"`
	By       string    `json:"by,omitempty"`
	// Events and Watchers are set on "attached": more signal for the same proposal.
	Events   []string `json:"events,omitempty"`
	Watchers []string `json:"watchers,omitempty"`
	// Blame is set on "blame" records; Rank on "rank" records (lower comes first).
	Blame string `json:"blame,omitempty"`
	Rank  int    `json:"rank,omitempty"`
}

// Open reports whether the owner can still decide on the item.
func (it Item) Open() bool { return it.Status == Proposed || it.Status == Recurred }

// Decidable reports whether the owner may accept or reject it: open, or waiting for room in the budget.
func (it Item) Decidable() bool { return it.Open() || it.Status == Waiting }

// FromRequest reports whether the item is the owner's own request.
func (it Item) FromRequest() bool { return it.ByRequest }

// Item is a proposal with where it stands now.
type Item struct {
	Proposal
	Status  string
	Note    string
	Created string
	Updated string
	// Decided is true once the owner (or the request watcher) accepted or rejected it.
	Decided  bool
	Accepted bool
	// Surfaced is when it was first put in front of the owner (filed as proposed, or promoted from waiting).
	Surfaced string
	// Rank orders waiting and open proposals; lower comes first. Default: filing order.
	Rank int
	// Blame is what its rejection counts against (BlameWatcher or BlameProposal); empty until classified.
	Blame string
	// DecidedAt is when the owner decided.
	DecidedAt string
	// DoneAt is when its run finished.
	DoneAt string
	// ByRequest is true for the owner's own requests, which the request watcher accepts on their behalf.
	ByRequest bool
}

// Run is one agent working on one proposal in one terminal.
type Run struct {
	ID       string `json:"id"`
	Proposal string `json:"proposal"`
	Agent    string `json:"agent"`
	Terminal string `json:"terminal"`
	Name     string `json:"name"`
	Workdir  string `json:"workdir"`
}

type runRecord struct {
	Kind  string `json:"kind"` // "started" or "state"
	At    string `json:"at"`
	Run   *Run   `json:"run,omitempty"`
	ID    string `json:"id,omitempty"`
	State string `json:"state,omitempty"`
	Turn  int    `json:"turn,omitempty"`
	Exit  *int   `json:"exit,omitempty"`
}

// Run states, from what hc reports.
const (
	RunStarting = "starting"
	RunWorking  = "working"
	RunBlocked  = "blocked"
	RunDone     = "done"
	RunError    = "error"
	RunExited   = "exited"
	RunFailed   = "failed"
	RunGone     = "gone"
)

// RunView is a run with its latest state.
type RunView struct {
	Run
	State   string
	Turn    int
	Exit    *int
	Started string
	Updated string
}

// Score is one watcher's record with the owner.
type Score struct {
	Proposals int
	Accepted  int
	// Rejected counts rejections blamed on the watcher (or not classified yet): "doesn't matter".
	Rejected int
	// BadFix counts rejections blamed on the proposal: the signal was real, the fix was wrong.
	BadFix int
	Open   int
	// Held and Recurred are outcomes of accepted work: the fix held, or the problem came back.
	Held     int
	Recurred int
}

// Acceptance is accepted over accepted plus watcher-blamed rejections, and whether there is anything to rate.
func (s Score) Acceptance() (int, bool) {
	n := s.Accepted + s.Rejected
	if n == 0 {
		return 0, false
	}
	return s.Accepted * 100 / n, true
}

// WatcherView is a watcher with its scoreboard row.
type WatcherView struct {
	Watcher
	Score Score
}
