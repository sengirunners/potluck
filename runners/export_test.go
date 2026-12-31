package runners

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/issuers"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/runtarget/rt"
)

// HideTargets makes the named bindings' host go away as the broker sees it
// (a host daemon restarting, the network between host and authority down):
// they are not listed and their boxes do not answer, while the boxes
// themselves live on. No names: every host is back.
func (s *Service) HideTargets(names ...string) {
	s.flight.Lock()
	defer s.flight.Unlock()
	s.targets = nil
	if len(names) > 0 {
		s.targets = func(svc rt.Service) rt.Service { return hidden{svc, names} }
	}
}

type hidden struct {
	rt.Service
	names []string
}

func (h hidden) gone(target string) bool {
	for _, n := range h.names {
		if n == target {
			return true
		}
	}
	return false
}

func (h hidden) List(ctx context.Context, sub *authz.Subject, project string, describe bool) (computeapi.RunTargetList, error) {
	l, err := h.Service.List(ctx, sub, project, describe)
	var kept []computeapi.RunTargetView
	for _, t := range l.Targets {
		if !h.gone(t.Name) {
			kept = append(kept, t)
		}
	}
	l.Targets = kept
	return l, err
}

var errAway = api.Errorf(api.CodeUnavailable, "the host does not answer")

func (h hidden) Status(ctx context.Context, sub *authz.Subject, project, target, id string) (computeapi.RunTargetHandle, error) {
	if h.gone(target) {
		return computeapi.RunTargetHandle{}, errAway
	}
	return h.Service.Status(ctx, sub, project, target, id)
}

func (h hidden) Release(ctx context.Context, sub *authz.Subject, project, target, id string) (computeapi.RunTargetRelease, error) {
	if h.gone(target) {
		return computeapi.RunTargetRelease{}, errAway
	}
	return h.Service.Release(ctx, sub, project, target, id)
}

func (h hidden) Renew(ctx context.Context, sub *authz.Subject, project, target, id string, ttlS int) (computeapi.RunTargetHandle, error) {
	if h.gone(target) {
		return computeapi.RunTargetHandle{}, errAway
	}
	return h.Service.Renew(ctx, sub, project, target, id, ttlS)
}

// AnswerStatus puts f between the broker and what the run-target service
// answers for a box's status (target, and the real answer): a box that ended
// by itself, a host that answers for no handle. nil: as it is.
func (s *Service) AnswerStatus(f func(target string, h computeapi.RunTargetHandle, err error) (computeapi.RunTargetHandle, error)) {
	s.flight.Lock()
	defer s.flight.Unlock()
	s.targets = nil
	if f != nil {
		s.targets = func(svc rt.Service) rt.Service { return answered{svc, f} }
	}
}

type answered struct {
	rt.Service
	f func(string, computeapi.RunTargetHandle, error) (computeapi.RunTargetHandle, error)
}

func (a answered) Status(ctx context.Context, sub *authz.Subject, project, target, id string) (computeapi.RunTargetHandle, error) {
	h, err := a.Service.Status(ctx, sub, project, target, id)
	return a.f(target, h, err)
}

// Undone counts deliveries not yet applied (or still to be retried).
func (s *Service) Undone(ctx context.Context) (n int) {
	_ = s.db().QueryRowContext(ctx, `SELECT count(*) FROM runners_inbox WHERE done = 0`).Scan(&n)
	return n
}

// Fits is placement's ranking (place.go) for size and OS.
func Fits(views []computeapi.RunTargetView, size, os string, image ...string) ([]string, string) {
	w := want{size: size, os: os}
	if len(image) > 0 {
		w.image = image[0]
	}
	return fits(views, w, nil, nil, 3600)
}

// FitLabels passes labels through the broker's real parser and placement,
// replacing only the run-target listing with the supplied snapshot.
func (s *Service) FitLabels(views []computeapi.RunTargetView, labels []string) ([]string, string) {
	w, ours, why := s.labels(labels)
	if !ours || why != "" {
		return nil, "labels not served: " + why
	}
	got, why, err := s.place(context.Background(), nil, viewTargets{views: views}, link{}, w, s.jobTTL()+startupAllowance, false)
	if err != nil {
		panic(err)
	}
	var names []string
	for _, p := range got {
		names = append(names, p.name)
	}
	return names, why
}

