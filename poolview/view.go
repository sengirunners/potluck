// Package poolview is one read of a pool: its machines, its sandboxes and
// its GitHub jobs, already joined (docs/pool-view.md). The view is a
// contract that only grows: a field is never renamed, removed or given
// another meaning, so any monitor or harness can read it without copying
// Potluck's own rules. Its parts come from the services that own them: run
// targets (bindings, adverts, live boxes) and the runner broker (jobs); the
// view keeps nothing of its own.
//
// An output format is one small adapter over the view (Formats): JSON is the
// view itself, Prometheus text the first other. A part that is not known is
// left out and named in Unknown, never shown as empty or zero.
package poolview

import (
	"encoding/json"
	"time"
)

// Version is the view's version. It changes only if a field had to change
// its meaning, which the contract rules out; new fields do not change it.
const Version = 1

// Job phases (Job.Phase): one small set a stranger can use. The broker's own
// state is kept beside it as detail (Job.State).
const (
	// JobQueued: GitHub has it waiting for a runner; the pool serves it, or
	// a box boots for it.
	JobQueued = "queued"
	// JobRunning: a box of the pool runs it.
	JobRunning = "running"
	// JobEnded: GitHub ended it; Conclusion says how.
	JobEnded = "ended"
	// JobFailed: the pool gave up serving it, or the box it ran on was
	// taken back or lost, and GitHub has not ended it yet. Why says why.
	JobFailed = "failed"
	// JobUnknown: the broker does not know where it stands (a job it does
	// not serve, one GitHub runs elsewhere, or a row from before it kept
	// these facts).
	JobUnknown = "unknown"
)

// JobPhases are the phases, in the order a reader lists them.
var JobPhases = []string{JobQueued, JobRunning, JobFailed, JobEnded, JobUnknown}

// Sandbox states (Sandbox.State).
const (
	SandboxStarting = "starting" // asked for; its box is being made
	SandboxRunning  = "running"  // its box runs
	SandboxStopped  = "stopped"  // a kept disk; no VM runs
)

// SandboxStates are the states, in the order a reader lists them.
var SandboxStates = []string{SandboxStarting, SandboxRunning, SandboxStopped}

// View is a pool as the caller may see it, at one moment.
type View struct {
	Version int `json:"version"`
	// Pool is the pool's name (its project's slug).
	Pool string `json:"pool"`
	// At is when the view was read (RFC 3339, UTC).
	At string `json:"at"`
	// Filling: the pool's machine started under a minute ago, so a machine
	// that is up may not have been heard from yet.
	Filling bool `json:"filling,omitempty"`
	// Machines are the machines that lend boxes to the pool, up or not,
	// sorted by name. Absent when not known (Unknown says why): never an
	// empty list then (MarshalJSON).
	Machines []Machine `json:"machines"`
	// Sandboxes are the live sandboxes the caller may see, newest first.
	// Absent when not known.
	Sandboxes []Sandbox `json:"sandboxes"`
	// Jobs are the pool's GitHub jobs the caller may read: every one queued,
	// running or failed, then those that ended in the last hour and each
	// machine's newest EndedPerMachine of the last EndedPerMachineWithin,
	// newest change first. Absent when not known.
	Jobs []Job `json:"jobs"`
	// JobCounts counts Jobs by phase. Absent when Jobs is not known.
	JobCounts *JobCounts `json:"job_counts,omitempty"`
	// Unknown names each part the view could not read, one line each
	// ("jobs: ..."). A reader shows these as unknown, never as none.
	Unknown []string `json:"unknown,omitempty"`
}

// Machine is one machine that lends boxes to the pool.
type Machine struct {
	Name string `json:"name"`
	// Up: the pool's machine heard from it in the last minute (its own
	// boxes: always). A machine that is down lends nothing now.
	Up bool `json:"up"`
	// Class is how far the pool trusts it: trusted or public ("" not known).
	Class string `json:"class,omitempty"`
	// Boxes are the box bindings it lends, sorted by target.
	Boxes []Box `json:"boxes"`
	// State is its host switch's word for new work: accepting, holding,
	// draining or closed ("" not known: a driver with no switch, or down).
	State string `json:"state,omitempty"`
	// Refusing is set while its admission controller refuses new work.
	Refusing *Refusal `json:"refusing,omitempty"`
}

