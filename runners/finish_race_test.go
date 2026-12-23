package runners_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sengirunners/potluck/runners"
)

// Job B runs on job A's runner and completes while GitHub has given B's own
// idle runner to job C, whose in_progress is not applied yet; the broker's
// read of the link fails once, just before it would delete B's runner. B's
// box is kept, as for GitHub not answering: the release reads the link again
// a moment later, and released then, before GitHub confirmed the delete, C
// would be killed mid-run. The completion is tried again, GitHub refuses the
// delete (busy), and C's start applies as a swap, C on the kept box.
func TestEndedTakersOwnBoxKeptWhenItsLinkIsNotRead(t *testing.T) {
	f := pinnedStarting(t, func(s *runners.Service) { s.Retry = 20 * time.Millisecond }, "a", "b")
	ctx := context.Background()
	a, b, cj := int64(99301), int64(99302), int64(99303)
	runA, runB, runC := int64(1301), int64(1302), int64(1303)
	ownA, ownB := fmt.Sprintf("potluck-a1-%d", a), fmt.Sprintf("potluck-a1-%d", b)
	f.gh.mu.Lock()
	f.gh.status[a] = "queued"
	f.gh.mu.Unlock()
	f.serveOn(t, a, runA, "a")
	f.serveOn(t, b, runB, "b")
	startOn(t, f, b, runB, ownA, "pool:sa")
	eventually(t, "B starts on A's box", func() bool { return f.jobs(t)[b].StartedAt != 0 && f.svc.Undone(ctx) == 0 })
	f.gh.mu.Lock() // GitHub gives B's idle runner to C; C's in_progress is on its way
	f.gh.busy[ownB] = true
	f.gh.status[cj], f.gh.runnerOf[cj], f.gh.jobRun[cj] = "in_progress", ownB, runC
	f.gh.jobDone[b], f.gh.conclusion[b] = true, "success"
	f.gh.mu.Unlock()
	failed, restore := runners.FailLinkReadsIn("runnerTaken", 1)
	defer restore()
	f.deliver(t, "workflow_job", endedOn(b, runB, ownA))
	eventuallyBox(t, "A served again on its box, B's completion applied", func() bool {
		return f.jobs(t)[a].Runner == ownA+"-2" && f.liveOn(t, "a") == 1 && f.svc.Undone(ctx) == 0
	})
	if failed() != 1 {
		t.Fatalf("link reads failed before B's runner's delete: %d, want 1", failed())
	}
	if n, j := f.liveOn(t, "b"), f.jobs(t)[b]; n != 1 || j.State != "serving" {
		t.Fatalf("B's own box with C on its runner, its link read failing once: %d on b, B %+v; want kept", n, j)
	}
	startOn(t, f, cj, runC, ownB, "pool:sb")
	eventually(t, "C's start applied", func() bool { return f.svc.Undone(ctx) == 0 && f.jobs(t)[cj].StartedAt != 0 })
	if n := f.liveOn(t, "b"); n != 1 || slices.Contains(f.deleted(), ownB) {
		t.Fatalf("C's start on B's runner: %d on b, deleted %v; want the box kept, C on it (%+v, %+v)", n, f.deleted(), f.jobs(t)[b], f.jobs(t)[cj])
	}
}