type viewTargets struct {
	rt.Service
	views []computeapi.RunTargetView
}

func (v viewTargets) List(context.Context, *authz.Subject, string, bool) (computeapi.RunTargetList, error) {
	return computeapi.RunTargetList{Targets: v.views}, nil
}

// Pending counts runners_pending's states (any kind, live or not).
func (s *Service) Pending(ctx context.Context) (n int) {
	_ = s.db().QueryRowContext(ctx, `SELECT count(*) FROM runners_pending`).Scan(&n)
	return n
}

// RecordJob writes a runners_jobs row as a step 1 or earlier launch left it:
// job of inst's repo, ended a day ago (inside Sweep's 30-day retention), its
// runner named runner after mints mints.
func (s *Service) RecordJob(ctx context.Context, job, inst int64, repo, runner string, mints int) error {
	day := s.now().Add(-24 * time.Hour).Unix()
	_, err := s.db().ExecContext(ctx, `INSERT INTO runners_jobs (job, installation, repo, run, labels, state, runner, created, updated, mints)
		VALUES (?, ?, ?, 1, '[]', 'completed', ?, ?, ?, ?)`, job, inst, repo, runner, day, day, mints)
	return err
}

// BreakJobsLookup makes every per-runner record lookup fail (and Mend undoes
// it): the column mintedRunner reads is renamed.
func (s *Service) BreakJobsLookup(ctx context.Context, broken bool) error {
	from, to := "mints", "mints_gone"
	if !broken {
		from, to = to, from
	}
	_, err := s.db().ExecContext(ctx, `ALTER TABLE runners_jobs RENAME COLUMN `+from+` TO `+to)
	return err
}

// AfterRelease observes a host release after it happened but before its caller
// can commit its terminal row. It composes with AnswerStatus.
func (s *Service) AfterRelease(f func()) {
	s.flight.Lock()
	defer s.flight.Unlock()
	prior := s.targets
	s.targets = func(v rt.Service) rt.Service {
		if prior != nil {
			v = prior(v)
		}
		return releaseObserved{v, f}
	}
}

type releaseObserved struct {
	rt.Service
	after func()
}

func (v releaseObserved) Release(ctx context.Context, sub *authz.Subject, project, target, id string) (computeapi.RunTargetRelease, error) {
	h, err := v.Service.Release(ctx, sub, project, target, id)
	v.after()
	return h, err
}

// RefuseRelease models a temporary host failure before it releases a box.
func (s *Service) RefuseRelease(refuse func() bool) {
	s.flight.Lock()
	defer s.flight.Unlock()
	prior := s.targets
	s.targets = func(v rt.Service) rt.Service {
		if prior != nil {
			v = prior(v)
		}
		return releaseRefused{v, refuse}
	}
}

type releaseRefused struct {
	rt.Service
	refuse func() bool
}

func (v releaseRefused) Release(ctx context.Context, sub *authz.Subject, project, target, id string) (computeapi.RunTargetRelease, error) {
	if v.refuse() {
		return computeapi.RunTargetRelease{}, api.Errorf(api.CodeUnavailable, "temporary host failure")
	}
	return v.Service.Release(ctx, sub, project, target, id)
}

// ForgetRepoID leaves repo's connection as the upgrade (runners/0008) makes
// one: no repository id until GitHub's API names it.
func (s *Service) ForgetRepoID(ctx context.Context, repo string) error {
	_, err := s.db().ExecContext(ctx, `UPDATE runners_repos SET repo_id = 0 WHERE repo = ?`, repo)
	return err
}

// AnswerTargets makes the pool's listing views alone (a host whose describe
// failed, one whose advert lapsed and is not listed). nil: as it is.
func (s *Service) AnswerTargets(views []computeapi.RunTargetView) {
	s.flight.Lock()
	defer s.flight.Unlock()
	s.targets = nil
	if views != nil {
		s.targets = func(svc rt.Service) rt.Service { return viewTargets{svc, views} }
	}
}

