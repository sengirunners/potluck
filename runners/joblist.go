package runners

// The one read of the broker's job rows: GET /v0/runners/jobs (JobView) and
// an embedding program's Job and Jobs (embed.go) both read readJobs, so a
// fact a row learns reaches every reader alike.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/core"
)

// Job phases (JobFacts.Phase), as far as the broker knows them.
const (
	PhaseQueued  = "queued"  // waiting for a runner on GitHub: to be served, or its box waits for it
	PhaseRunning = "running" // running on a box of the pool
	PhaseEnded   = "ended"   // GitHub ended it
)

// JobFacts are what a reader asks of a job beyond the broker's state, in
// the same words in every view of it (JobView, Job). An empty field (absent
// in JSON) is not known: a row recorded before the broker kept it, a fact
// GitHub has not given yet, or a daemon too old to say.
type JobFacts struct {
	// Name and Workflow are the job's and its workflow's names as GitHub shows
	// them: one line, no control characters, at most 200 characters.
	Name       string `json:"name,omitempty"`
	Workflow   string `json:"workflow,omitempty"`
	RunAttempt int    `json:"run_attempt,omitempty"`
	// URL is the job's page on GitHub.
	URL string `json:"url,omitempty"`
	// Phase is PhaseQueued, PhaseRunning or PhaseEnded; "" when the broker
	// does not know (a job it ignored, gave up on, or saw run elsewhere, until
	// GitHub ends it).
	Phase string `json:"phase,omitempty"`
	// Conclusion is GitHub's word for how the job ended: success, failure,
	// cancelled, timed_out, skipped, neutral, action_required, ...
	Conclusion string `json:"conclusion,omitempty"`
	// RanHere is whether a box of the pool ran the job: true once it started
	// on a runner the broker minted, false once GitHub has it on, or ended it
	// on, another runner; nil while not known (GitHub ending a job without
	// naming a runner says neither). RanOn is the box
	// binding it ran on, where known: another job's box when it took that
	// job's runner, so not always Target.
	RanHere *bool  `json:"ran_here,omitempty"`
	RanOn   string `json:"ran_on,omitempty"`
}

// JobView is one job as GET /v0/runners/jobs shows it.
type JobView struct {
	ID          int64    `json:"job_id"`
	Repo        string   `json:"repo"`
	Run         int64    `json:"run_id"`
	Labels      []string `json:"labels"`
	State       string   `json:"state"`
	Why         string   `json:"why,omitempty"`
	Target      string   `json:"target,omitempty"` // the box binding it was placed on: <binding>@<machine> for a host's
	Runner      string   `json:"runner,omitempty"`
	Created     string   `json:"created"`
	Updated     string   `json:"updated"`
	LimitS      int      `json:"limit_s"`
	LimitSource string   `json:"limit_source"`
	StartedAt   int64    `json:"started_at,omitempty"`
	Deadline    int64    `json:"deadline,omitempty"`
	EndedAt     int64    `json:"ended_at,omitempty"` // GitHub's completed_at, or when the broker saw the end
	JobFacts
}

// jobRow is one row as readJobs reads it: the view, and what only Job shows.
type jobRow struct {
	JobView
	installation  int64
	area          string // its installation's link's ("" unlinked)
	handle        string // its own row's box
	runs          int64  // the job on its own row's box (0: none yet)
	carrier       int64  // the row whose box it runs on now (0: none)
	carrierTarget string
	carrierHandle string
}

// jobSelect reads rows of runners_jobs j with their link l and the row c
// whose box the job runs on now: a serving row whose runner it took (runs),
// its own first (x.runs is the job, so x.job = x.runs is its own row).
const jobSelect = `SELECT j.job, j.repo, j.run, j.labels, j.state, j.why, j.target, j.runner, j.created, j.updated, j.limit_s, j.limit_source,
	j.started_at, j.deadline, j.stop_cause, j.ended_at, j.name, j.workflow, j.attempt, j.conclusion, j.ran, j.ran_on,
	j.installation, coalesce(l.area, ''), j.handle, j.runs, coalesce(c.job, 0), coalesce(c.target, ''), coalesce(c.handle, '')
	FROM runners_jobs j LEFT JOIN runners_links l ON l.installation = j.installation
	LEFT JOIN runners_jobs c ON c.job = (SELECT x.job FROM runners_jobs x WHERE x.state = '` + jobServing + `' AND x.runs = j.job AND x.handle != ''
		ORDER BY x.job != x.runs LIMIT 1) `

