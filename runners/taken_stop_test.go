package runners_test

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sengirunners/potluck/runners"
)

// A job that took another job's runner while its own box waits idle for it
// (no job took its own runner) reaches its time limit: the box it ran on is
// released and its owner served again, and its own idle box goes too, its
// record done. Left recorded on a done row, nothing would release that box
// and it would live out its lease.
func TestTakersTimeoutReleasesItsOwnIdleBox(t *testing.T) {
	f := pinned(t, "a", "b")
	ctx := context.Background()
	base := time.Now().Truncate(time.Second)
	var elapsed atomic.Int64
	f.svc.Now = func() time.Time { return base.Add(time.Duration(elapsed.Load()) * time.Second) }
	f.gh.mu.Lock()
	f.gh.status[99121] = "queued"
	f.gh.mu.Unlock()
	f.serveOn(t, 99121, 997, "a")
	workflowFor(f, 998, 99122, 1, base.Format(time.RFC3339))
	f.serveOn(t, 99122, 998, "b")
	startOn(t, f, 99122, 998, "potluck-a1-99121", "pool:sa")
	eventually(t, "B starts on A's box with its own 60 seconds", func() bool { return f.jobs(t)[99122].Deadline == base.Unix()+60 })
	if j := f.jobs(t)[99122]; j.State != "serving" || f.liveOn(t, "b") != 1 {
		t.Fatalf("B's own box before the limit: %+v, %d on b", j, f.liveOn(t, "b"))
	}
	elapsed.Store(61)
	f.svc.Watch(ctx)
	eventuallyBox(t, "B's own idle box released", func() bool {
		b := f.jobs(t)[99122]
		return b.State == "done" && f.liveOn(t, "b") == 0
	})
	if why := f.jobs(t)[99122].Why; !strings.Contains(why, "job time limit reached (60 s") {
		t.Errorf("B's why: %q", why)
	}
	eventuallyBox(t, "A served again on its box", func() bool {
		return f.jobs(t)[99121].Runner == "potluck-a1-99121-2" && f.liveOn(t, "a") == 1
	})
}

// The same, but GitHub has given B's idle runner to job C, whose in_progress
// comes only after B's time limit: B's own box is kept for C, and C's start
// is decided as any taker's (a job the broker serves: a swap), never taken
// for a refusal decided earlier. Released, C would be killed mid-run.
func TestTakersTimeoutKeepsItsOwnBoxForTheJobOnIt(t *testing.T) {
	f := pinned(t, "a", "b")
	ctx := context.Background()
	base := time.Now().Truncate(time.Second)
	var elapsed atomic.Int64
	f.svc.Now = func() time.Time { return base.Add(time.Duration(elapsed.Load()) * time.Second) }
	f.gh.mu.Lock()
	f.gh.status[99131] = "queued"
	f.gh.mu.Unlock()
	f.serveOn(t, 99131, 1001, "a")
	workflowFor(f, 1002, 99132, 1, base.Format(time.RFC3339))
	f.serveOn(t, 99132, 1002, "b")
	startOn(t, f, 99132, 1002, "potluck-a1-99131", "pool:sa")
	eventually(t, "B starts on A's box with its own 60 seconds", func() bool { return f.jobs(t)[99132].Deadline == base.Unix()+60 })
	f.gh.mu.Lock() // GitHub gives B's idle runner to C; C's in_progress is on its way
	f.gh.busy["potluck-a1-99132"] = true
	f.gh.status[99133], f.gh.runnerOf[99133], f.gh.jobRun[99133] = "in_progress", "potluck-a1-99132", 1003
	f.gh.mu.Unlock()
	elapsed.Store(61)
	f.svc.Watch(ctx)
	eventuallyBox(t, "A served again on its box", func() bool {
		return f.jobs(t)[99131].Runner == "potluck-a1-99131-2" && f.liveOn(t, "a") == 1 && f.svc.Undone(ctx) == 0
	})
	if f.liveOn(t, "b") != 1 {
		t.Fatalf("B's own box with C on its runner: %d on b, want kept", f.liveOn(t, "b"))
	}
	startOn(t, f, 99133, 1003, "potluck-a1-99132", "pool:sb")
	eventually(t, "C's start applied", func() bool { return f.svc.Undone(ctx) == 0 && f.jobs(t)[99133].StartedAt != 0 })
	if n := f.liveOn(t, "b"); n != 1 || slices.Contains(f.deleted(), "potluck-a1-99132") {
		t.Fatalf("C's start on B's runner: %d on b, deleted %v; want the box kept, C on it (%+v, %+v)", n, f.deleted(), f.jobs(t)[99132], f.jobs(t)[99133])
	}
	if why := f.jobs(t)[99132].Why; strings.Contains(why, "box released") {
		t.Errorf("B's why: %q", why)
	}
}

