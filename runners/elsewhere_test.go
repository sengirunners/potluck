package runners_test

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/runners"
	"github.com/sengirunners/potluck/wiring"
)

// Two brokers serve one repository under one label (docs/daemon.md "Two
// brokers, one repository"): each names its runners with its App id, and the
// one whose runner GitHub did not give the job stands down.

// readyBoxes counts f's boxes that are up.
func (f *fixture) readyBoxes(t *testing.T) int {
	t.Helper()
	hs, err := computeclient.RunTargetHandles(context.Background(), f.owner, "small", false)
	if err != nil {
		return -1
	}
	n := 0
	for _, h := range hs {
		if h.State == "ready" {
			n++
		}
	}
	return n
}

func (f *fixture) deleted() []string { _, del := f.gh.snapshot(); return del }

// linkedFixture is newFixture with acme's installation linked.
func linkedFixture(t *testing.T) *fixture {
	f := newFixture(t)
	if w := f.link(t, inst, "good"); w.Code != http.StatusOK {
		t.Fatalf("link: %d %s", w.Code, w.Body)
	}
	return f
}

var sengi = []string{"self-hosted", "sengi"}

// In progress on another App's runner while our box waits: our runner is
// deleted, the box released, the record done and saying why, with one log
// line; the completion later changes nothing.
func TestStartedOnAnotherBrokersRunnerStandsDown(t *testing.T) {
	f := linkedFixture(t)
	ctx := context.Background()
	f.deliver(t, "workflow_job", jobEvent("queued", 9001, 900, "acme/app", true, sengi...))
	eventuallyBox(t, "the box", func() bool { return f.readyBoxes(t) == 1 })
	if got := f.minted(); !slices.Equal(got, []string{"potluck-a1-9001"}) {
		t.Fatalf("minted %v, want potluck-a1-9001 (the App id in the name)", got)
	}
	f.deliver(t, "workflow_job", startEvent(9001, 900, "acme/app", "potluck-a2-9001"))
	eventuallyBox(t, "the stand-down", func() bool {
		return f.readyBoxes(t) == 0 && slices.Equal(f.deleted(), []string{"potluck-a1-9001"}) && f.jobs(t)[9001].State == "done"
	})
	if why := f.jobs(t)[9001].Why; !strings.Contains(why, "another runner") || !strings.Contains(why, "potluck-a2-9001") {
		t.Errorf("why: %q", why)
	}
	factsAre(t, "stood down", f.jobs(t)[9001], "", "", "no", "")
	// The box can be up before its handle is recorded (jobs.go records it after
	// Acquire returns): then the stand-down is the "as it comes up" line, and
	// the handle's own write finds the job done and releases the box.
	if !f.logged("job 9001 started on another broker's runner potluck-a2-9001: box released") &&
		!f.logged("job 9001 started on another broker's runner potluck-a2-9001: its box is released as it comes up") {
		t.Error("no stand-down line in the log")
	}
	f.gh.mu.Lock()
	f.gh.jobDone[9001] = true
	f.gh.mu.Unlock()
	f.deliver(t, "workflow_job", jobEvent("completed", 9001, 900, "acme/app", true, sengi...))
	eventually(t, "applied", func() bool { return f.svc.Undone(ctx) == 0 })
	if m := f.minted(); len(m) != 1 || f.jobs(t)[9001].State != "done" || len(f.deleted()) != 1 {
		t.Errorf("after the completion: minted %v, deleted %v, state %s", m, f.deleted(), f.jobs(t)[9001].State)
	}
	factsAre(t, "ended with no runner named", f.jobs(t)[9001], runners.PhaseEnded, "", "no", "")
}

