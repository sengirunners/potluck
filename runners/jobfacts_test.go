package runners_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/runners"
)

// factEvent is a workflow_job delivery of acme/app with more of GitHub's
// fields for the job (name, workflow_name, runner_name, ...).
func factEvent(action string, job, run int64, labels []string, more map[string]any) []byte {
	wj := map[string]any{"id": job, "run_id": run, "labels": labels}
	maps.Copy(wj, more)
	b, _ := json.Marshal(map[string]any{"action": action, "installation": map[string]any{"id": inst},
		"repository": map[string]any{"id": repoID("acme/app"), "full_name": "acme/app", "private": true}, "workflow_job": wj})
	return b
}

// ran is a JobView's RanHere as text: yes, no, or unknown.
func ran(j runners.JobView) string {
	switch {
	case j.RanHere == nil:
		return "unknown"
	case *j.RanHere:
		return "yes"
	}
	return "no"
}

// A job's list entry names it, links its page, says whether it is queued,
// running or ended, how GitHub ended it, and whether a box of the pool ran
// it, from what GitHub's deliveries said, never from its why. Names from
// GitHub lose their control characters and are bounded. A job GitHub ended
// on another runner before a box took it did not run here; one whose facts
// no delivery gave says unknown.
func TestJobListSaysWhatTheJobIsAndWhereItRan(t *testing.T) {
	f := pinned(t, "a")
	ctx := context.Background()
	f.deliver(t, "workflow_job", factEvent("queued", 9601, 961, []string{"pool:sa"},
		map[string]any{"name": "Compile\x1b[2J (linux)\n", "workflow_name": "CI", "run_attempt": 2}))
	eventuallyBox(t, "job 9601 on box a", func() bool { return f.liveOn(t, "a") == 1 && f.svc.Undone(ctx) == 0 })
	j := f.jobs(t)[9601]
	if j.Name != "Compile[2J (linux)" || j.Workflow != "CI" || j.RunAttempt != 2 || !strings.HasSuffix(j.URL, "/acme/app/actions/runs/961/job/9601") {
		t.Errorf("served job's names and page: %+v", j)
	}
	if j.State != "serving" || j.Phase != runners.PhaseQueued || ran(j) != "unknown" || j.Conclusion != "" || j.EndedAt != 0 {
		t.Errorf("served job not started: state %s phase %q ran %s conclusion %q ended %d", j.State, j.Phase, ran(j), j.Conclusion, j.EndedAt)
	}

	f.started(t, 9601, 961, "acme/app", "potluck-a1-9601")
	eventually(t, "job 9601 running", func() bool { return f.jobs(t)[9601].Phase == runners.PhaseRunning })
	if j := f.jobs(t)[9601]; ran(j) != "yes" || j.RanOn != "a" || j.StartedAt == 0 {
		t.Errorf("running job: ran %s on %q, started %d", ran(j), j.RanOn, j.StartedAt)
	}

	end := time.Date(2026, 12, 31, 9, 30, 0, 0, time.UTC)
	f.deliver(t, "workflow_job", factEvent("completed", 9601, 961, []string{"pool:sa"},
		map[string]any{"conclusion": "success", "runner_name": "potluck-a1-9601", "completed_at": end.Format(time.RFC3339)}))
	eventuallyBox(t, "job 9601 done", func() bool { return f.jobs(t)[9601].State == "done" && f.liveOn(t, "a") == 0 })
	if j := f.jobs(t)[9601]; j.Phase != runners.PhaseEnded || j.Conclusion != "success" || ran(j) != "yes" || j.RanOn != "a" || j.EndedAt != end.Unix() || j.Name != "Compile[2J (linux)" {
		t.Errorf("passed job: %+v (ran %s)", j, ran(j))
	}

	// No box shares size sb: it waits, and GitHub runs it on another runner.
	long := strings.Repeat("x", 300)
	f.deliver(t, "workflow_job", factEvent("queued", 9602, 962, []string{"pool:sb"}, map[string]any{"name": long, "workflow_name": "Nightly"}))
	eventually(t, "job 9602 waiting", func() bool { return f.jobs(t)[9602].State == "waiting" })
	if j := f.jobs(t)[9602]; j.Phase != runners.PhaseQueued || ran(j) != "unknown" || len([]rune(j.Name)) != 200 || !strings.HasSuffix(j.Name, "...") {
		t.Errorf("waiting job: phase %q ran %s name %d characters", j.Phase, ran(j), len([]rune(j.Name)))
	}
	f.deliver(t, "workflow_job", factEvent("completed", 9602, 962, []string{"pool:sb"},
		map[string]any{"conclusion": "failure", "runner_name": "GitHub Actions 7"}))
	eventually(t, "job 9602 done", func() bool { return f.jobs(t)[9602].State == "done" })
	if j := f.jobs(t)[9602]; j.Phase != runners.PhaseEnded || j.Conclusion != "failure" || ran(j) != "no" || j.RanOn != "" || j.EndedAt == 0 {
		t.Errorf("job that ran elsewhere: %+v (ran %s)", j, ran(j))
	}

	// Labels the pool does not serve: ignored, and nothing said of it.
	f.deliver(t, "workflow_job", jobEvent("queued", 9603, 963, "acme/app", true, "pool", "gpu"))
	eventually(t, "job 9603 ignored", func() bool { return f.jobs(t)[9603].State == "ignored" })
	if j := f.jobs(t)[9603]; j.Name != "" || j.Phase != "" || ran(j) != "unknown" || j.Conclusion != "" {
		t.Errorf("ignored job with no names: %+v (ran %s)", j, ran(j))
	}

	// The program's own view of a job carries the same facts.
	pj, err := f.svc.Job(ctx, 9601)
	if err != nil || pj.Name != "Compile[2J (linux)" || pj.Conclusion != "success" || pj.RanHere == nil || !*pj.RanHere || pj.Phase != runners.PhaseEnded {
		t.Errorf("Job(9601): %+v, %v", pj, err)
	}
}