// readJobs reads the rows jobSelect finds with where (its WHERE and ORDER BY
// clauses, args their values).
func (s *Service) readJobs(ctx context.Context, where string, args ...any) ([]jobRow, error) {
	rows, err := s.db().QueryContext(ctx, jobSelect+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	web := s.conf().GitHub.WebURL
	out := []jobRow{}
	for rows.Next() {
		var r jobRow
		var labels, stopCause string
		var created, updated int64
		var ran int
		if err := rows.Scan(&r.ID, &r.Repo, &r.Run, &labels, &r.State, &r.Why, &r.Target, &r.Runner, &created, &updated, &r.LimitS, &r.LimitSource,
			&r.StartedAt, &r.Deadline, &stopCause, &r.EndedAt, &r.Name, &r.Workflow, &r.RunAttempt, &r.Conclusion, &ran, &r.RanOn,
			&r.installation, &r.area, &r.handle, &r.runs, &r.carrier, &r.carrierTarget, &r.carrierHandle); err != nil {
			return nil, err
		}
		if why := timeoutReason(stopCause, r.LimitS, r.LimitSource); why != "" {
			r.Why = why
		}
		_ = json.Unmarshal([]byte(labels), &r.Labels)
		r.Created, r.Updated = time.Unix(created, 0).UTC().Format(time.RFC3339), time.Unix(updated, 0).UTC().Format(time.RFC3339)
		r.URL = jobURL(web, r.Repo, r.Run, r.ID)
		r.Phase = phaseOf(r.State, r.EndedAt, r.Conclusion, ran, r.carrier != 0)
		r.RanHere, r.RanOn = ranOf(ran, r.RanOn, r.carrier != 0, r.carrierTarget)
		out = append(out, r)
	}
	return out, rows.Err()
}

// phaseOf is a job's phase from its row: ended once GitHub ended it; not
// known while GitHub has it on a runner the broker did not mint (ranNot),
// whatever its row still holds (a box kept for a job on its runner); running
// while a box of the pool runs it (carried) or it runs on another job's
// runner (jobRunning); queued while it waits to be served or its own box
// waits for it, which a row serving another job that took its runner does
// too (GitHub has it queued). Else not known.
func phaseOf(state string, endedAt int64, conclusion string, ran int, carried bool) string {
	switch {
	case endedAt > 0 || conclusion != "":
		return PhaseEnded
	case ran == ranNot:
		return ""
	case carried || state == jobRunning:
		return PhaseRunning
	case state == jobWaiting || state == jobTaken || state == jobServing:
		return PhaseQueued
	}
	return ""
}

// ranOf is JobFacts.RanHere and RanOn from a row's ran and ran_on (jobfacts.go)
// and the box it runs on now, if any: a job a box of the pool runs (carried)
// ran here whatever its row recorded before ran was kept.
func ranOf(ran int, on string, carried bool, carrierTarget string) (*bool, string) {
	here, not := true, false
	switch {
	case ran == ranHere:
		return &here, on
	case ran == ranNot:
		return &not, ""
	case carried:
		return &here, carrierTarget
	}
	return nil, ""
}

// jobURL is job's page on GitHub (web: its web URL), "" without a run or a
// repository named owner/name.
func jobURL(web, repo string, run, job int64) string {
	owner, name, ok := strings.Cut(repo, "/")
	if !ok || owner == "" || name == "" || strings.Contains(name, "/") || run <= 0 || job <= 0 {
		return ""
	}
	return web + "/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/actions/runs/" + itoa(run) + "/job/" + itoa(job)
}

// jobs is GET /v0/runners/jobs: the latest jobs (?limit, default 50, at
// most 500) of links in the caller's readable areas, newest first.
func (s *Service) jobs(r *http.Request) (any, error) {
	ctx := r.Context()
	p, err := s.readPool(r, s.readablePool)
	if err != nil {
		return nil, err
	}
	limit := 50
	if v := r.URL.Query().Get("limit"); v != "" {
		if n, err := strconv.Atoi(v); err != nil || n < 1 || n > 500 {
			return nil, api.Errorf(api.CodeBadRequest, "limit is 1 to 500")
		} else {
			limit = n
		}
	}
	areaSQL, args := core.SubjectOf(ctx).Scope.AreaSQL(p.ID, "l.area", authz.Read)
	rows, err := s.readJobs(ctx, `WHERE l.project = ? AND `+areaSQL+` ORDER BY j.updated DESC, j.job DESC LIMIT ?`,
		append(append([]any{p.ID}, args...), limit)...)
	if err != nil {
		return nil, err
	}
	out := make([]JobView, 0, len(rows))
	for _, r := range rows {
		r.Repo = jobText(r.Repo)
		out = append(out, r.JobView)
	}
	return poolAnswer(r, p, "jobs", out), nil
}