// Job B runs on job A's runner and ends, by its completion or its time
// limit, while GitHub has given B's own idle runner to job C, whose
// in_progress is not applied yet, and GitHub answers the delete of B's runner
// 502: B's box is kept, as for a runner GitHub says is busy. A 502 says
// nothing about whether a job is on the runner; released, C would be killed
// mid-run. Then C's start applies as a swap, C on the kept box; or GitHub
// answers the delete (no job on the runner after all) and the box goes.
func TestEndedTakersOwnBoxKeptWhileGitHubFailsItsRunnersDelete(t *testing.T) {
	for i, c := range []struct {
		path string
		then string // "C starts", or "deleted": GitHub answers the delete
	}{
		{"completed", "C starts"},
		{"completed", "deleted"},
		{"time limit", "C starts"},
		{"time limit", "deleted"},
	} {
		t.Run(c.path+", "+c.then, func(t *testing.T) {
			f := pinnedStarting(t, func(s *runners.Service) { s.Retry = 20 * time.Millisecond }, "a", "b")
			ctx := context.Background()
			base := time.Now().Truncate(time.Second)
			var elapsed atomic.Int64
			if c.path == "time limit" {
				f.svc.Now = func() time.Time { return base.Add(time.Duration(elapsed.Load()) * time.Second) }
			}
			a, b, cj := int64(99151+10*i), int64(99152+10*i), int64(99153+10*i)
			runA, runB, runC := int64(1101+10*i), int64(1102+10*i), int64(1103+10*i)
			ownA, ownB := fmt.Sprintf("potluck-a1-%d", a), fmt.Sprintf("potluck-a1-%d", b)
			f.gh.mu.Lock()
			f.gh.status[a] = "queued"
			f.gh.mu.Unlock()
			f.serveOn(t, a, runA, "a")
			workflowFor(f, runB, b, 1, base.Format(time.RFC3339))
			f.serveOn(t, b, runB, "b")
			startOn(t, f, b, runB, ownA, "pool:sa")
			eventually(t, "B starts on A's box", func() bool { return f.jobs(t)[b].StartedAt != 0 && f.svc.Undone(ctx) == 0 })
			f.gh.mu.Lock() // GitHub gives B's idle runner to C; C's in_progress is on its way; deleting B's runner answers 502
			f.gh.busy[ownB], f.gh.failDelete[ownB] = true, true
			f.gh.status[cj], f.gh.runnerOf[cj], f.gh.jobRun[cj] = "in_progress", ownB, runC
			f.gh.mu.Unlock()
			switch c.path {
			case "completed":
				f.gh.mu.Lock()
				f.gh.jobDone[b], f.gh.conclusion[b] = true, "success"
				f.gh.mu.Unlock()
				var m map[string]any
				_ = json.Unmarshal(endEvent(b, runB, "acme/app", "success", 1, "pool:sa"), &m)
				m["workflow_job"].(map[string]any)["runner_name"] = ownA
				e, _ := json.Marshal(m)
				f.deliver(t, "workflow_job", e)
			case "time limit":
				elapsed.Store(61)
				f.svc.Watch(ctx)
			}
			// A completion is tried again (the delivery); a time limit is
			// tried again when GitHub completes B (its box is gone).
			tries := map[string]int{"completed": 2, "time limit": 1}[c.path]
			eventuallyBox(t, "A served again on its box, B's runner's delete tried", func() bool {
				f.gh.mu.Lock()
				failed := f.gh.failedDeletes
				f.gh.mu.Unlock()
				return f.jobs(t)[a].Runner == ownA+"-2" && f.liveOn(t, "a") == 1 && failed >= tries
			})
			if n, j := f.liveOn(t, "b"), f.jobs(t)[b]; n != 1 || j.State != "serving" {
				t.Fatalf("B's own box with C on its runner, GitHub failing the delete: %d on b, B %+v; want kept", n, j)
			}
			switch c.then {
			case "C starts":
				startOn(t, f, cj, runC, ownB, "pool:sb")
				eventually(t, "C's start applied", func() bool { return f.svc.Undone(ctx) == 0 && f.jobs(t)[cj].StartedAt != 0 })
				if n := f.liveOn(t, "b"); n != 1 || slices.Contains(f.deleted(), ownB) {
					t.Fatalf("C's start on B's runner: %d on b, deleted %v; want the box kept, C on it (%+v, %+v)", n, f.deleted(), f.jobs(t)[b], f.jobs(t)[cj])
				}
			case "deleted":
				f.gh.mu.Lock() // no job on B's runner after all: GitHub completes B and deletes the runner
				f.gh.busy[ownB], f.gh.failDelete[ownB], f.gh.jobDone[b] = false, false, true
				delete(f.gh.status, cj)
				f.gh.mu.Unlock()
				eventuallyBox(t, "B's box released once GitHub deleted its runner", func() bool {
					f.svc.Sweep(ctx)
					return f.liveOn(t, "b") == 0 && slices.Contains(f.deleted(), ownB) && f.jobs(t)[b].State == "done"
				})
			}
		})
	}
}