// When a job takes another job's runner and has a box of its own, the job
// the runner was minted for keeps carrying the box (serving) while GitHub
// still has it queued: its entry says queued, and the taker's says running
// on that box.
func TestJobListSaysARowCarryingAnotherJobIsQueued(t *testing.T) {
	f := pinned(t, "a", "b")
	f.gh.mu.Lock()
	f.gh.status[9611] = "queued"
	f.gh.mu.Unlock()
	f.serveOn(t, 9611, 971, "a")
	f.serveOn(t, 9612, 972, "b")
	startOn(t, f, 9612, 972, "potluck-a1-9611", "pool:sa")
	eventually(t, "job 9612 running on job 9611's box", func() bool { return f.jobs(t)[9612].Phase == runners.PhaseRunning })
	js := f.jobs(t)
	if a := js[9611]; a.State != "serving" || a.Phase != runners.PhaseQueued || ran(a) != "unknown" {
		t.Errorf("job 9611, its runner taken: state %s phase %q ran %s", a.State, a.Phase, ran(a))
	}
	if b := js[9612]; ran(b) != "yes" || b.RanOn != "a" || b.Target != "b" {
		t.Errorf("job 9612 on job 9611's box: ran %s on %q, placed on %q", ran(b), b.RanOn, b.Target)
	}
}

// factsAre fails t unless j says phase, conclusion and ranHere (yes, no or
// unknown), and that it ran on box on.
func factsAre(t *testing.T, what string, j runners.JobView, phase, conclusion, ranHere, on string) {
	t.Helper()
	if j.Phase != phase || j.Conclusion != conclusion || ran(j) != ranHere || j.RanOn != on {
		t.Errorf("%s: phase %q, conclusion %q, ran here %s on %q; want %q, %q, %s on %q (state %s, why %q)",
			what, j.Phase, j.Conclusion, ran(j), j.RanOn, phase, conclusion, ranHere, on, j.State, j.Why)
	}
}

