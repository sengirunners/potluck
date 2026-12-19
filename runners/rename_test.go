package runners_test

import "testing"

// The broker names new runners potluck-a<app>-<job>[-n], its App id in the
// name, and still takes untagged potluck-<job>[-n] and zm-<job>[-n] (a step 1
// build's) as its own, so old runners are cleaned up (H8). Another App's
// runner (another broker's) is never ours; anything else is someone else's.
func TestRunnerNames(t *testing.T) {
	f := newFixture(t)
	type parsed struct {
		job, k int64
		ok     bool
	}
	for name, want := range map[string]parsed{
		"zm-123": {123, 1, true}, "zm-123-2": {123, 2, true}, "potluck-123": {123, 1, true}, "potluck-123-2": {123, 2, true},
		"zm-abc": {}, "potluck-": {}, "other-123": {}, "zm-runners": {}, "potluck-123-x": {},
		"potluck-build": {}, "potluck-runners": {},
		"potluck-a1-123": {123, 1, true}, "potluck-a1-123-4": {123, 4, true},
		"potluck-a2-123": {}, "potluck-a2-123-4": {}, "potluck-a-123": {}, "potluck-a1-": {}, "potluck-a1-123-x": {}, "zm-a1-123": {},
	} {
		job, k, ok := f.svc.ParseRunner(name)
		if got := (parsed{job, k, ok}); got != want {
			t.Errorf("%q: parsed %+v, want %+v", name, got, want)
		}
	}
	for _, c := range []struct {
		n         int
		name, key string
	}{{1, "potluck-a1-77", "gh-77"}, {2, "potluck-a1-77-2", "gh-77-2"}} {
		name, key := f.svc.RunnerName(77, c.n)
		if name != c.name || key != c.key {
			t.Errorf("mint %d: %s, %s; want %s, %s", c.n, name, key, c.name, c.key)
		}
		if job, k, ok := f.svc.ParseRunner(name); !ok || job != 77 || k != int64(c.n) {
			t.Errorf("%s reads back as job %d mint %d (ours %v)", name, job, k, ok)
		}
	}
}