// Job B runs on job A's runner and completes. Its completion and the sweep
// both end A's serve (A, still queued on GitHub, is served again): the
// completion's delete of A's runner is slow, and meanwhile the sweep ends
// the serve, and A is served again on a new runner and box. The slow one,
// answered at last, leaves that serve be: it is not the serve it ended.
// Released, A's new box would kill A once it starts there.
func TestSlowFinishLeavesTheNextServe(t *testing.T) {
	// The sweep's orphans, its held runners read before A's next serve, leave
	// A's new runner be.
	f := pinnedStarting(t, func(s *runners.Service) { s.Retry, s.OrphanAge = 20*time.Millisecond, time.Hour }, "a", "b")
	ctx := context.Background()
	a, b := int64(99311), int64(99312)
	runA, runB := int64(1311), int64(1312)
	ownA := fmt.Sprintf("potluck-a1-%d", a)
	f.gh.mu.Lock()
	f.gh.status[a] = "queued"
	f.gh.mu.Unlock()
	f.serveOn(t, a, runA, "a")
	f.serveOn(t, b, runB, "b")
	startOn(t, f, b, runB, ownA, "pool:sa")
	eventually(t, "B starts on A's box", func() bool { return f.jobs(t)[b].StartedAt != 0 && f.svc.Undone(ctx) == 0 })
	f.gh.mu.Lock() // B completes; the delete of A's runner waits at the gate
	f.gh.jobDone[b], f.gh.conclusion[b] = true, "success"
	f.gh.gate, f.gh.gateOn = make(chan struct{}), fmt.Sprintf("/actions/runners/%d", f.gh.runners[ownA].id)
	f.gh.mu.Unlock()
	f.deliver(t, "workflow_job", endedOn(b, runB, ownA))
	eventuallyBox(t, "the completion's delete of A's runner waiting", func() bool {
		f.gh.mu.Lock()
		defer f.gh.mu.Unlock()
		return f.gh.waiting == 1
	})
	f.gh.mu.Lock() // GitHub removes the ephemeral runner once its job is done
	delete(f.gh.runners, ownA)
	f.gh.mu.Unlock()
	f.svc.Sweep(ctx)
	eventuallyBox(t, "A served again on a new runner and box", func() bool {
		return f.jobs(t)[a].Runner == ownA+"-2" && f.liveOn(t, "a") == 1 && f.svc.Undone(ctx) == 1
	})
	f.gh.mu.Lock()
	close(f.gh.gate)
	f.gh.gate = nil
	f.gh.mu.Unlock()
	eventuallyBox(t, "the completion applied", func() bool { return f.svc.Undone(ctx) == 0 })
	time.Sleep(300 * time.Millisecond) // a release would be in the background
	if j, n := f.jobs(t)[a], f.liveOn(t, "a"); j.State != "serving" || j.Runner != ownA+"-2" || n != 1 || slices.Contains(f.deleted(), ownA+"-2") {
		t.Fatalf("A's next serve after the slow finish: %+v, %d on a, deleted %v; want serving on %s-2, its box and runner kept", j, n, f.deleted(), ownA)
	}
}

// Job B completes on its own runner before its in_progress is applied, and
// GitHub answers the delete of that runner 502: B's box is released all the
// same. GitHub said B ran on it, and a runner runs one job, so no job is on
// it to keep the box for. The runner's delete is tried again, and once GitHub
// answers it B's row is done.
func TestEndedOnItsOwnRunnerReleasesItsBoxWhileGitHubFailsTheDelete(t *testing.T) {
	f := pinnedStarting(t, func(s *runners.Service) { s.Retry = 20 * time.Millisecond }, "b")
	ctx := context.Background()
	b, runB := int64(99321), int64(1321)
	ownB := fmt.Sprintf("potluck-a1-%d", b)
	f.serveOn(t, b, runB, "b")
	f.gh.mu.Lock() // B ran on its runner and completed; its in_progress never came
	f.gh.runnerOf[b], f.gh.jobRun[b], f.gh.jobDone[b], f.gh.conclusion[b] = ownB, runB, true, "success"
	f.gh.failDelete[ownB] = true
	f.gh.mu.Unlock()
	f.deliver(t, "workflow_job", endedOn(b, runB, ownB))
	eventuallyBox(t, "B's box released, GitHub failing its runner's delete", func() bool { return f.liveOn(t, "b") == 0 })
	f.gh.mu.Lock()
	f.gh.failDelete[ownB] = false
	f.gh.mu.Unlock()
	eventuallyBox(t, "B done once GitHub deleted its runner", func() bool {
		return f.jobs(t)[b].State == "done" && slices.Contains(f.deleted(), ownB) && f.svc.Undone(ctx) == 0
	})
}

// endedOn is job's completed delivery saying it ran on runner.
func endedOn(job, run int64, runner string) []byte {
	var m map[string]any
	_ = json.Unmarshal(endEvent(job, run, "acme/app", "success", 1, "pool:sa"), &m)
	m["workflow_job"].(map[string]any)["runner_name"] = runner
	e, _ := json.Marshal(m)
	return e
}

// Job B completes on its own runner, and the broker's read of the link, as
// it ends B, fails once (the database busy). Not reading the link is not
// having none: B's box is kept and the completion tried again, which
// releases the box and ends the row. Ended at once, the row would say done
// while its box lived on until its lease ran out.
func TestFinishKeepsTheRowWhenItsLinkIsNotRead(t *testing.T) {
	f := pinnedStarting(t, func(s *runners.Service) { s.Retry = 20 * time.Millisecond }, "b")
	ctx := context.Background()
	b, runB := int64(99331), int64(1331)
	ownB := fmt.Sprintf("potluck-a1-%d", b)
	f.serveOn(t, b, runB, "b")
	f.started(t, b, runB, "acme/app", ownB)
	eventually(t, "B's start applied", func() bool { return f.jobs(t)[b].StartedAt != 0 && f.svc.Undone(ctx) == 0 })
	f.gh.mu.Lock()
	f.gh.jobDone[b], f.gh.conclusion[b] = true, "success"
	f.gh.mu.Unlock()
	failed, restore := runners.FailLinkReadsIn("finishAs", 1)
	defer restore()
	f.deliver(t, "workflow_job", endedOn(b, runB, ownB))
	eventuallyBox(t, "B's completion applied", func() bool { return f.svc.Undone(ctx) == 0 && f.jobs(t)[b].State != "serving" })
	if failed() != 1 {
		t.Fatalf("link reads failed while ending B: %d, want 1", failed())
	}
	if j, n := f.jobs(t)[b], f.liveOn(t, "b"); j.State != "done" || n != 0 || !slices.Contains(f.deleted(), ownB) {
		t.Fatalf("B ended, its link read failing once: %+v, %d on b, deleted %v; want done, its box released and its runner deleted", j, n, f.deleted())
	}
}

