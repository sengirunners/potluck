package runners

// The broker's jobs in a pool's view (poolview): the open jobs of the
// pool's links in the caller's readable areas, those ended in the last hour
// and each machine's newest of the last day, each read by readJobs and given
// the view's phase; and the event that tells a reader a job's phase changed
// (EventJobPhase), from the same reads.
//
// Both read the open jobs through openIDs, which the state index answers:
// a read costs in proportion to the jobs open now, never to the history the
// broker keeps (30 days of rows).

import (
	"cmp"
	"context"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/events"
	"github.com/sengirunners/potluck/kit/store"
	"github.com/sengirunners/potluck/poolview"
)

// FailedWithin is how far back the view lists jobs the pool gave up on (or
// whose box was lost) that GitHub has not ended: a job GitHub cancelled
// while the broker did not hear is not listed as failed for weeks.
const FailedWithin = 24 * time.Hour

// viewMigrations index what the view and the phase watch read by: a job's
// state with its last change (the open jobs, and the failed ones of the
// last day, as ranges) and when GitHub ended it.
var viewMigrations = []store.Migration{
	{Kind: store.KindRegistry, Name: "runners/0023_view_indexes", Script: `DROP INDEX IF EXISTS runners_jobs_state;
CREATE INDEX runners_jobs_state ON runners_jobs (state, updated);
CREATE INDEX runners_jobs_ended ON runners_jobs (ended_at);`},
}

// openIDs is a subquery of the ids of the rows whose phase may be queued,
// running or failed (phaseOf's sets): waiting, served or running here, given
// up on or lost since its one argument (Unix seconds), or carried by another
// job's box. Every part is a range of the state index.
var openIDs = `SELECT job FROM runners_jobs WHERE state IN ('` + strings.Join([]string{jobWaiting, jobTaken, jobServing, jobRunning}, "','") + `')
	UNION ALL SELECT job FROM runners_jobs WHERE state IN ('` + jobFailed + `','` + jobLost + `') AND updated >= ?
	UNION ALL SELECT runs FROM runners_jobs WHERE state = '` + jobServing + `' AND runs != 0`

// openJobs is the WHERE clause (after l.project and the areas) of the jobs
// whose phase may be queued, running or failed, among openIDs (its
// argument the same), and not ended.
var openJobs = `j.job IN (` + openIDs + `) AND j.ended_at = 0 AND j.conclusion = '' AND (j.state IN ('` + strings.Join([]string{jobWaiting, jobTaken, jobServing, jobRunning}, "','") +
	`') OR c.job IS NOT NULL OR j.state IN ('` + jobFailed + `','` + jobLost + `'))`

// machineOfRow is the SQL of the machine part of the binding row x ran on
// ("" this machine), for a row a box of the pool ran (x.ran).
const machineOfRow = `(CASE WHEN instr(coalesce(nullif(x.ran_on, ''), x.target), '@') > 0
	THEN substr(coalesce(nullif(x.ran_on, ''), x.target), instr(coalesce(nullif(x.ran_on, ''), x.target), '@') + 1) ELSE '' END)`

