package runners_test

import (
	"context"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/runners"
)

// A job of another run that took job A's runner and was stopped there has A
// served again at once (reserveOwner): A's box released, A waiting again.
// The release failing once (the link not read, or read with a token the
// broker cannot act for) is a release not done: the completion, or the
// sweep, that found the taker tries again, and A is served again then, as
// when nothing failed, not when its box ends or its lease runs out (which
// would use up one of A's serves and cool its binding as a box that failed).

// ownerReleases are the releases of the owner's box: done at once, or
// failing once (the first link read within fn altered).
var ownerReleases = []struct {
	name  string
	fails int
	alter func(fn string, n int) (func() int, func())
}{
	{"released", 0, runners.FailLinkReadsIn},
	{"link not read", 1, runners.FailLinkReadsIn},
	{"link not acted for", 1, runners.UnsubscribedLinkReadsIn},
}

// servedAgain fails unless job is serving on runner, its next, having used
// up serves of its serves (as when its release did not fail) and its first
// box's binding, target, not cooling: its runner was taken, no box failed it.
func (df *doorFixture) servedAgain(t *testing.T, job int64, runner, target string, serves int) {
	t.Helper()
	ctx := context.Background()
	if j := df.jobs(t)[job]; j.State != "serving" || j.Runner != runner {
		t.Fatalf("job %d %+v, want serving on %s", job, j, runner)
	}
	if n := df.svc.Reserves(ctx, job); n != serves {
		t.Fatalf("job %d used up %d serves, want %d", job, n, serves)
	}
	if df.svc.Cooling(target) {
		t.Fatalf("binding %s cooling: no box failed job %d", target, job)
	}
}

// B (run 941) completed on A's runner, A's box guarded to run 940 and not
// re-guarded to B's run, and the completion is applied before B's in_progress
// (TestJobGrantBounceRecordedWhenCompletedComesFirst). A is served again
// promptly on a new runner, and B is re-run once. B, never served, is not
// known to be one the broker would serve, so A's serve is counted.
func TestJobGrantBounceServesTheOwnerAgainWhenItsReleaseFailsOnce(t *testing.T) {
	for _, tt := range ownerReleases {
		t.Run(tt.name, func(t *testing.T) {
			df := noReguardFixture(t)
			ctx := context.Background()
			df.served(t, 9401, 940, 1)
			target := df.jobs(t)[9401].Target
			failed, restore := tt.alter("reserveOwner", tt.fails)
			defer restore()
			df.failedOnGitHub(9411, 941)
			df.deliver(t, "workflow_job", endOn(9411, 941, "failure", 1, "potluck-a1-9401"))
			eventually(t, "A served again", func() bool {
				return df.jobs(t)[9401].Runner == "potluck-a1-9401-2" && len(df.guards()) >= 2 && df.svc.Undone(ctx) == 0
			})
			if failed() != tt.fails {
				t.Fatalf("releases of A's box failed: %d, want %d", failed(), tt.fails)
			}
			df.servedAgain(t, 9401, "potluck-a1-9401-2", target, 1)
			eventually(t, "B re-run", func() bool { return slices.Contains(df.reruns(), "job 9411") })
			time.Sleep(500 * time.Millisecond)
			if r := df.reruns(); len(r) != 1 {
				t.Fatalf("re-runs %v, want B's once", r)
			}
		})
	}
}

// B (run 940, which a grant names), never served, failed on the runner of U,
// a job no grant names on an unguarded box (endedOnGuardedBox's last case:
// GitHub is asked whether a grant names B's run, and B is recorded lost). U
// is served again promptly, using up none of its serves (a grant names B).
func TestJobGrantNeverServedTakerServesTheOwnerAgainWhenItsReleaseFailsOnce(t *testing.T) {
	for _, tt := range ownerReleases {
		t.Run(tt.name, func(t *testing.T) {
			df := newDoorFixture(t, true, grantGH)
			twoWorkflows(t, df)
			ctx := context.Background()
			df.unguardedU(t, 1)
			target := df.jobs(t)[9421].Target
			failed, restore := tt.alter("reserveOwner", tt.fails)
			defer restore()
			df.doneOnGitHub(9401, 940, "failure", "potluck-a1-9421")
			// Not applied (Undone): B's re-run waits in the inbox until its run ends.
			df.deliver(t, "workflow_job", endOn(9401, 940, "failure", 1, "potluck-a1-9421"))
			eventually(t, "U served again", func() bool {
				return df.jobs(t)[9421].Runner == "potluck-a1-9421-2" && len(df.guards()) >= 2
			})
			if failed() != tt.fails {
				t.Fatalf("releases of U's box failed: %d, want %d", failed(), tt.fails)
			}
			df.servedAgain(t, 9421, "potluck-a1-9421-2", target, 0)
			if why, bounced := df.svc.LostWhy(ctx, 9401); !bounced || !strings.Contains(why, "not guarded to any run") {
				t.Fatalf("B's record %q (bounced %v), want a bounce off an unguarded box", why, bounced)
			}
			if n := strings.Count(df.logText(), "ALERT: job 9401"); n != 1 {
				t.Fatalf("%d ALERT lines for B, want 1", n)
			}
		})
	}
}

// B (run 941), served on its own box, ran on A's runner, A's box guarded to
// run 940, and none of B's deliveries came: the sweep finds B completed
// there and A is served again; if the release of A's box failed, the next
// sweep tries again.
func TestSweepServesTheOwnerAgainWhenItsReleaseFailsOnce(t *testing.T) {
	for _, tt := range ownerReleases {
		t.Run(tt.name, func(t *testing.T) {
			df := noReguardFixture(t)
			ctx := context.Background()
			df.served(t, 9401, 940, 1)
			target := df.jobs(t)[9401].Target
			df.served(t, 9411, 941, 2)
			failed, restore := tt.alter("reserveOwner", tt.fails)
			defer restore()
			df.doneOnGitHub(9411, 941, "failure", "potluck-a1-9401")
			df.svc.Sweep(ctx)
			if failed() != tt.fails {
				t.Fatalf("releases of A's box failed: %d, want %d", failed(), tt.fails)
			}
			if !df.svc.EndRecorded(ctx, 9411) {
				t.Fatal("B's end not recorded by the sweep that found it: its run time would grow until A's box is released")
			}
			factsAre(t, "B's end, its owner's box kept", df.jobs(t)[9411], runners.PhaseEnded, "failure", "yes", target)
			df.svc.Sweep(ctx)
			eventually(t, "A served again", func() bool {
				return df.jobs(t)[9401].Runner == "potluck-a1-9401-2" && len(df.guards()) >= 3
			})
			df.servedAgain(t, 9401, "potluck-a1-9401-2", target, 0)
			if _, bounced := df.svc.LostWhy(ctx, 9411); !bounced {
				t.Fatal("B not recorded bounced")
			}
		})
	}
}