// The same, but GitHub has just given our runner to another job (it refuses
// the delete as busy): the box is kept, and that job's in_progress records a
// swap on it.
func TestStandDownKeepsARunnerAnotherJobTook(t *testing.T) {
	f := linkedFixture(t)
	ctx := context.Background()
	f.deliver(t, "workflow_job", jobEvent("queued", 9101, 910, "acme/app", true, sengi...))
	eventuallyBox(t, "the box", func() bool { return f.readyBoxes(t) == 1 })
	f.gh.mu.Lock()
	f.gh.busy["potluck-a1-9101"] = true
	f.gh.mu.Unlock()
	f.deliver(t, "workflow_job", startEvent(9101, 910, "acme/app", "potluck-a2-9101"))
	eventually(t, "applied", func() bool { return f.svc.Undone(ctx) == 0 })
	if f.readyBoxes(t) != 1 || len(f.deleted()) != 0 || f.jobs(t)[9101].State != "serving" {
		t.Fatalf("a busy runner's box: %d up, deleted %v, state %s; want kept", f.readyBoxes(t), f.deleted(), f.jobs(t)[9101].State)
	}
	factsAre(t, "its box kept for its busy runner", f.jobs(t)[9101], "", "", "no", "")
	f.deliver(t, "workflow_job", startEvent(9102, 911, "acme/app", "potluck-a1-9101"))
	eventually(t, "the swap: the taker carries the box", func() bool {
		j := f.jobs(t)[9102]
		return f.svc.Undone(ctx) == 0 && j.State == "serving" && j.Runner == "potluck-a1-9101" && j.StartedAt != 0
	})
	if f.readyBoxes(t) != 1 || len(f.deleted()) != 0 {
		t.Errorf("after the swap: %d boxes up, deleted %v; want the box kept", f.readyBoxes(t), f.deleted())
	}
	js := f.jobs(t)
	factsAre(t, "its box carrying the taker", js[9101], "", "", "no", "")
	factsAre(t, "the taker", js[9102], runners.PhaseRunning, "", "yes", js[9101].Target)
}

// GitHub failing the delete of our runner: the box is kept until GitHub
// confirms the runner is gone (it may have just given it to another job).
func TestStandDownWaitsForTheRunnerDelete(t *testing.T) {
	f := linkedFixture(t)
	f.deliver(t, "workflow_job", jobEvent("queued", 9151, 915, "acme/app", true, sengi...))
	eventuallyBox(t, "the box", func() bool { return f.readyBoxes(t) == 1 })
	f.gh.mu.Lock()
	f.gh.deleteFails = 1 << 20
	f.gh.mu.Unlock()
	f.deliver(t, "workflow_job", startEvent(9151, 915, "acme/app", "potluck-a2-9151"))
	eventually(t, "a delete tried", func() bool {
		f.gh.mu.Lock()
		defer f.gh.mu.Unlock()
		return f.gh.deleteFails < 1<<20-1
	})
	if f.readyBoxes(t) != 1 || f.jobs(t)[9151].State != "serving" {
		t.Fatalf("the box went before GitHub confirmed its runner's delete")
	}
	f.gh.mu.Lock()
	f.gh.deleteFails = 0
	f.gh.mu.Unlock()
	eventuallyBox(t, "the stand-down once the delete goes through", func() bool {
		return f.readyBoxes(t) == 0 && slices.Equal(f.deleted(), []string{"potluck-a1-9151"}) && f.jobs(t)[9151].State == "done"
	})
}