// viewJobs is poolview's JobsFunc: project's jobs as sub may read them.
func (s *Service) viewJobs(ctx context.Context, sub *authz.Subject, project string, now time.Time) (*poolview.JobSet, string, error) {
	p, err := s.pool()
	if err != nil || p.ID != project {
		return nil, "the pool's machine runs no runner broker for it", nil
	}
	areaSQL, args := sub.Scope.AreaSQL(p.ID, "l.area", authz.Read)
	if !sub.Scope.WholeProject(p.ID) {
		// An empty list would look like a pool with no jobs (namedPool).
		var n int
		if err := s.db().QueryRowContext(ctx, `SELECT count(*) FROM runners_links l WHERE l.project = ? AND `+areaSQL,
			append([]any{p.ID}, args...)...).Scan(&n); err != nil {
			return nil, "", err
		}
		if n == 0 {
			return nil, "no GitHub account is linked to an area you read", nil
		}
	}
	scoped := func(more ...any) []any { return append(append([]any{p.ID}, args...), more...) }
	open, err := s.readJobs(ctx, `WHERE l.project = ? AND `+areaSQL+` AND `+openJobs+` ORDER BY j.updated DESC, j.job DESC LIMIT ?`,
		scoped(now.Add(-FailedWithin).Unix(), poolview.MaxOpenJobs+1)...)
	if err != nil {
		return nil, "", err
	}
	since := now.Add(-poolview.EndedWithin).Unix()
	ended, err := s.readJobs(ctx, `WHERE l.project = ? AND `+areaSQL+` AND (j.ended_at >= ? OR (j.ended_at = 0 AND j.conclusion != '' AND j.updated >= ?))
		ORDER BY j.updated DESC, j.job DESC LIMIT ?`, scoped(since, since, poolview.MaxEndedJobs)...)
	if err != nil {
		return nil, "", err
	}
	// Each machine's newest of the last day, so a quiet machine still shows
	// what it ran.
	xArea, xArgs := sub.Scope.AreaSQL(p.ID, "xl.area", authz.Read)
	recent, err := s.readJobs(ctx, `WHERE j.job IN (SELECT job FROM (SELECT x.job AS job, ROW_NUMBER() OVER (PARTITION BY `+machineOfRow+` ORDER BY x.ended_at DESC, x.job DESC) AS n
		FROM runners_jobs x JOIN runners_links xl ON xl.installation = x.installation
		WHERE x.ended_at >= ? AND x.ran = ? AND xl.project = ? AND `+xArea+`)
		WHERE n <= ?) ORDER BY j.updated DESC, j.job DESC LIMIT ?`,
		slices.Concat([]any{now.Add(-poolview.EndedPerMachineWithin).Unix(), ranHere, p.ID}, xArgs,
			[]any{poolview.EndedPerMachine, poolview.EndedPerMachine * poolview.MaxEndedMachines})...)
	if err != nil {
		return nil, "", err
	}
	for _, r := range recent {
		if !slices.ContainsFunc(ended, func(e jobRow) bool { return e.ID == r.ID }) {
			ended = append(ended, r)
		}
	}
	slices.SortStableFunc(ended, func(a, b jobRow) int { return cmp.Or(cmp.Compare(b.Updated, a.Updated), cmp.Compare(b.ID, a.ID)) })
	set := &poolview.JobSet{Jobs: []poolview.Job{}, Truncated: len(open) > poolview.MaxOpenJobs}
	if set.Truncated {
		open = open[:poolview.MaxOpenJobs]
	}
	// One that ended between the reads is in both: it is listed as ended.
	gone := make(map[int64]bool, len(ended))
	for _, r := range ended {
		gone[r.ID] = true
	}
	open = slices.DeleteFunc(open, func(r jobRow) bool { return gone[r.ID] })
	for _, r := range append(open, ended...) {
		set.Jobs = append(set.Jobs, s.viewJob(r))
	}
	return set, "", nil
}

// viewPhase is a row's phase in the view: its JobFacts.Phase, and failed for
// a row the broker gave up on or lost whose phase is not known otherwise.
func viewPhase(r jobRow) string {
	switch r.Phase {
	case PhaseQueued:
		return poolview.JobQueued
	case PhaseRunning:
		return poolview.JobRunning
	case PhaseEnded:
		return poolview.JobEnded
	}
	if r.State == jobFailed || r.State == jobLost {
		return poolview.JobFailed
	}
	return poolview.JobUnknown
}

// viewJob is r as the view shows it. Its Target is the box binding that
// runs or ran it, where a box of the pool did; Size and OS what its labels
// ask for (poolview.Join puts the box's in once it has one). Its Sandbox is
// the box that runs it, or its own that boots for it (Join keeps it only
// when the caller sees that box too).
func (s *Service) viewJob(r jobRow) poolview.Job {
	j := poolview.Job{ID: r.ID, Phase: viewPhase(r), State: r.State, Why: r.Why, Repo: jobText(r.Repo), Run: r.Run,
		Name: r.Name, Workflow: r.Workflow, RunAttempt: r.RunAttempt, URL: r.URL, Area: r.area,
		QueuedAt: r.Created, StartedAt: unixText(r.StartedAt), EndedAt: unixText(r.EndedAt), Conclusion: r.Conclusion, RanHere: r.RanHere}
	switch {
	case r.RanHere != nil && *r.RanHere:
		j.Target = cmp.Or(r.RanOn, r.Target)
	case j.Phase == poolview.JobRunning:
		j.Target = r.Target
	}
	switch {
	case j.Phase == poolview.JobFailed:
		j.FailedAt = r.Updated // the row's last change: the give-up or the loss
	case j.Phase == poolview.JobEnded:
	case r.carrier != 0:
		j.Sandbox = r.carrierHandle
	case r.State == jobServing && r.runs == 0:
		j.Sandbox = r.handle // its own box, booting for it
	}
	if w, ours, _ := s.labels(r.Labels); ours {
		j.Size, j.OS = w.size, w.os
	}
	return j
}

// unixText is t (Unix seconds) in RFC 3339, "" for 0.
func unixText(t int64) string {
	if t <= 0 {
		return ""
	}
	return time.Unix(t, 0).UTC().Format(time.RFC3339)
}

// maxFollowed bounds the jobs the phase watch follows past openIDs (those
// that left the open states and have not ended), and followChunk the ids one
// query names.
const (
	maxFollowed = 2 * poolview.MaxOpenJobs
	followChunk = 500
)

// phaseMemo is what the phase watch last read: each job's view phase and
// its row's last change, kept while the job is read.
type phaseMemo struct {
	mu   sync.Mutex
	last map[int64]phaseSeen
	at   int64 // Unix seconds of the last read (0: none yet)
}

type phaseSeen struct {
	phase   string
	updated int64 // the row's last change (Unix seconds)
}

