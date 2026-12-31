package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
)

// A call the pool answers unavailable is sent again, a second apart and then
// twice as long each time up to awayPauseMost, until it is answered or the pool
// has not answered for jobAwayFor; any other answer is final. Calls one after
// another wait out one outage once, and an answer to another call does not
// make one caller wait longer. nil waits for nothing.
func TestAwayWait(t *testing.T) {
	away := fmt.Errorf("exec: %w", api.Errorf(api.CodeUnavailable, "home unreachable"))
	refused := api.Errorf(api.CodeForbidden, "not yours")
	// calls answers errs in turn, then nil.
	calls := func(errs ...error) (func(context.Context) error, *int) {
		n := 0
		return func(context.Context) error {
			n++
			if n <= len(errs) {
				return errs[n-1]
			}
			return nil
		}, &n
	}
	var said []string
	w := &awayWait{say: func(l string) { said = append(said, l) }}
	ctx := context.Background()

	slept := fakeRoomClock(t)
	f, n := calls(away, away, away)
	if err := w.do(ctx, f); err != nil || *n != 4 || !slices.Equal(*slept, []time.Duration{time.Second, 2 * time.Second, 4 * time.Second}) || len(said) != 2 {
		t.Fatalf("back after three: %v, %d calls, slept %v, said %q", err, *n, *slept, said)
	}

	slept = fakeRoomClock(t)
	f, n = calls(away, refused)
	if err := w.do(ctx, f); !errors.Is(err, refused) || *n != 2 || len(*slept) != 1 {
		t.Fatalf("a refusal: %v, %d calls, slept %v", err, *n, *slept)
	}

	// Away for good: the first call waits jobAwayFor, the next one not again.
	slept = fakeRoomClock(t)
	f, n = calls(slices.Repeat([]error{away}, 1000)...)
	if err := w.do(ctx, f); !api.IsCode(err, api.CodeUnavailable) || clockSince(*slept) < jobAwayFor || clockSince(*slept) > jobAwayFor+awayPauseMost || slices.Max(*slept) != awayPauseMost {
		t.Fatalf("away: %v after %v (%v)", err, clockSince(*slept), *slept)
	}
	before := *n
	if err := w.do(ctx, f); !api.IsCode(err, api.CodeUnavailable) || *n != before+1 {
		t.Fatalf("away still: %v, %d more calls", err, *n-before)
	}
	if w.again(nil, time.Time{}); !w.since.IsZero() {
		t.Fatal("an answer did not end the outage")
	}

	// Another caller's answer starts the outage anew, not this caller's wait.
	slept = fakeRoomClock(t)
	first := clockNow()
	for range 3 {
		w.again(away, first)
		_ = clockSleep(ctx, 2*time.Minute)
		w.again(nil, time.Time{}) // another call got through
	}
	if w.again(away, first) {
		t.Errorf("a caller away for %v is asked to wait on", clockSince(*slept))
	}

	// A context's end is no answer; Ctrl-C stops the wait.
	w.again(away, time.Time{})
	if w.again(context.Canceled, time.Time{}); w.since.IsZero() {
		t.Error("a cancelled call ended the outage")
	}
	cctx, cancel := context.WithCancel(ctx)
	roomSleep = func(ctx context.Context, d time.Duration) error { cancel(); return ctx.Err() }
	f, n = calls(away, away)
	if err := w.do(cctx, f); !api.IsCode(err, api.CodeUnavailable) || *n != 1 {
		t.Errorf("Ctrl-C: %v after %d calls", err, *n)
	}

	var none *awayWait
	f, n = calls(away)
	if err := none.do(ctx, f); err == nil || *n != 1 || none.limit() != 0 {
		t.Errorf("nil: %v after %d calls", err, *n)
	}
}

// clockSince is how long the fake clock went on through slept.
func clockSince(slept []time.Duration) (d time.Duration) {
	for _, s := range slept {
		d += s
	}
	return d
}