// A job waiting here for a box that starts on another broker's runner
// ends: it is not served here later.
func TestWaitingJobRunningElsewhereIsNotServed(t *testing.T) {
	f := newPoolFixture(t, func(*config.Runners) {}, box("small", "c2m4", "linux", "1"))
	if w := f.link(t, inst, "good"); w.Code != http.StatusOK {
		t.Fatalf("link: %d %s", w.Code, w.Body)
	}
	ctx := context.Background()
	f.gh.mu.Lock()
	f.gh.status[9161] = "queued"
	f.gh.mu.Unlock()
	f.deliver(t, "workflow_job", jobEvent("queued", 9161, 916, "acme/app", true, "pool:c8m32")) // no box of its size: it waits
	eventually(t, "9161 waits for a box", func() bool { return f.jobs(t)[9161].State == "waiting" })
	f.deliver(t, "workflow_job", startEvent(9161, 916, "acme/app", "potluck-a2-9161"))
	eventually(t, "9161 done", func() bool {
		j := f.jobs(t)[9161]
		return f.svc.Undone(ctx) == 0 && j.State == "done" && strings.Contains(j.Why, "potluck-a2-9161")
	})
	if m := f.minted(); len(m) != 0 {
		t.Errorf("minted %v", m)
	}
	factsAre(t, "waited, ran elsewhere", f.jobs(t)[9161], "", "", "no", "")
}

// In progress elsewhere while our box is still coming up (no handle yet):
// the record ends at once, and the serve, once the box is up, releases it
// and deletes its runner.
func TestStandDownWhileTheBoxBoots(t *testing.T) {
	f := linkedFixture(t)
	ctx := context.Background()
	if err := os.WriteFile(f.gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(f.gate) })
	f.deliver(t, "workflow_job", jobEvent("queued", 9201, 920, "acme/app", true, sengi...))
	eventually(t, "the acquire", func() bool {
		b, _ := os.ReadFile(f.seen)
		return strings.Contains(string(b), `"verb":"acquire"`)
	})
	f.deliver(t, "workflow_job", startEvent(9201, 920, "acme/app", "potluck-a2-9201"))
	eventually(t, "the record ended", func() bool { return f.jobs(t)[9201].State == "done" })
	if err := os.Remove(f.gate); err != nil {
		t.Fatal(err)
	}
	eventuallyBox(t, "the box released, the runner deleted", func() bool {
		return f.svc.Undone(ctx) == 0 && f.readyBoxes(t) == 0 && slices.Equal(f.deleted(), []string{"potluck-a1-9201"})
	})
}

// The same while the box boots, but GitHub gives our runner to another job
// before launch records the box: the runner's delete is refused as busy, so
// the box is kept and the record serves again with it, and that job's
// in_progress records a swap on it. Releasing it would kill that job.
func TestStandDownWhileTheBoxBootsKeepsATakenRunner(t *testing.T) {
	f := linkedFixture(t)
	ctx := context.Background()
	if err := os.WriteFile(f.gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(f.gate) })
	f.deliver(t, "workflow_job", jobEvent("queued", 9251, 925, "acme/app", true, sengi...))
	eventually(t, "the acquire", func() bool {
		b, _ := os.ReadFile(f.seen)
		return strings.Contains(string(b), `"verb":"acquire"`)
	})
	f.deliver(t, "workflow_job", startEvent(9251, 925, "acme/app", "potluck-a2-9251"))
	eventually(t, "the record ended", func() bool { return f.jobs(t)[9251].State == "done" })
	f.gh.mu.Lock()
	f.gh.busy["potluck-a1-9251"] = true
	f.gh.mu.Unlock()
	if err := os.Remove(f.gate); err != nil {
		t.Fatal(err)
	}
	eventuallyBox(t, "the box up and kept", func() bool {
		return f.svc.Undone(ctx) == 0 && f.readyBoxes(t) == 1
	})
	if j := f.jobs(t)[9251]; j.State != "serving" || len(f.deleted()) != 0 {
		t.Fatalf("a busy runner's box: state %s, deleted %v; want serving, none deleted", j.State, f.deleted())
	}
	factsAre(t, "kept for its taken runner", f.jobs(t)[9251], "", "", "no", "")
	f.deliver(t, "workflow_job", startEvent(9252, 926, "acme/app", "potluck-a1-9251"))
	eventually(t, "the swap: the taker carries the box", func() bool {
		j := f.jobs(t)[9252]
		return f.svc.Undone(ctx) == 0 && j.State == "serving" && j.Runner == "potluck-a1-9251" && j.StartedAt != 0
	})
	if f.readyBoxes(t) != 1 || len(f.deleted()) != 0 {
		t.Errorf("after the swap: %d boxes up, deleted %v; want the box kept", f.readyBoxes(t), f.deleted())
	}
}