// RecordServed writes a completed runners_jobs row of repo that target
// served for labels a day ago.
func (s *Service) RecordServed(ctx context.Context, job, inst int64, repo, target string, labels ...string) error {
	lb, _ := json.Marshal(labels)
	day := s.now().Add(-24 * time.Hour).Unix()
	_, err := s.db().ExecContext(ctx, `INSERT INTO runners_jobs (job, installation, repo, run, labels, state, target, created, updated)
		VALUES (?, ?, ?, 1, ?, 'completed', ?, ?, ?)`, job, inst, repo, string(lb), target, day, day)
	return err
}

// LinkAlso links installation to (account's) with the same pool token as
// installation from, and connects repo under it: a second installation of
// one pool.
func (s *Service) LinkAlso(ctx context.Context, from, to int64, account, repo string) error {
	if _, err := s.db().ExecContext(ctx, `INSERT INTO runners_links (installation, account, account_type, project, area, linked_by, token_id, created)
		SELECT ?, ?, account_type, project, area, linked_by, token_id, created FROM runners_links WHERE installation = ?`, to, account, from); err != nil {
		return err
	}
	_, err := s.db().ExecContext(ctx, `INSERT INTO runners_repos (repo, repo_id, installation, by, created) VALUES (?, 1, ?, 'test', 0)`, repo, to)
	return err
}

// CountLists counts the run-target listings the broker asks for from now
// on (it composes with AnswerTargets set before it).
func (s *Service) CountLists() *atomic.Int64 {
	s.flight.Lock()
	defer s.flight.Unlock()
	n := new(atomic.Int64)
	prior := s.targets
	s.targets = func(v rt.Service) rt.Service {
		if prior != nil {
			v = prior(v)
		}
		return listCounted{v, n}
	}
	return n
}

type listCounted struct {
	rt.Service
	n *atomic.Int64
}

func (v listCounted) List(ctx context.Context, sub *authz.Subject, project string, describe bool) (computeapi.RunTargetList, error) {
	v.n.Add(1)
	return v.Service.List(ctx, sub, project, describe)
}

// Every is how long the checker waits between rounds.
func (s *Service) Every() time.Duration { return s.every() }

// Awake sets the checker's heartbeat as if it had beaten since since with
// no sleep (the fixtures' tick is an hour: no beat comes on its own).
func (s *Service) Awake(since time.Time) {
	a := &s.checkState().awake
	a.mu.Lock()
	a.since, a.beat = since, since
	a.mu.Unlock()
}

// JobSecretsState is the state of job's newest job-grant row ("" none):
// planned, issuing, issued, failed or ended.
func (s *Service) JobSecretsState(ctx context.Context, job int64) string {
	var st string
	_ = s.db().QueryRowContext(ctx, `SELECT state FROM runners_job_secrets WHERE job = ? ORDER BY id DESC LIMIT 1`, job).Scan(&st)
	return st
}

// JobSecretsEver reports whether any of job's grant rows, not only its newest,
// reached a state other than planned: a job served again at once gets a new
// planned row, which hides the refused one from JobSecretsState.
func (s *Service) JobSecretsEver(ctx context.Context, job int64, state string) bool {
	var n int
	_ = s.db().QueryRowContext(ctx, `SELECT count(*) FROM runners_job_secrets WHERE job = ? AND (state = ? OR (? = '' AND state != 'planned'))`, job, state, state).Scan(&n)
	return n > 0
}

// LoseIssuing forgets which job grant rows this process is issuing, as a
// crash and restart would: the issueSecrets still running stands for the
// process that is gone.
func (s *Service) LoseIssuing() {
	s.issuingMu.Lock()
	defer s.issuingMu.Unlock()
	s.issuing = nil
}

// JobSecretsRows is how many job-grant rows job has.
func (s *Service) JobSecretsRows(ctx context.Context, job int64) (n int) {
	_ = s.db().QueryRowContext(ctx, `SELECT COUNT(*) FROM runners_job_secrets WHERE job = ?`, job).Scan(&n)
	return n
}

// AgeJobSecrets moves job's job-grant rows' last change back by d.
func (s *Service) AgeJobSecrets(ctx context.Context, job int64, d time.Duration) error {
	_, err := s.db().ExecContext(ctx, `UPDATE runners_job_secrets SET updated = updated - ? WHERE job = ?`, int64(d/time.Second), job)
	return err
}

