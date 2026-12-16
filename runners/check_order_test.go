package runners_test

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/sengirunners/potluck/runners"
)

// refusing is GitHub refusing the tokens of the repositories os name (404),
// the others' minted. Its oneTokens are read and changed under f.gh.mu.
func refusing(repos ...string) ([]*oneToken, func(w http.ResponseWriter, r *http.Request) bool) {
	var os []*oneToken
	for _, repo := range repos {
		os = append(os, &oneToken{repo: repo, status: http.StatusNotFound, msg: "Not Found"})
	}
	return os, func(w http.ResponseWriter, r *http.Request) bool {
		for _, o := range os {
			if o.refuse(w, r) {
				return true
			}
		}
		return false
	}
}

// Several repositories whose tokens GitHub will not mint, all sorting before
// a healthy one, hold it up no longer than one does once their refusals are
// known: their back-offs ending together do not stop round after round (each
// such stop backs the installation off twice as long), and when their
// refusals end the healthy repository's job is noticed in the next round.
func TestCheckSeveralRefusedReposFirstHoldUpNoOther(t *testing.T) {
	f := newFixture(t)
	bad := []string{"acme/b0", "acme/b1", "acme/b2", "acme/b3"}
	a := linked(t, f, append(bad, "acme/h")...)
	f.unreachable(t)
	os, refuse := refusing(bad...)
	f.gh.mu.Lock()
	a.refuse = refuse
	f.gh.mu.Unlock()
	f.rounds(80, 15*time.Second) // twenty minutes: their back-offs are at the catch-up interval
	// A job queued at each moment of two whole back-off cycles.
	worst := 0
	for i := range int64(48) {
		worst = max(worst, f.noticed(t, a, "acme/h", 600+i, 6000+i, 40))
	}
	if worst > 3 {
		t.Errorf("acme/h's jobs noticed in up to %d rounds 15 s apart while the tokens of four repositories before it are refused, want 3", worst)
	}
	f.gh.mu.Lock()
	for _, o := range os {
		o.ended = true
	}
	f.gh.mu.Unlock()
	for i := range int64(24) {
		if k := f.noticed(t, a, "acme/h", 700+i, 7000+i, 40); k > 1 {
			t.Fatalf("acme/h's job %d noticed in %d rounds after the refusals ended, want the first", 7000+i, k)
		}
	}
}

// A budget that lists one repository a round, every answer counted, and the
// first repository's token refused: a round after one the budget cut goes on
// where it stopped, so the repositories after the busy one are still listed
// (a round that always began with the healthy one after the refused one would
// spend the budget on it and stop at the refused one again).
func TestCheckATightBudgetStillReachesEveryRepoPastARefusedOne(t *testing.T) {
	f := newFixtureStarting(t, nil, func(s *runners.Service) { s.PollBudget = 3 * 240 }) // three counted calls a round 15 s apart
	a := linked(t, f, "acme/a", "acme/b", "acme/c")
	f.unreachable(t)
	f.clock.advance(2 * time.Hour)
	_, refuse := refusing("acme/a")
	f.gh.mu.Lock()
	a.churn = true
	a.refuse = refuse
	f.gh.mu.Unlock()
	f.rounds(720, 15*time.Second) // three hours
	b, c := f.count(a, "runs acme/b"), f.count(a, "runs acme/c")
	if c < b*3/4 {
		t.Errorf("acme/c's runs listed %d times in three hours (acme/b's %d), want as often as acme/b's", c, b)
	}
}

// The App removed (GitHub has no such installation): twenty connected
// repositories cost one token request a round, the installation backing off
// to the catch-up interval, as one repository does: nine in thirty minutes.
func TestCheckARemovedAppAsksLittleForManyRepos(t *testing.T) {
	f := newFixture(t)
	var repos []string
	for i := range 20 {
		repos = append(repos, fmt.Sprintf("acme/r%02d", i))
	}
	a := linked(t, f, repos...)
	f.unreachable(t)
	f.clock.advance(2 * time.Hour) // every token of the linking is gone
	_, refuse := refusing(repos...)
	f.gh.mu.Lock()
	a.refuse = refuse
	f.gh.mu.Unlock()
	f.rounds(121, 15*time.Second) // thirty minutes
	if n := f.count(a, "token"); n > 9 {
		t.Errorf("tokens asked for %d times in thirty minutes for twenty repositories, want 9 (one installation backing off)", n)
	}
}

// busyRepo connects acme/busy, with runs runs of each status that may wait
// for a runner, ahead of the healthy repositories, and makes lists (as
// fakeActions.changing names them) change on every answer.
func busyRepo(t *testing.T, f *fixture, runs int, lists []string, healthy ...string) *fakeActions {
	t.Helper()
	a := linked(t, f, append([]string{"acme/busy"}, healthy...)...)
	f.unreachable(t)
	f.gh.mu.Lock()
	defer f.gh.mu.Unlock()
	a.changing = map[string]bool{}
	for _, l := range lists {
		a.changing[l] = true
	}
	id := int64(100000)
	for _, st := range []string{"queued", "in_progress", "waiting"} {
		for range runs {
			id++
			a.runs["acme/busy"] = append(a.runs["acme/busy"], &fakeRun{id: id, status: st, private: true})
		}
	}
	return a
}