// The same, but the taker's in_progress comes while the box still boots,
// before launch keeps it: it is applied once launch has decided the box, so
// the taker carries the box with its own clock.
func TestTakerStartedWhileTheBoxBootsIsAppliedOnceKept(t *testing.T) {
	f := linkedFixture(t)
	ctx := context.Background()
	if err := os.WriteFile(f.gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(f.gate) })
	f.deliver(t, "workflow_job", jobEvent("queued", 9261, 927, "acme/app", true, sengi...))
	eventually(t, "the acquire", func() bool {
		b, _ := os.ReadFile(f.seen)
		return strings.Contains(string(b), `"verb":"acquire"`)
	})
	f.deliver(t, "workflow_job", startEvent(9261, 927, "acme/app", "potluck-a2-9261"))
	eventually(t, "the record ended", func() bool { return f.jobs(t)[9261].State == "done" })
	f.gh.mu.Lock()
	f.gh.busy["potluck-a1-9261"] = true
	f.gh.runnerOf[9262] = "potluck-a1-9261"
	f.gh.mu.Unlock()
	f.deliver(t, "workflow_job", startEvent(9262, 928, "acme/app", "potluck-a1-9261"))
	taker := fmt.Sprintf("d-%d", delivery)
	eventually(t, "the taker's in_progress tried", func() bool { return f.svc.Tried(ctx, taker) })
	if err := os.Remove(f.gate); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the swap: the taker carries the box", func() bool {
		j := f.jobs(t)[9262]
		return f.svc.Undone(ctx) == 0 && j.State == "serving" && j.Runner == "potluck-a1-9261" && j.StartedAt != 0
	})
	if f.readyBoxes(t) != 1 || len(f.deleted()) != 0 {
		t.Errorf("after the swap: %d boxes up, deleted %v; want the box kept", f.readyBoxes(t), f.deleted())
	}
}

// The same, but launch keeps the box after started read that it still boots
// and before that try was settled: the try is due again at once, not at its
// backoff (an hour here).
func TestTakerStartedKeptBeforeItsTryIsSettled(t *testing.T) {
	f := linkedFixture(t)
	ctx := context.Background()
	f.svc.Retry, f.svc.WaitMax = time.Hour, time.Hour
	if err := os.WriteFile(f.gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(f.gate) })
	f.deliver(t, "workflow_job", jobEvent("queued", 9281, 931, "acme/app", true, sengi...))
	eventually(t, "the acquire", func() bool {
		b, _ := os.ReadFile(f.seen)
		return strings.Contains(string(b), `"verb":"acquire"`)
	})
	f.deliver(t, "workflow_job", startEvent(9281, 931, "acme/app", "potluck-a2-9281"))
	eventually(t, "the record ended", func() bool { return f.jobs(t)[9281].State == "done" })
	f.gh.mu.Lock()
	f.gh.busy["potluck-a1-9281"] = true
	f.gh.runnerOf[9282] = "potluck-a1-9281"
	f.gh.mu.Unlock()
	var once sync.Once
	taker := fmt.Sprintf("d-%d", delivery+1)
	t.Cleanup(runners.WhenApplied(func(d string) {
		if d != taker {
			return
		}
		once.Do(func() { // its first try: the box still boots
			if err := os.Remove(f.gate); err != nil {
				t.Error(err)
			}
			eventuallyBox(t, "the box kept", func() bool { return f.logged("busy with another job: its box is kept") })
		})
	}))
	f.deliver(t, "workflow_job", startEvent(9282, 932, "acme/app", "potluck-a1-9281"))
	eventuallyBox(t, "the swap: the taker carries the box", func() bool {
		j := f.jobs(t)[9282]
		return f.svc.Undone(ctx) == 0 && j.State == "serving" && j.Runner == "potluck-a1-9281" && j.StartedAt != 0
	})
}