// ServeAgainKeepingBox queues job to be served again as when its box was
// taken back, but leaves that box running: as when the release did not
// reach its host.
func (s *Service) ServeAgainKeepingBox(ctx context.Context, job int64) error {
	j, err := s.job(ctx, job)
	if err != nil {
		return err
	}
	if _, err := s.db().ExecContext(ctx, `UPDATE runners_jobs SET state = ?, handle = '', updated = ? WHERE job = ?`, jobTaken, s.now().Unix(), job); err != nil {
		return err
	}
	return s.requeue(ctx, job, j.runner)
}

// Stored counts every delivery in the inbox, applied or not.
func (s *Service) Stored(ctx context.Context) (n int) {
	_ = s.db().QueryRowContext(ctx, `SELECT count(*) FROM runners_inbox`).Scan(&n)
	return n
}

// MayPublishCapacity is mayPublishCapacity (capacity.go).
var MayPublishCapacity = mayPublishCapacity

// Nudge is a box freed: every waiting serve is due now.
func (s *Service) Nudge(ctx context.Context) { s.nudge(ctx) }

// SettleTry settles one failed try of a stored serve delivery that has had
// attempts tries, fails of them failures in a row: a wait for a box when
// wait, else an error. It answers the delivery's fails, the gap to its next
// try and whether it was dropped. The delivery is held as a worker's for
// the test's life: no worker applies it.
func (s *Service) SettleTry(ctx context.Context, delivery string, attempts, fails int, wait bool) (int, time.Duration, bool, error) {
	now := s.now()
	s.flight.Lock()
	s.taking[laneServe][delivery] = true
	s.flight.Unlock()
	if _, err := s.db().ExecContext(ctx, `INSERT INTO runners_inbox (delivery, event, body, attempts, fails, next_at, received, lane) VALUES (?, 'workflow_job', x'', ?, ?, 0, ?, ?)
		ON CONFLICT(delivery) DO UPDATE SET attempts = excluded.attempts, fails = excluded.fails, done = 0`,
		delivery, attempts, fails, now.UnixNano(), laneServe); err != nil {
		return 0, 0, false, err
	}
	var err error = errors.New("database is locked (5) (SQLITE_BUSY)")
	if wait {
		err = &waitErr{why: "no box fits now"}
	}
	s.settle(ctx, laneServe, item{delivery: delivery, event: "workflow_job", tries: attempts, fails: fails, received: now.UnixNano()}, err)
	var next int64
	var done int
	if err := s.db().QueryRowContext(ctx, `SELECT fails, next_at, done FROM runners_inbox WHERE delivery = ?`, delivery).Scan(&fails, &next, &done); err != nil {
		return 0, 0, false, err
	}
	return fails, time.Unix(0, next).Sub(now), done == 2, nil
}

// RefusedBy is refusedBy, and Cooling whether placement skips target.
func (s *Service) RefusedBy(target string, retry time.Duration) { s.refusedBy(target, "no", retry) }
func (s *Service) Cooling(target string) bool                   { return s.cooling()[target] != "" }

// Reserves is how many of job's serves were used up (maxServes counts them).
func (s *Service) Reserves(ctx context.Context, job int64) int {
	j, err := s.job(ctx, job)
	if err != nil {
		return -1
	}
	return j.reserves
}

// SeedBounceReruns records that run of repo was re-run for bounces alone on
// its attempts 1..n (runners_reruns).
func (s *Service) SeedBounceReruns(ctx context.Context, repo string, run int64, n int) {
	for a := 1; a <= n; a++ {
		s.SeedBounceRerun(ctx, repo, run, a, true)
	}
}

// SeedBounceRerun records that the broker asked GitHub to re-run attempt of
// run of repo for bounces alone; asked, that GitHub took it.
func (s *Service) SeedBounceRerun(ctx context.Context, repo string, run int64, attempt int, asked bool) {
	s.SeedRerun(ctx, repo, run, attempt, asked, true)
}