// Job B, on job A's runner, is ended by the program (EndJob) while GitHub
// has given B's own idle runner to job C: B's own box is kept for C, and
// once C's start gives C that box, B's row is done with the program's
// reason. B was ended for good: it is not served again, and nothing else
// (GitHub having it running elsewhere, its runner taken) is said in place
// of that reason.
func TestEndedTakersRowKeepsItsStopReasonWhenItsBoxGoesToTheJobOnIt(t *testing.T) {
	f := pinned(t, "a", "b")
	ctx := context.Background()
	f.gh.mu.Lock()
	f.gh.status[99191] = "queued"
	f.gh.mu.Unlock()
	f.serveOn(t, 99191, 1201, "a")
	f.serveOn(t, 99192, 1202, "b")
	startOn(t, f, 99192, 1202, "potluck-a1-99191", "pool:sa")
	eventually(t, "B starts on A's box", func() bool { return f.jobs(t)[99192].StartedAt != 0 && f.svc.Undone(ctx) == 0 })
	f.gh.mu.Lock() // GitHub gives B's idle runner to C; C's in_progress is on its way
	f.gh.busy["potluck-a1-99192"] = true
	f.gh.status[99193], f.gh.runnerOf[99193], f.gh.jobRun[99193] = "in_progress", "potluck-a1-99192", 1203
	f.gh.mu.Unlock()
	if err := f.svc.EndJob(ctx, 99192, "over budget"); err != nil {
		t.Fatal(err)
	}
	eventuallyBox(t, "A served again on its box", func() bool {
		return f.jobs(t)[99191].Runner == "potluck-a1-99191-2" && f.liveOn(t, "a") == 1 && f.svc.Undone(ctx) == 0
	})
	if f.liveOn(t, "b") != 1 {
		t.Fatalf("B's own box with C on its runner: %d on b, want kept", f.liveOn(t, "b"))
	}
	startOn(t, f, 99193, 1203, "potluck-a1-99192", "pool:sb")
	eventually(t, "C carries B's box", func() bool {
		c := f.jobs(t)[99193]
		return f.svc.Undone(ctx) == 0 && c.State == "serving" && c.Runner == "potluck-a1-99192"
	})
	if b, want := f.jobs(t)[99192], "stop requested: over budget; not re-run"; b.State != "done" || b.Why != want {
		t.Errorf("B: %s, %q; want done, %q", b.State, b.Why, want)
	}
	if n := f.liveOn(t, "b"); n != 1 || slices.Contains(f.deleted(), "potluck-a1-99192") {
		t.Fatalf("C on B's box: %d on b, deleted %v; want kept", n, f.deleted())
	}
	if got := f.svc.StopCause(ctx, 99192); got != "program_stop" {
		t.Errorf("B's stop cause %q", got)
	}
}