// noticedSoon queues jobs of each healthy repository, one at a time, and
// fails if one is noticed later than most rounds 15 s apart.
func noticedSoon(t *testing.T, f *fixture, a *fakeActions, most int, healthy ...string) {
	t.Helper()
	for i, h := range healthy {
		for k := range int64(3) {
			run := 600 + int64(i)*10 + k
			if n := f.noticed(t, a, h, run, run*10, most); n > most {
				t.Fatalf("%s's job not noticed in %d rounds 15 s apart beside a busy repository, want %d at most", h, most, most)
			}
		}
	}
}

// At the default budget (about six counted calls a 15 s round), a
// repository whose run lists are nine pages that change on every answer
// costs more than a round's refill: a round it begins and the budget cuts
// gives the next to the repository after it, so the others are still
// listed and their jobs noticed within a few rounds.
func TestCheckARepoWhoseListsCostMoreThanARoundHoldsUpNoOther(t *testing.T) {
	f := newFixture(t)
	healthy := []string{"acme/h1", "acme/h2"}
	a := busyRepo(t, f, 90, []string{"runs acme/busy"}, healthy...) // three pages of 30 a status
	f.rounds(40, 15*time.Second)                                    // ten minutes: the saved-up bucket is spent
	noticedSoon(t, f, a, 3, healthy...)
}

// At the default budget, a repository whose 300 runs' job lists change on
// every answer (its run lists do not) has more jobs to list than a round's
// refill: a round whose jobs the budget stops at it, its jobs listed first,
// gives the next to the repository after it, so the other repositories'
// jobs are still listed within a few rounds.
func TestCheckARepoWhoseJobsCostMoreThanARoundHoldsUpNoOther(t *testing.T) {
	f := newFixture(t)
	healthy := []string{"acme/h1", "acme/h2"}
	a := busyRepo(t, f, 100, []string{"jobs acme/busy"}, healthy...)
	f.rounds(40, 15*time.Second)
	noticedSoon(t, f, a, 6, healthy...)
}

// Two repositories whose run and job lists change on every answer, each
// costing about a round's refill, share the budget: the jobs of both are
// listed. (Passed over each time it began a round with the few calls the
// other's jobs had left, one of them never had a job listed again.)
func TestCheckTwoBusyReposShareTheBudget(t *testing.T) {
	for _, runs := range []int{40, 10} { // acme/second's runs a status, beside acme/busy's 40
		t.Run(fmt.Sprint(runs), func(t *testing.T) {
			f := newFixture(t)
			a := busyRepo(t, f, 40, []string{"runs acme/busy", "jobs acme/busy", "runs acme/second", "jobs acme/second"}, "acme/second")
			f.gh.mu.Lock()
			id := int64(200000)
			for _, st := range []string{"queued", "in_progress", "waiting"} {
				for range runs {
					id++
					a.runs["acme/second"] = append(a.runs["acme/second"], &fakeRun{id: id, status: st, private: true})
				}
			}
			ids := map[string][]int64{}
			for repo, rs := range a.runs {
				for _, r := range rs {
					ids[repo] = append(ids[repo], r.id)
				}
			}
			f.gh.mu.Unlock()
			listed := func(repo string) (n int) {
				for _, id := range ids[repo] {
					n += f.count(a, fmt.Sprint("jobs ", id))
				}
				return n
			}
			f.rounds(40, 15*time.Second) // ten minutes: the saved-up bucket is spent
			b0, s0 := listed("acme/busy"), listed("acme/second")
			f.rounds(240, 15*time.Second) // an hour
			b, s := listed("acme/busy")-b0, listed("acme/second")-s0
			if min(b, s) < max(b, s)/2 {
				t.Errorf("job lists asked for in an hour: acme/busy's %d, acme/second's %d, want neither less than half the other's", b, s)
			}
		})
	}
}

// Two busy repositories do not keep a healthy one's jobs waiting: one whose
// lists and jobs change on every answer, so that the budget cuts the lists
// at it, and one whose many job lists spend what is left.
func TestCheckTwoBusyReposHoldUpNoOther(t *testing.T) {
	f := newFixture(t)
	a := busyRepo(t, f, 40, []string{"runs acme/busy", "jobs acme/busy", "jobs acme/jobs"}, "acme/jobs", "acme/later")
	f.gh.mu.Lock()
	id := int64(200000)
	for _, st := range []string{"queued", "in_progress", "waiting"} {
		for range 90 {
			id++
			a.runs["acme/jobs"] = append(a.runs["acme/jobs"], &fakeRun{id: id, status: st, private: true})
		}
	}
	f.gh.mu.Unlock()
	f.rounds(40, 15*time.Second)
	noticedSoon(t, f, a, 20, "acme/later")
}
