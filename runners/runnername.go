package runners

import (
	"regexp"
	"strconv"
)

// The runner name is the one place a runner says which broker minted it and
// for which job: launch names it, and every reader that asks "is this runner
// ours, and for which job" parses it here.
//
// A name carries the App id of the broker that minted it:
// potluck-a<app>-<job>[-<n>]. One App is one broker (one webhook secret, one
// URL), so two brokers serving one repository under the same label (one per
// owner's Mac, docs/daemon.md "Two brokers, one repository") never mint the
// same name and never take each other's runner for their own: another App's
// runner is not ours anywhere (the orphan sweep, started, the poll). The
// "a" keeps the name unambiguous: potluck-<n>-<m> is job n, mint m.

// taggedRunner is the name launch gives: potluck-a<app>-<job>[-<n>].
var taggedRunner = regexp.MustCompile(`^potluck-a([0-9]+)-([0-9]+)(?:-([0-9]+))?$`)

// untaggedRunner is a name from before the App id was in it:
// potluck-<job>[-<n>], or zm-<job>[-<n>] from before the rename's step 2. It
// is still ours (cleaned up, adopted) when our record says launch minted it
// (mintedRunner), and still told apart from others' runners by that record.
var untaggedRunner = regexp.MustCompile(`^(potluck|zm)-([0-9]+)(?:-([0-9]+))?$`)

// runnerName is the name of the n-th runner launch mints for job (n counts
// from 1) and the request id key of its box (per pool, so untagged).
func (s *Service) runnerName(job int64, n int) (name, key string) {
	name, key = "potluck-a"+itoa(s.conf().GitHub.AppID)+"-"+itoa(job), "gh-"+itoa(job)
	if n > 1 {
		name, key = name+"-"+strconv.Itoa(n), key+"-"+strconv.Itoa(n)
	}
	return name, key
}

// parseRunner reads a name launch gives, or gave before the App id was in
// it: the job it was minted for and k, its mint for that job (1 without a
// suffix). ok is false for any other name, another App's among them.
func (s *Service) parseRunner(name string) (job, k int64, ok bool) {
	var jobPart, kPart string
	if m := taggedRunner.FindStringSubmatch(name); m != nil {
		app, err := strconv.ParseInt(m[1], 10, 64)
		if err != nil || app != s.conf().GitHub.AppID {
			return 0, 0, false
		}
		jobPart, kPart = m[2], m[3]
	} else if m := untaggedRunner.FindStringSubmatch(name); m != nil {
		jobPart, kPart = m[2], m[3]
	} else {
		return 0, 0, false
	}
	job, err := strconv.ParseInt(jobPart, 10, 64)
	if err != nil {
		return 0, 0, false
	}
	k = 1
	if kPart != "" {
		if k, err = strconv.ParseInt(kPart, 10, 64); err != nil {
			return 0, 0, false
		}
	}
	return job, k, true
}

// ours is whether launch, here, could have named a runner name.
func (s *Service) ours(name string) bool {
	_, _, ok := s.parseRunner(name)
	return ok
}