// The same, but the write that keeps the box fails: once, and it is kept at
// the next try; every time, and the box, recorded nowhere, is released only
// once GitHub deletes its runner (idle: no job is on it). While GitHub has
// the runner busy, or does not answer, it is left to its lease: releasing it
// would kill the job that may run on it.
func TestKeepingATakenRunnersBoxThatCannotBeRecorded(t *testing.T) {
	for _, c := range []struct {
		name        string
		refuse      int
		busy        bool
		deleteFails int // runner deletes GitHub fails (502) after the record ended
		kept        bool
		boxesUp     int
		line        string
	}{
		{"once", 1, true, 0, true, 1, ""},
		{"always, busy", -1, true, 0, false, 1, "left to its lease"},
		{"always, no answer", -1, false, 2, false, 1, "left to its lease"},
		{"always, idle", -1, false, 1, false, 0, "GitHub deleted its idle runner potluck-a1-9271, box released"},
	} {
		t.Run(c.name, func(t *testing.T) {
			f := linkedFixture(t)
			ctx := context.Background()
			if err := os.WriteFile(f.gate, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Remove(f.gate) })
			f.deliver(t, "workflow_job", jobEvent("queued", 9271, 929, "acme/app", true, sengi...))
			eventually(t, "the acquire", func() bool {
				b, _ := os.ReadFile(f.seen)
				return strings.Contains(string(b), `"verb":"acquire"`)
			})
			f.deliver(t, "workflow_job", startEvent(9271, 929, "acme/app", "potluck-a2-9271"))
			eventually(t, "the record ended", func() bool { return f.jobs(t)[9271].State == "done" })
			f.gh.mu.Lock()
			f.gh.busy["potluck-a1-9271"] = c.busy
			f.gh.deleteFails = c.deleteFails
			f.gh.mu.Unlock()
			if err := f.svc.RefuseKeep(ctx, c.refuse); err != nil {
				t.Fatal(err)
			}
			if err := os.Remove(f.gate); err != nil {
				t.Fatal(err)
			}
			eventuallyBox(t, "the box decided", func() bool {
				return f.svc.Undone(ctx) == 0 && f.readyBoxes(t) == c.boxesUp && f.liveOn(t, "small") == c.boxesUp &&
					(c.line == "" || f.logged(c.line))
			})
			if j := f.jobs(t)[9271]; (j.State == "serving") != c.kept {
				t.Fatalf("record %s; want kept %v", j.State, c.kept)
			}
			if deleted := slices.Contains(f.deleted(), "potluck-a1-9271"); deleted != (c.boxesUp == 0) {
				t.Errorf("runner deleted %v with %d boxes up", deleted, c.boxesUp)
			}
		})
	}
}

// A queued delivery for a job GitHub already has running on another App's
// runner mints nothing.
func TestQueuedJobRunningOnAnotherBrokersRunner(t *testing.T) {
	f := linkedFixture(t)
	ctx := context.Background()
	f.gh.mu.Lock()
	f.gh.status[9301], f.gh.runnerOf[9301] = "in_progress", "potluck-a2-9301"
	f.gh.mu.Unlock()
	f.deliver(t, "workflow_job", jobEvent("queued", 9301, 930, "acme/app", true, sengi...))
	eventually(t, "applied", func() bool { return f.svc.Undone(ctx) == 0 })
	if m := f.minted(); len(m) != 0 {
		t.Errorf("minted %v for a job running on another broker's runner", m)
	}
	if why := f.jobs(t)[9301].Why; !strings.Contains(why, "another runner") {
		t.Errorf("why: %q", why)
	}
	factsAre(t, "on another runner when served", f.jobs(t)[9301], "", "", "no", "")
}