// As above, the link read but the broker unable to act for it on its boxes
// (poolSubject fails: its token not read as a subscription) once: the box
// is kept and the completion tried again.
func TestFinishKeepsTheRowWhenItCannotActForTheLink(t *testing.T) {
	f := pinnedStarting(t, func(s *runners.Service) { s.Retry = 20 * time.Millisecond }, "b")
	ctx := context.Background()
	b, runB := int64(99341), int64(1341)
	ownB := fmt.Sprintf("potluck-a1-%d", b)
	f.serveOn(t, b, runB, "b")
	f.started(t, b, runB, "acme/app", ownB)
	eventually(t, "B's start applied", func() bool { return f.jobs(t)[b].StartedAt != 0 && f.svc.Undone(ctx) == 0 })
	f.gh.mu.Lock()
	f.gh.jobDone[b], f.gh.conclusion[b] = true, "success"
	f.gh.mu.Unlock()
	altered, restore := runners.UnsubscribedLinkReadsIn("finishAs", 1)
	defer restore()
	f.deliver(t, "workflow_job", endedOn(b, runB, ownB))
	eventuallyBox(t, "B's completion applied", func() bool { return f.svc.Undone(ctx) == 0 && f.jobs(t)[b].State != "serving" })
	if altered() != 1 {
		t.Fatalf("link reads unsubscribed while ending B: %d, want 1", altered())
	}
	if j, n := f.jobs(t)[b], f.liveOn(t, "b"); j.State != "done" || n != 0 || !slices.Contains(f.deleted(), ownB) {
		t.Fatalf("B ended, the broker unable to act for its link once: %+v, %d on b, deleted %v; want done, its box released and its runner deleted", j, n, f.deleted())
	}
}

// The broker unable to act for B's link for good (its token revoked): B's
// completion keeps its row while its box may live, and the sweep, GitHub
// saying B completed, ends it once the box has gone a whole lease without a
// renewal, when the host has ended it.
func TestFinishEndsTheRowItCannotReleaseOnceItsLeaseLapsed(t *testing.T) {
	f := pinnedStarting(t, func(s *runners.Service) { s.Retry = 20 * time.Millisecond }, "b")
	ctx := context.Background()
	var ahead atomic.Int64 // seconds
	f.svc.Now = func() time.Time { return time.Now().Add(time.Duration(ahead.Load()) * time.Second) }
	b, runB := int64(99351), int64(1351)
	ownB := fmt.Sprintf("potluck-a1-%d", b)
	f.serveOn(t, b, runB, "b")
	f.started(t, b, runB, "acme/app", ownB)
	eventually(t, "B's start applied", func() bool { return f.jobs(t)[b].StartedAt != 0 && f.svc.Undone(ctx) == 0 })
	f.gh.mu.Lock()
	f.gh.jobDone[b], f.gh.conclusion[b] = true, "success"
	f.gh.mu.Unlock()
	altered, restore := runners.UnsubscribedLinkReadsIn("finishAs", 1<<30)
	defer restore()
	f.deliver(t, "workflow_job", endedOn(b, runB, ownB))
	eventually(t, "B's completion tried three times", func() bool { return altered() >= 3 })
	f.svc.Sweep(ctx)
	if j, n := f.jobs(t)[b], f.liveOn(t, "b"); j.State != "serving" || n != 1 {
		t.Fatalf("B ended, the broker unable to act for its link, its lease not run out: %+v, %d on b; want serving, its box kept", j, n)
	}
	ahead.Store(30 * 24 * 3600)
	f.svc.Sweep(ctx)
	if j := f.jobs(t)[b]; j.State != "done" || !slices.Contains(f.deleted(), ownB) {
		t.Fatalf("B ended, its box unreleased a whole lease: %+v, deleted %v; want done, its runner deleted", j, f.deleted())
	}
}