// SeedRerun records that the broker asked GitHub to re-run attempt of run of
// repo, for bounces alone or (not bounced) for a host that took a box back;
// asked, that GitHub took it.
func (s *Service) SeedRerun(ctx context.Context, repo string, run int64, attempt int, asked, bounced bool) {
	_, _ = s.db().ExecContext(ctx, `INSERT OR REPLACE INTO runners_reruns (repo, run, attempt, updated, asked, bounced) VALUES (?, ?, ?, ?, ?, ?)`,
		repo, run, attempt, s.now().Unix(), asked, bounced)
}

// Reruns is run of repo's records of the broker's re-runs for bounces alone
// (bounced) or for host loss (not): attempt -> asked.
func (s *Service) Reruns(ctx context.Context, repo string, run int64, bounced bool) map[int]bool {
	out := map[int]bool{}
	rows, err := s.db().QueryContext(ctx, `SELECT attempt, asked FROM runners_reruns WHERE repo = ? AND run = ? AND bounced = ?`, repo, run, bounced)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var a int
		var asked bool
		if rows.Scan(&a, &asked) == nil {
			out[a] = asked
		}
	}
	return out
}

// SeedLost records a lost job of a run's attempt, ended by GitHub or running.
func (s *Service) SeedLost(ctx context.Context, repo string, job, run int64, attempt int, ended bool) error {
	state := lostRunning
	if ended {
		state = lostEnded
	}
	_, err := s.db().ExecContext(ctx, `INSERT INTO runners_lost (job, installation, repo, run, attempt, state, why, updated)
		VALUES (?, 1, ?, ?, ?, ?, 'test', ?)`, job, repo, run, attempt, state, s.now().Unix())
	return err
}

// LostOf is lostOf's answer: the ended jobs, and how many still run.
func (s *Service) LostOf(ctx context.Context, repo string, run int64, attempt int) (ended []int64, running int, err error) {
	jobs, running, err := s.lostOf(ctx, repo, run, attempt)
	for _, j := range jobs {
		ended = append(ended, j.job)
	}
	return ended, running, err
}

// LostWhy is job's runners_lost record: why, and whether it is a bounce
// ("" when it has none).
func (s *Service) LostWhy(ctx context.Context, job int64) (why string, bounced bool) {
	_ = s.db().QueryRowContext(ctx, `SELECT why, bounced FROM runners_lost WHERE job = ?`, job).Scan(&why, &bounced)
	return why, bounced
}

// StopCause is job id's stop_cause: why the broker ended it itself ("" none).
func (s *Service) StopCause(ctx context.Context, id int64) (cause string) {
	_ = s.db().QueryRowContext(ctx, `SELECT stop_cause FROM runners_jobs WHERE job = ?`, id).Scan(&cause)
	return cause
}

// EndJobSecrets is the job-grant part of GitHub's completed for job alone
// (endJobSecrets), as when it is applied while another job's in_progress on
// job's runner is being decided.
func (s *Service) EndJobSecrets(ctx context.Context, job int64) error {
	return s.endJobSecrets(ctx, job)
}

// FailRecordIssued makes the UPDATE that records a job grant row issued fail
// with SQLITE_BUSY its first n times (every time when n < 0), with no pause
// between tries; it returns the tries made so far and a restore.
func FailRecordIssued(n int) (tries func() int, restore func()) {
	old, pause := recordIssuedExec, recordIssuedPause
	recordIssuedPause = time.Millisecond
	var mu sync.Mutex
	count := 0
	recordIssuedExec = func(ctx context.Context, db *sql.DB, q string, args ...any) (sql.Result, error) {
		mu.Lock()
		count++
		fail := n < 0 || count <= n
		mu.Unlock()
		if fail {
			return nil, errors.New("database is locked (5) (SQLITE_BUSY)")
		}
		return old(ctx, db, q, args...)
	}
	return func() int { mu.Lock(); defer mu.Unlock(); return count },
		func() { recordIssuedExec, recordIssuedPause = old, pause }
}

// JobSecretsHeldBy is the state of the newest job grant row job holds.
func (s *Service) JobSecretsHeldBy(ctx context.Context, job int64) (string, error) {
	var state string
	err := s.db().QueryRowContext(ctx, `SELECT state FROM runners_job_secrets WHERE holder = ? ORDER BY id DESC LIMIT 1`, job).Scan(&state)
	return state, err
}