// No in_progress came (a lost delivery): the sweep stands the job down. The
// box is recorded first: the queued delivery is applied once launch has
// recorded its handle (a box can be up before that).
func TestSweepStandsDownAJobRunningElsewhere(t *testing.T) {
	f := linkedFixture(t)
	ctx := context.Background()
	f.deliver(t, "workflow_job", jobEvent("queued", 9401, 940, "acme/app", true, sengi...))
	eventuallyBox(t, "the box recorded", func() bool { return f.readyBoxes(t) == 1 && f.svc.Undone(ctx) == 0 })
	f.svc.Sweep(ctx) // GitHub names no runner yet: kept
	if f.readyBoxes(t) != 1 || f.jobs(t)[9401].State != "serving" {
		t.Fatalf("a sweep with no runner named stood the job down")
	}
	f.gh.mu.Lock()
	f.gh.status[9401], f.gh.runnerOf[9401] = "in_progress", "potluck-a2-9401"
	f.gh.mu.Unlock()
	f.svc.Sweep(ctx)
	eventuallyBox(t, "the stand-down", func() bool {
		return f.readyBoxes(t) == 0 && slices.Equal(f.deleted(), []string{"potluck-a1-9401"}) && f.jobs(t)[9401].State == "done"
	})
	if !f.logged("job 9401 started on another broker's runner potluck-a2-9401: box released") {
		t.Error("no stand-down line in the log")
	}
}

// The same while the box still boots (no handle recorded yet): the sweep
// ends the record, and launch, once the box is up, releases it and deletes
// its runner.
func TestSweepStandsDownAJobWhileTheBoxBoots(t *testing.T) {
	f := linkedFixture(t)
	ctx := context.Background()
	if err := os.WriteFile(f.gate, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Remove(f.gate) })
	f.deliver(t, "workflow_job", jobEvent("queued", 9451, 945, "acme/app", true, sengi...))
	eventually(t, "the acquire", func() bool {
		b, _ := os.ReadFile(f.seen)
		return strings.Contains(string(b), `"verb":"acquire"`)
	})
	f.gh.mu.Lock()
	f.gh.status[9451], f.gh.runnerOf[9451] = "in_progress", "potluck-a2-9451"
	f.gh.mu.Unlock()
	f.svc.Sweep(ctx)
	if j := f.jobs(t)[9451]; j.State != "done" || !strings.Contains(j.Why, "potluck-a2-9451") {
		t.Fatalf("after the sweep: state %s, why %q; want done, on potluck-a2-9451", j.State, j.Why)
	}
	if !f.logged("job 9451 started on another broker's runner potluck-a2-9451: its box is released as it comes up") {
		t.Error("no stand-down line in the log")
	}
	if err := os.Remove(f.gate); err != nil {
		t.Fatal(err)
	}
	eventuallyBox(t, "the box released, the runner deleted", func() bool {
		return f.svc.Undone(ctx) == 0 && f.readyBoxes(t) == 0 && slices.Equal(f.deleted(), []string{"potluck-a1-9451"})
	})
}