// phaseLoop runs notePhases at once (it learns the phases) and then every
// PhaseEvery.
func (s *Service) phaseLoop(ctx context.Context) {
	defer s.wg.Done()
	s.notePhases(ctx)
	t := time.NewTicker(s.PhaseEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.notePhases(ctx)
		}
	}
}

// notePhases reads the pool's jobs whose phase may have changed since the
// last read and publishes EventJobPhase for each whose view phase changed,
// or that is new. The first read after a start only learns. It reads whether
// or not a stream is open: a watch that began with the first stream would
// learn a change made just after it opened, and never tell it.
//
// A read is openIDs (the state index), every row written since the last
// read (the updated index: each change of a job's state writes it), and the
// jobs it follows that left the open states without ending, at most
// maxFollowed and for FailedWithin after their last change, named
// followChunk at a time: a write that sets no updated (GitHub's end, the
// runner a job ran on) reaches only those, which is where it matters.
//
// Each change is sent once: a job's phase is remembered while it is read,
// an ended one too. A job first seen already ended or of unknown phase
// sends nothing unless its row is new since the last read and the pool
// served it; one the broker ignored (not the pool's to serve) never sends.
// A waiting job's row is rewritten on each retry; its phase is not, so that
// costs no event. The event is live, never stored: it says "read the view
// again", which is what is true, and three stored rows a job would fill a
// team pool's event log and its copies.
func (s *Service) notePhases(ctx context.Context) {
	p, err := s.pool()
	if err != nil || s.d.Events == nil {
		return
	}
	m := &s.phases
	m.mu.Lock()
	defer m.mu.Unlock()
	now := s.now()
	seeded := m.at != 0
	since := m.at - 1 // the second of the last read again: a write within it is not missed
	if !seeded {
		since = now.Unix() // the first read learns the open jobs, not every row kept
	}
	rows, err := s.readJobs(ctx, `WHERE l.project = ? AND (j.job IN (`+openIDs+`) OR j.updated >= ?)`,
		p.ID, now.Add(-FailedWithin).Unix(), since)
	if err != nil {
		s.logf("runners: job phases not read: %v", err)
		return
	}
	read := map[int64]bool{}
	for _, r := range rows {
		read[r.ID] = true
	}
	var follow []int64
	for id, seen := range m.last {
		if !read[id] && seen.phase != poolview.JobEnded && seen.updated >= now.Add(-FailedWithin).Unix() {
			follow = append(follow, id)
		}
	}
	if len(follow) > maxFollowed {
		slices.SortFunc(follow, func(a, b int64) int { return cmp.Compare(m.last[b].updated, m.last[a].updated) })
		follow = follow[:maxFollowed]
	}
	for chunk := range slices.Chunk(follow, followChunk) {
		q := `WHERE l.project = ? AND j.job IN (` + strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",") + `)`
		args := []any{p.ID}
		for _, id := range chunk {
			args = append(args, id)
		}
		more, err := s.readJobs(ctx, q, args...)
		if err != nil {
			s.logf("runners: job phases not read: %v", err)
			return
		}
		rows = append(rows, more...)
	}
	next := map[int64]phaseSeen{}
	for _, r := range rows {
		ph := viewPhase(r)
		updated := unixOf(r.Updated)
		old, known := m.last[r.ID]
		if _, dup := next[r.ID]; dup {
			continue
		}
		if !known && r.State == jobIgnored {
			continue // never the pool's to serve: not followed, never told
		}
		next[r.ID] = phaseSeen{phase: ph, updated: updated}
		switch {
		case !seeded || (known && old.phase == ph):
		case !known && (ph == poolview.JobEnded || ph == poolview.JobUnknown) && !newRow(r, since):
			// an ended or unknown row written again, not a change the watch saw
		case !known && ph == poolview.JobUnknown:
			// a new row whose phase is not known says nothing yet
		default:
			from := ""
			if known {
				from = old.phase
			}
			s.publishPhase(ctx, p.ID, p.Slug, r, from, ph)
		}
	}
	m.last, m.at = next, now.Unix()
}

// unixOf is t (RFC 3339) in Unix seconds, 0 when it does not parse.
func unixOf(t string) int64 {
	at, err := time.Parse(time.RFC3339, t)
	if err != nil {
		return 0
	}
	return at.Unix()
}

// newRow is whether r was recorded at or after since (Unix seconds).
func newRow(r jobRow, since int64) bool {
	return unixOf(r.Created) >= since
}

// publishPhase tells the readers of r's area that its phase went from old
// ("" a job first seen) to ph.
func (s *Service) publishPhase(ctx context.Context, project, pool string, r jobRow, old, ph string) {
	_, err := s.d.Events.Publish(context.WithoutCancel(ctx), events.Input{Type: poolview.EventJobPhase, Subject: strconv.FormatInt(r.ID, 10),
		Project: project, Area: r.area, Live: true,
		Data: poolview.JobPhase{Pool: pool, Job: r.ID, Repo: jobText(r.Repo), Name: r.Name, From: old, Phase: ph}})
	if err != nil {
		s.logf("runners: job %d phase event not published: %v", r.ID, err)
	}
}
