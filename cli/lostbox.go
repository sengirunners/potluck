package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/sengirunners/potluck/boxpush"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/vmhost"
)

// lostBox is a box that ended under its job, as its handle's status says:
// nobody released it.
type lostBox struct {
	State   string `json:"state"`              // lost, reclaimed or expired
	Code    string `json:"code,omitempty"`     // the handle's why_code
	Why     string `json:"why,omitempty"`      // the handle's why
	LimitMB int    `json:"limit_mb,omitempty"` // the handle's limit_mb
}

// lostBoxWait and lostJobWait bound lostBoxOf: a machine that does not answer
// keeps a job's end no longer than this. A job that is lost already waits past
// the time its host may take to read why the box ended, since releasing the
// handle then drops the answer for good. An exit, or a failed copy, that may
// have nothing to do with the box is held only briefly.
const (
	lostBoxWait = 2 * time.Second
	lostJobWait = vmhost.EndReadWait + 2*time.Second
)

// lostBoxOf asks the handle's status whether bx ended under its job, nil when
// it did not or nobody could say. It asks again for up to wait: a
// command in a box that dies fails a moment before the host records the end.
func lostBoxOf(ctx context.Context, c *client.Client, bx acquiredBox, wait time.Duration) *lostBox {
	return boxEndOf(ctx, c, bx, wait).lost
}

// boxEnd is what a box's status said last; the zero value: nothing.
type boxEnd struct {
	lost     *lostBox // it ended under its job
	released bool     // it ended by someone's release, not the job's
	up       bool     // it has not ended
	refused  bool     // its status is refused for good: an unknown handle, no access
}

func (e boxEnd) known() bool { return e.lost != nil || e.released }

// boxEndOf is lostBoxOf, and says too when the box was released, by someone
// else while the job still held it, or was still up at the end of wait.
func boxEndOf(ctx context.Context, c *client.Client, bx acquiredBox, wait time.Duration) (e boxEnd) {
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	for {
		now, err := boxEndNow(ctx, c, bx)
		if ctx.Err() == nil || now.known() { // a call cut off by the end of wait says nothing new
			e = now
		}
		if e.known() || err != nil && !boxpush.Transient(err) {
			return e
		}
		select {
		case <-ctx.Done():
			return e
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// boxEndNow asks the status once.
func boxEndNow(ctx context.Context, c *client.Client, bx acquiredBox) (boxEnd, error) {
	h, err := computeclient.RunTargetStatus(ctx, c, bx.target, bx.id)
	switch {
	case err != nil:
		final := !boxpush.Transient(err) && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled)
		return boxEnd{refused: final}, err
	case h.Handle != bx.handle:
		return boxEnd{}, api.Errorf(api.CodeNotFound, "%s answered for %s", h.Handle, bx.handle)
	}
	switch h.State {
	case "lost", "reclaimed", "expired":
		return boxEnd{lost: &lostBox{State: h.State, Code: h.WhyCode, Why: h.Why, LimitMB: h.LimitMB}}, nil
	case "released", "ended":
		return boxEnd{released: true}, nil
	}
	return boxEnd{up: h.State == "ready" || h.State == "running"}, nil
}

// String is how it ended: "lost (the box was killed: out of memory)".
func (l *lostBox) String() string {
	if l.Why == "" {
		return l.State
	}
	return l.State + " (" + l.Why + ")"
}

// explain is err with how the box ended, unless err already says why.
func (l *lostBox) explain(err error, sid string) error {
	switch {
	case err == nil:
		return fmt.Errorf("sandbox %s was %s while the command ran", sid, l)
	case l.Why != "" && strings.Contains(err.Error(), l.Why):
		return err
	}
	return fmt.Errorf("%w; sandbox %s was %s", err, sid, l)
}

// lostTo is r once status confirmed its box ended. A timeout or an interrupt
// keeps its own state, and then names no lost box.
func (r jobResult) lostTo(l *lostBox) jobResult {
	r.boxLost = true
	if r.State == "exited" {
		r.State = "lost"
	}
	if r.State == "lost" {
		r.Lost = l
	}
	return r
}

// killed says r's command ended with a signal's exit (128 and up), which is
// also what a command shows when its box dies under it.
func (r jobResult) killed() bool { return r.State == "exited" && r.Exit != nil && *r.Exit >= 128 }