// Box is one box binding a machine lends.
type Box struct {
	// Target is the binding's name in the pool: what a sandbox's or a job's
	// Target says.
	Target string `json:"target"`
	// Size and the rest describe its one box size ("" or 0: not known).
	Size     string `json:"size,omitempty"`
	OS       string `json:"os,omitempty"`
	CPU      int    `json:"cpu,omitempty"`
	MemoryMB int    `json:"memory_mb,omitempty"`
	// Available: a new box may be had now; nil when not known.
	Available *bool `json:"available,omitempty"`
	// Why is why it is not available, or why it is not known.
	Why string `json:"why,omitempty"`
	// Slots are its boxes at once; nil when its driver does not say.
	Slots *Slots `json:"slots,omitempty"`
}

// Slots are how many boxes of an OS a machine runs at once, and how many
// more may start now.
type Slots struct {
	OS    string `json:"os"`
	Total int    `json:"total"`
	Free  int    `json:"free"`
}

// Refusal is a machine's admission controller saying it has no room.
type Refusal struct {
	// Reason is the controller's words (one line, at most 400 bytes).
	Reason string `json:"reason"`
	// Until is when it said to ask again; Since when this run of refusals
	// began (RFC 3339, UTC).
	Until string `json:"until"`
	Since string `json:"since,omitempty"`
	// Pushed is how many times Until came and a refusal named a later one:
	// growing means "not while that work lasts".
	Pushed int `json:"pushed"`
}

// Sandbox is one live sandbox.
type Sandbox struct {
	// Handle is the sandbox's handle (box:<target>/<id>); absent while it
	// is starting and its driver has not answered yet.
	Handle string `json:"handle,omitempty"`
	// RequestID is the acquire's request id as the target's handle list
	// shows it: two sandboxes starting on one target, neither with a handle
	// yet, are told apart by it.
	RequestID string `json:"request_id,omitempty"`
	Target    string `json:"target"`
	Machine   string `json:"machine"`
	// Size is its box size ("" not known).
	Size string `json:"size,omitempty"`
	// State is starting, running or stopped; Detail the run target's own
	// state (acquiring, ready, running, stopped).
	State  string `json:"state"`
	Detail string `json:"detail"`
	// Persist: stopping it keeps its disk.
	Persist bool `json:"persist,omitempty"`
	// Area is the pool area it was made in ("" the whole pool).
	Area string `json:"area,omitempty"`
	// Holder is the address that holds it.
	Holder string `json:"holder"`
	// Created and ExpiresAt are RFC 3339; a stopped sandbox's disk is
	// deleted at ExpiresAt.
	Created   string `json:"created,omitempty"`
	ExpiresAt string `json:"expires_at,omitempty"`
	// StartedAt is when its box last started: made, or started again after
	// a stop (RFC 3339). Absent while it is starting.
	StartedAt string `json:"started_at,omitempty"`
	// Job is the GitHub job the box serves (it is a runner's: the job's
	// Sandbox names it), when the view lists that job: a reader counts the
	// box once, as the job's.
	Job int64 `json:"job_id,omitempty"`
}