// The poll stores an in_progress on another App's runner only for a job this
// broker waits for with a box, and the broker then stands down.
func TestCheckStandsDownAJobRunningElsewhere(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	a := linked(t, f, "acme/app")
	run, job := f.queue(a, "acme/app", 951, 9501)
	other, otherJob := f.queue(a, "acme/app", 952, 9502)
	f.svc.Check(ctx)
	eventuallyBox(t, "both served", func() bool { return f.readyBoxes(t) == 2 && f.svc.Undone(ctx) == 0 })
	// 9502 is not ours to stand down: it ended here first.
	f.deliver(t, "workflow_job", jobEvent("completed", 9502, 952, "acme/app", true, sengi...))
	eventuallyBox(t, "9502 ended", func() bool { return f.jobs(t)[9502].State == "done" && f.readyBoxes(t) == 1 })
	f.gh.mu.Lock()
	job.status, job.runner, run.status = "in_progress", "potluck-a2-9501", "in_progress"
	otherJob.status, otherJob.runner, other.status = "in_progress", "potluck-a2-9502", "in_progress"
	run.updated++
	other.updated++
	f.gh.mu.Unlock()
	f.svc.Check(ctx)
	eventuallyBox(t, "the stand-down", func() bool {
		return f.readyBoxes(t) == 0 && f.jobs(t)[9501].State == "done" && slices.Contains(f.deleted(), "potluck-a1-9501")
	})
	if f.svc.Delivered(ctx, "check-9502-in_progress") {
		t.Error("an in_progress elsewhere was stored for a job the broker does not wait for")
	}
	if !f.svc.Delivered(ctx, "check-9501-in_progress") {
		t.Error("the in_progress elsewhere of a job the broker waits for was not stored")
	}
}

// Two brokers, two Apps, one GitHub and one job: two distinct runners, no
// mint refused; the job starts on one; once it ends no runner and no box is
// left on either.
func TestTwoBrokersOneJob(t *testing.T) {
	f1 := linkedFixture(t)
	f2 := newPoolFixtureOn(t, f1.gh, func(r *config.Runners) {
		r.Label, r.Pool.Sizes, r.Pool.DefaultSize, r.GitHub.AppID = "sengi", map[string]string{"small": "small"}, "small", 2
	}, nil, wiring.Compute, box("small", "small", "linux", "1"))
	if w := f2.link(t, inst, "good"); w.Code != http.StatusOK {
		t.Fatalf("link: %d %s", w.Code, w.Body)
	}
	ctx := context.Background()
	for _, f := range []*fixture{f1, f2} {
		f.deliver(t, "workflow_job", jobEvent("queued", 9601, 960, "acme/app", true, sengi...))
	}
	eventuallyBox(t, "both served", func() bool { return f1.readyBoxes(t) == 1 && f2.readyBoxes(t) == 1 })
	m := f1.minted()
	slices.Sort(m)
	f1.gh.mu.Lock()
	refused := f1.gh.mintRefused
	f1.gh.mu.Unlock()
	if !slices.Equal(m, []string{"potluck-a1-9601", "potluck-a2-9601"}) || refused != 0 {
		t.Fatalf("minted %v (%d refused), want potluck-a1-9601 and potluck-a2-9601, none refused", m, refused)
	}
	f1.gh.mu.Lock()
	f1.gh.runnerOf[9601] = "potluck-a1-9601"
	f1.gh.busy["potluck-a1-9601"] = true
	f1.gh.mu.Unlock()
	for _, f := range []*fixture{f1, f2} {
		f.deliver(t, "workflow_job", startEvent(9601, 960, "acme/app", "potluck-a1-9601"))
	}
	eventuallyBox(t, "the second broker stood down", func() bool {
		return f2.readyBoxes(t) == 0 && slices.Equal(f1.deleted(), []string{"potluck-a2-9601"}) && f1.jobs(t)[9601].StartedAt != 0
	})
	f1.gh.mu.Lock()
	f1.gh.jobDone[9601], f1.gh.busy["potluck-a1-9601"] = true, false
	f1.gh.mu.Unlock()
	for _, f := range []*fixture{f1, f2} {
		f.deliver(t, "workflow_job", jobEvent("completed", 9601, 960, "acme/app", true, sengi...))
	}
	eventuallyBox(t, "nothing left", func() bool {
		f1.gh.mu.Lock()
		left := len(f1.gh.runners)
		f1.gh.mu.Unlock()
		return f1.readyBoxes(t) == 0 && f2.readyBoxes(t) == 0 && left == 0 && f1.svc.Undone(ctx) == 0 && f2.svc.Undone(ctx) == 0
	})
}