// Once a task is cancelled, bringing its work back and ending its sandbox
// keep to the bounds a cancel promises, whatever the wait for a pool allows.
// Only agent-task's sandbox is asked a lease longer than run's, one that
// leaves agentTaskKeptFor once the task gives up on its pool.
func TestAwayBounds(t *testing.T) {
	live := context.Background()
	cancelled, cancel := context.WithCancel(live)
	cancel()
	task, run := boxJobOptions{away: &awayWait{}}, boxJobOptions{}
	for _, tc := range []struct {
		name      string
		got, want time.Duration
	}{
		{"collect", task.collectFor(live), jobCollectFor + jobAwayFor},
		{"collect, cancelled", task.collectFor(cancelled), jobCollectFor},
		{"collect, run", run.collectFor(live), jobCollectFor},
		{"release", task.releaseFor(live), max(runReleaseFor, jobAwayFor)},
		{"release, cancelled", task.releaseFor(cancelled), runReleaseFor},
		{"release, run", run.releaseFor(live), runReleaseFor},
		{"run's lease", run.shortLease(), 5 * time.Minute},
		{"agent-task's lease", (boxJobOptions{leaseFor: agentTaskLease()}).shortLease(), jobAwayFor + runRenewEvery + 10*time.Minute},
	} {
		if tc.got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, tc.got, tc.want)
		}
	}
}

// A rerun waits for a pool that does not answer its placement, and for one
// whose machines are still being listed after a restart; not for a wait for
// room that ended or a machine not in the pool. A list still filling is
// unavailable to the caller, not no_target, which it takes as final.
func TestPlacingAway(t *testing.T) {
	filling := &computeclient.NoTarget{Err: api.Errorf(api.CodeUnavailable, "no machine in this pool has listed a sandbox it shares yet"), Filling: true}
	none := &computeclient.NoTarget{Err: api.Errorf(api.CodeUnavailable, "no shared machine fits this sandbox")}
	for _, tc := range []struct {
		name string
		err  error
		away bool
		code string
	}{
		{"home away", fmt.Errorf("place: %w", api.Errorf(api.CodeUnavailable, "home unreachable (HTTP 530)")), true, "unavailable"},
		{"still filling", filling, true, "unavailable"},
		{"no machine fits", none, false, "no_target"},
		{"full", &computeclient.NoTarget{Err: noRoomOn("a")}, false, "no_target"},
		{"no room", noRoomOn("a"), false, "unavailable"},
		{"refused", api.Errorf(api.CodeForbidden, "not yours"), false, "forbidden"},
		{"refused by its driver", api.Errorf(api.CodeUnavailable, "the driver refused").WithData(computeapi.AcquireRefused{Reason: computeapi.RefusedDriver}), false, "unavailable"},
	} {
		if got, code := placingAway(tc.err), failureCode(tc.err); got != tc.away || code != tc.code {
			t.Errorf("%s: away %t, code %q", tc.name, got, code)
		}
	}
}

// A rerun's acquire whose answer was lost (the pool did not answer) is asked
// again under its request id while the pool does not answer, and the sandbox
// it made is ended, so a rerun placed again holds one sandbox, never two. The
// first run asks once, as before.
func TestRerunEndsWhatALostAcquireMade(t *testing.T) {
	quiet := api.Errorf(api.CodeUnavailable, "home https://pool.example.com unreachable (HTTP 530)")
	start := func(context.Context, acquiredBox) (string, error) { return "", errors.New("not reached") }
	for _, tc := range []struct {
		name     string
		wait     *awayWait
		asked    []string
		released bool
	}{
		{"a rerun", &awayWait{}, []string{"acquire small", "acquire small", "acquire small", "acquire small", "release small"}, true},
		{"the first run", nil, []string{"acquire small", "acquire small"}, false},
	} {
		fakeRoomClock(t)
		d := &prepDaemon{onlySmall: true, fail: map[int]*api.Error{1: quiet, 2: quiet, 3: quiet}}
		o := boxJobOptions{timeout: time.Minute, out: io.Discard, errw: io.Discard, placeAway: tc.wait}
		r, err := boxJob(context.Background(), client.WithHandler(d), o, jobResult{}, start)
		if !api.IsCode(err, api.CodeUnavailable) || r.Released != tc.released || r.unmade != tc.released || !slices.Equal(d.seen(), tc.asked) {
			t.Errorf("%s: %+v %v, asked %q", tc.name, r, err, d.seen())
		}
		for _, a := range d.asks {
			if a.RequestID != d.asks[0].RequestID {
				t.Errorf("%s: asked under %s and %s", tc.name, d.asks[0].RequestID, a.RequestID)
			}
		}
	}
}