// SecretsFailedState is the state of a job grant row that got nothing.
const SecretsFailedState = secretsFailed

// IssuingNow is how many job grant rows this process is issuing: an
// issueSecrets or takeOver still running, marker write included.
func (s *Service) IssuingNow() int {
	s.issuingMu.Lock()
	defer s.issuingMu.Unlock()
	return len(s.issuing)
}

// HostAwayFrom makes the issue of every credential after the first n fail as
// its box's host being out of touch, until back is called; tries counts those
// failures. The pause between tries is short. restore undoes it all.
func HostAwayFrom(n int) (tries func() int, back, restore func()) {
	var mu sync.Mutex
	calls, missed, away := 0, 0, true
	one, pause := issueOne, awayPause
	awayPause = 5 * time.Millisecond
	issueOne = func(ctx context.Context, iss issuers.Minter, req issuers.Request) error {
		mu.Lock()
		gone := away && calls >= n
		if gone {
			missed++
		} else {
			calls++
		}
		mu.Unlock()
		if gone {
			return fmt.Errorf("no run target: %w", issuers.ErrHostAway)
		}
		return one(ctx, iss, req)
	}
	return func() int { mu.Lock(); defer mu.Unlock(); return missed },
		func() { mu.Lock(); defer mu.Unlock(); away = false },
		func() { issueOne, awayPause = one, pause }
}

// RunnerName is the name and box request key of the n-th runner launch mints
// for job.
func (s *Service) RunnerName(job int64, n int) (name, key string) { return s.runnerName(job, n) }

// ParseRunner is what the broker reads from a runner's name: the job it was
// minted for and its mint, or not ours.
func (s *Service) ParseRunner(name string) (job, k int64, ok bool) { return s.parseRunner(name) }

// Delivered is whether the inbox holds delivery id, applied or not.
func (s *Service) Delivered(ctx context.Context, id string) bool {
	var n int
	_ = s.db().QueryRowContext(ctx, `SELECT count(*) FROM runners_inbox WHERE delivery = ?`, id).Scan(&n)
	return n > 0
}

// Tried is whether delivery id was applied at least once: settled, or due
// again after a try.
func (s *Service) Tried(ctx context.Context, id string) bool {
	var n int
	_ = s.db().QueryRowContext(ctx, `SELECT count(*) FROM runners_inbox WHERE delivery = ? AND (done != 0 OR attempts > 0)`, id).Scan(&n)
	return n > 0
}

// RefuseKeep makes the next n writes that serve an ended record again (done
// to serving: keepTaken's) fail; n < 0: every one.
func (s *Service) RefuseKeep(ctx context.Context, n int) error {
	if _, err := s.db().ExecContext(ctx, `CREATE TABLE IF NOT EXISTS test_refuse_keep (n INTEGER NOT NULL)`); err != nil {
		return err
	}
	if _, err := s.db().ExecContext(ctx, `DELETE FROM test_refuse_keep`); err != nil {
		return err
	}
	if _, err := s.db().ExecContext(ctx, `INSERT INTO test_refuse_keep (n) VALUES (?)`, n); err != nil {
		return err
	}
	_, err := s.db().ExecContext(ctx, `CREATE TRIGGER IF NOT EXISTS test_refuse_keep BEFORE UPDATE OF state ON runners_jobs
		WHEN OLD.state = 'done' AND NEW.state = 'serving' AND (SELECT n FROM test_refuse_keep) != 0
		BEGIN UPDATE test_refuse_keep SET n = n - 1; SELECT RAISE(FAIL, 'keep refused'); END`)
	return err
}

// WhenApplied has f called with each delivery a worker applied, before it is
// settled. It answers the restore.
func WhenApplied(f func(delivery string)) (restore func()) {
	old := applied
	applied = f
	return func() { applied = old }
}

// FailLinkReadsIn makes the first n reads of a link (s.link) made from
// within the broker's function fn (its name, a method's without its
// receiver) fail as the database failing; every other read is as before. It
// returns the reads it failed so far and a restore.
func FailLinkReadsIn(fn string, n int) (failed func() int, restore func()) {
	return alterLinkReadsIn(fn, n, func(link, error) (link, error) {
		return link{}, errors.New("database is locked (5) (SQLITE_BUSY)")
	})
}

