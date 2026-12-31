package cli

import (
	"context"
	"errors"

	"github.com/sengirunners/potluck/agenttasks"
	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
)

// jobResult is --json's answer. State: exited (Exit is the command's),
// timeout (killed at --timeout, exit 124), lost (output or work was lost,
// never a pass), interrupted (Ctrl-C), failed (potluck
// could not start it; Error says why).
type jobResult struct {
	boxLost   bool // confirmed by status, even when timeout or interrupt keeps its own exit code
	takenAway bool // someone else released the box while the job ran
	unmade    bool // the acquire failed, and certainly made nothing
	unread    bool // its exit could not be read, and nothing says its box ended: its work may be there
	collected bool // that work was brought back already
	// host serves the box and size is what it stated, for a rerun (agent-task).
	host   string
	size   computeapi.RunTargetSize
	Handle string `json:"handle,omitempty"`
	Target string `json:"target,omitempty"`
	Commit string `json:"commit,omitempty"`
	PID    string `json:"pid,omitempty"`
	State  string `json:"state"`
	Exit   *int   `json:"exit,omitempty"`
	Error  string `json:"error,omitempty"`
	// Lost is how the box ended, only with state lost and only when the
	// handle's status confirmed it (lostbox.go).
	Lost           *lostBox           `json:"lost,omitempty"`
	ErrorCode      string             `json:"error_code,omitempty"`
	SetupS         *float64           `json:"setup_s,omitempty"`
	Phases         map[string]float64 `json:"phases"`
	AcquireDetails *jobAcquireDetails `json:"acquire_details,omitempty"`
	// StartDetails are seconds of named parts of the start phase (agent-task:
	// probe, proxy, prompt, secrets, spawn); they overlap start.
	StartDetails map[string]float64 `json:"start_details,omitempty"`
	// Deps are the acquire's answer for each layer asked for (--deps).
	Deps []computeapi.BoxDepsAnswer `json:"deps,omitempty"`
	// Placement is the acquire's placement receipt, when it asked for one
	// (agent-task --image-digest, --vm): present also when it failed.
	Placement *computeapi.BoxPlacementReceipt `json:"placement,omitempty"`
	Kept      bool                            `json:"kept"`
	Released  bool                            `json:"released"`
	Seconds   float64                         `json:"seconds"`
}

// code is the command's exit code for r.
func (r jobResult) code() int {
	switch {
	case r.State == "lost" && r.Exit != nil && *r.Exit != 0:
		// The box went after the command exited. Keep its failure code.
		return *r.Exit
	case r.State == "exited" && r.Exit != nil:
		return *r.Exit
	case r.State == "timeout":
		return 124
	case r.State == "interrupted":
		return 130
	}
	return 1
}

var errInterrupted = errors.New("interrupted before the command started")

// stopped is r for an error before the command ran: on Ctrl-C it is
// interrupted (exit 130), whatever the cut-off step said.
func (r jobResult) stopped(ctx context.Context, err error) (jobResult, error) {
	if ctx.Err() != nil {
		r.State = "interrupted"
		return r, errInterrupted
	}
	return r, err
}

// failureCode uses typed causes, never human-readable messages. No fitting
// machine while the pool's list is still filling is unavailable, not
// no_target: asked again in a moment, one may fit.
func failureCode(err error) string {
	var noTarget *computeclient.NoTarget
	if errors.As(err, &noTarget) {
		if noTarget.Filling {
			return api.CodeUnavailable
		}
		return "no_target"
	}
	var unplaced *agenttasks.PlacementError
	if errors.As(err, &unplaced) {
		return "placement"
	}
	var e *api.Error
	if errors.As(err, &e) {
		return e.Code
	}
	return ""
}