// endedBox is an AnswerStatus answer: every box ended by itself.
func endedBox(_ string, h computeapi.RunTargetHandle, err error) (computeapi.RunTargetHandle, error) {
	if err == nil {
		h.State = "ended"
	}
	return h, err
}

// Wherever the broker learns of a job's end or of its runner, without a
// delivery saying so, the job's entry says it: GitHub's answer when a serve
// asks (it had completed, or runs on another runner by the time the job is
// served again), and when a box ended before its job started or was taken
// back after GitHub ended the job.
func TestJobListSaysWhatTheBrokerLearnsBesideDeliveries(t *testing.T) {
	ctx := context.Background()
	for _, tt := range []struct {
		name                                    string
		job                                     int64
		do                                      func(t *testing.T, f *fixture)
		why, phase, conclusion, ranHere, on, as string
	}{{
		name: "completed before it was served", job: 9621, why: "completed before it was served",
		do: func(t *testing.T, f *fixture) {
			f.gh.mu.Lock()
			f.gh.jobDone[9621], f.gh.conclusion[9621], f.gh.jobNames[9621] = true, "cancelled", "Lint"
			f.gh.mu.Unlock()
			f.deliver(t, "workflow_job", jobEvent("queued", 9621, 962, "acme/app", true, "pool:sa"))
		},
		phase: runners.PhaseEnded, conclusion: "cancelled", ranHere: "unknown", as: "Lint",
	}, {
		// 9632 takes 9631's runner with no box of its own: 9631 is served
		// again, and GitHub has it running on a runner of no box of the pool.
		name: "running elsewhere when served again", job: 9631, why: "running elsewhere: not served again",
		do: func(t *testing.T, f *fixture) {
			f.queued(9631)
			f.serveOn(t, 9631, 963, "a")
			f.gh.mu.Lock()
			f.gh.status[9631], f.gh.runnerOf[9631] = "in_progress", "hosted 3"
			f.gh.mu.Unlock()
			startOn(t, f, 9632, 964, "potluck-a1-9631", "pool:sa")
		},
		phase: "", ranHere: "no",
	}, {
		name: "its box ended before it started, GitHub ended it", job: 9641, why: "GitHub has it completed",
		do: func(t *testing.T, f *fixture) {
			f.queued(9641)
			f.serveOn(t, 9641, 965, "a")
			f.gh.mu.Lock()
			f.gh.jobDone[9641], f.gh.conclusion[9641] = true, "cancelled"
			f.gh.mu.Unlock()
			f.svc.AnswerStatus(endedBox)
		},
		phase: runners.PhaseEnded, conclusion: "cancelled", ranHere: "unknown",
	}, {
		name: "its box taken back after GitHub ended it", job: 9651, why: "the job had ended by then",
		do: func(t *testing.T, f *fixture) {
			f.serveOn(t, 9651, 966, "a")
			f.started(t, 9651, 966, "acme/app", "potluck-a1-9651")
			eventually(t, "the start applied", func() bool { return f.svc.Undone(ctx) == 0 })
			f.gh.mu.Lock()
			f.gh.jobDone[9651], f.gh.conclusion[9651] = true, "success"
			f.gh.mu.Unlock()
			f.takeBack(t, 9651)
		},
		phase: runners.PhaseEnded, conclusion: "success", ranHere: "yes", on: "a",
	}} {
		t.Run(tt.name, func(t *testing.T) {
			f := pinned(t, "a")
			tt.do(t, f)
			eventuallyBox(t, fmt.Sprintf("job %d: %s", tt.job, tt.why), func() bool {
				f.svc.Watch(ctx)
				j := f.jobs(t)[tt.job]
				return j.State == "done" && strings.Contains(j.Why, tt.why) && f.svc.Undone(ctx) == 0
			})
			j := f.jobs(t)[tt.job]
			factsAre(t, tt.name, j, tt.phase, tt.conclusion, tt.ranHere, tt.on)
			if j.Name != tt.as {
				t.Errorf("%s: name %q, want %q (GitHub's answer)", tt.name, j.Name, tt.as)
			}
		})
	}
}