// Job is one GitHub job of the pool.
type Job struct {
	ID int64 `json:"id"`
	// Phase is one of JobPhases.
	Phase string `json:"phase"`
	// State is the broker's own state (waiting, serving, running, done,
	// failed, ignored, taken, lost): detail, which may grow.
	State string `json:"state"`
	// Why is the broker's reason: what it waits for, why it gave up.
	Why string `json:"why,omitempty"`
	// Repo is owner/name; Run its workflow run.
	Repo string `json:"repo"`
	Run  int64  `json:"run_id"`
	// Name and Workflow are GitHub's names (one line, at most 200
	// characters); URL its page; RunAttempt its run's attempt.
	Name       string `json:"name,omitempty"`
	Workflow   string `json:"workflow,omitempty"`
	RunAttempt int    `json:"run_attempt,omitempty"`
	URL        string `json:"url,omitempty"`
	// Area is the pool area its GitHub account is linked to ("" the whole
	// pool).
	Area string `json:"area,omitempty"`
	// Machine and Target are the machine and box binding that run it (or
	// ran it): empty while it waits, and when not known.
	Machine string `json:"machine,omitempty"`
	Target  string `json:"target,omitempty"`
	// Size is that box's size; before it has one, the size its labels ask
	// for ("" any, or not known). OS likewise.
	Size string `json:"size,omitempty"`
	OS   string `json:"os,omitempty"`
	// Sandbox is the handle of the box that runs it, or boots for it, when
	// the view lists that box (the sandbox's Job names this job).
	Sandbox string `json:"sandbox,omitempty"`
	// QueuedAt is when the pool heard of it; StartedAt when it started on a
	// box of the pool; EndedAt when GitHub ended it; FailedAt, for a failed
	// one, when the pool last gave up on it or lost its box (RFC 3339).
	QueuedAt  string `json:"queued_at"`
	StartedAt string `json:"started_at,omitempty"`
	EndedAt   string `json:"ended_at,omitempty"`
	FailedAt  string `json:"failed_at,omitempty"`
	// Conclusion is GitHub's word for how it ended (success, failure,
	// cancelled, timed_out, skipped, ...).
	Conclusion string `json:"conclusion,omitempty"`
	// RanHere: a box of the pool ran it (true) or another runner did
	// (false); absent while not known.
	RanHere *bool `json:"ran_here,omitempty"`
}

// JobCounts counts the jobs of the view by phase. Queued, Running and
// Failed count every such job the caller may read; Ended those in Jobs that
// ended in the last EndedWithin (not each machine's older ones).
type JobCounts struct {
	Queued  int `json:"queued"`
	Running int `json:"running"`
	Failed  int `json:"failed"`
	Ended   int `json:"ended"`
	Unknown int `json:"unknown"`
	// OldestQueuedAt is when the job queued longest was heard of (RFC
	// 3339); absent with none queued.
	OldestQueuedAt string `json:"oldest_queued_at,omitempty"`
	// Truncated: there were more open jobs than the view reads (MaxOpenJobs),
	// so the counts are at least these.
	Truncated bool `json:"truncated,omitempty"`
}

// MaxOpenJobs bounds the queued, running and failed jobs one view reads;
// MaxEndedJobs the ended ones of the last EndedWithin. Beside those, each
// machine's newest EndedPerMachine ended jobs of the last
// EndedPerMachineWithin are listed, at most EndedPerMachine *
// MaxEndedMachines of them (the newest), so a quiet machine still shows
// what it ran.
const (
	MaxOpenJobs           = 2000
	MaxEndedJobs          = 100
	EndedPerMachine       = 5
	EndedPerMachineWithin = 24 * time.Hour
	MaxEndedMachines      = 64
)

// EventJobPhase is published on GET /v0/events when a job of a pool changes
// phase (JobPhase is its data). It is live (never stored or replayed): it
// says "read the view again", and the view is what is true.
const EventJobPhase = "dev.zm.pool.job_phase"

// JobPhase is EventJobPhase's data.
type JobPhase struct {
	Pool  string `json:"pool"`
	Job   int64  `json:"job_id"`
	Repo  string `json:"repo"`
	Name  string `json:"name,omitempty"`
	From  string `json:"from"`
	Phase string `json:"phase"`
}

// MarshalJSON writes v with a part that is not known (a nil list) left out,
// and a part known to be empty as an empty list: a reader tells "none" from
// "not known" by the key alone.
func (v View) MarshalJSON() ([]byte, error) {
	type plain View // the fields, without this method
	w := struct {
		plain
		Machines  *[]Machine `json:"machines,omitempty"`
		Sandboxes *[]Sandbox `json:"sandboxes,omitempty"`
		Jobs      *[]Job     `json:"jobs,omitempty"`
	}{plain: plain(v)}
	if v.Machines != nil {
		w.Machines = &v.Machines
	}
	if v.Sandboxes != nil {
		w.Sandboxes = &v.Sandboxes
	}
	if v.Jobs != nil {
		w.Jobs = &v.Jobs
	}
	return json.Marshal(w)
}