// UnsubscribedLinkReadsIn is FailLinkReadsIn with the link read but its
// token one no subscription holds, as a link whose token was revoked: the
// broker cannot act for the link on its boxes (poolSubject fails).
func UnsubscribedLinkReadsIn(fn string, n int) (altered func() int, restore func()) {
	return alterLinkReadsIn(fn, n, func(l link, err error) (link, error) {
		l.tokenID = "no-such-token"
		return l, err
	})
}

// alterLinkReadsIn passes the first n link reads made from within fn
// through alter.
func alterLinkReadsIn(fn string, n int, alter func(link, error) (link, error)) (altered func() int, restore func()) {
	old := readLink
	var mu sync.Mutex
	count := 0
	readLink = func(ctx context.Context, db *sql.DB, installation int64) (link, error) {
		pcs := make([]uintptr, 32)
		frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
		for {
			f, more := frames.Next()
			if strings.HasSuffix(f.Function, "."+fn) {
				mu.Lock()
				hit := count < n
				if hit {
					count++
				}
				mu.Unlock()
				if hit {
					return alter(old(ctx, db, installation))
				}
				break
			}
			if !more {
				break
			}
		}
		return old(ctx, db, installation)
	}
	return func() int { mu.Lock(); defer mu.Unlock(); return count }, func() { readLink = old }
}

// EndRecorded is whether job's end is recorded (Job.Ended).
func (s *Service) EndRecorded(ctx context.Context, job int64) bool {
	var n int
	err := s.db().QueryRowContext(ctx, `SELECT count(*) FROM runners_jobs WHERE job = ? AND ended_at != 0`, job).Scan(&n)
	return err == nil && n == 1
}

// RoomGap is roomGap, and Kick wakes the serve lane after a clock step.
func (s *Service) RoomGap(waited time.Duration) time.Duration { return s.roomGap(waited) }
func (s *Service) Kick()                                      { s.kick(laneServe) }

// Backing reports whether every open serve delivery has its next try ahead:
// the last one was settled, so a clock step cannot fall inside it.
func (s *Service) Backing() bool {
	var due int
	err := s.db().QueryRow(`SELECT count(*) FROM runners_inbox WHERE done = 0 AND lane = ? AND next_at <= ?`, laneServe, s.now().UnixNano()).Scan(&due)
	return err == nil && due == 0
}

// RoomTry is the gap settle gives a job no box took, after attempts earlier
// tries and a wait of waited.
func (s *Service) RoomTry(ctx context.Context, attempts int, waited time.Duration) (time.Duration, error) {
	now := s.now()
	const id = "room-try"
	s.flight.Lock()
	s.taking[laneServe][id] = true
	s.flight.Unlock()
	if _, err := s.db().ExecContext(ctx, `INSERT OR REPLACE INTO runners_inbox (delivery, event, body, attempts, fails, next_at, received, lane) VALUES (?, 'workflow_job', x'', ?, 0, 0, ?, ?)`,
		id, attempts, now.Add(-waited).UnixNano(), laneServe); err != nil {
		return 0, err
	}
	s.settle(ctx, laneServe, item{delivery: id, event: "workflow_job", tries: attempts, received: now.Add(-waited).UnixNano()}, &waitErr{why: "full", room: true})
	var next int64
	err := s.db().QueryRowContext(ctx, `SELECT next_at FROM runners_inbox WHERE delivery = ?`, id).Scan(&next)
	return time.Unix(0, next).Sub(now).Round(time.Second), err
}

const (
	PlaceMax = placeMax
	MaxMints = maxMints
)

// NotePhases reads the jobs' phases once and publishes their changes
// (poolview.go), as the phase loop does every PhaseEvery.
func (s *Service) NotePhases(ctx context.Context) { s.notePhases(ctx) }

// ForgetPhases makes the next phase read the first one after a start.
func (s *Service) ForgetPhases() {
	s.phases.mu.Lock()
	defer s.phases.mu.Unlock()
	s.phases.last, s.phases.at = nil, 0
}
