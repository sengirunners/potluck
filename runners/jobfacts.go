package runners

// A job's facts beyond the broker's state: what GitHub calls it, how GitHub
// ended it, and whether a box of the pool ran it. Each is recorded where
// GitHub says it (a delivery, or a job GitHub answered for another reason),
// never with a GitHub call of its own, and never read from a row's why.
// A fact not known is kept as unknown, never guessed: rows written before
// these columns say unknown until GitHub says otherwise.

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/sengirunners/potluck/ghapp"
	"github.com/sengirunners/potluck/kit/api/textclean"
	"github.com/sengirunners/potluck/kit/store"
)

// jobFactMigrations: name and workflow are GitHub's names for the job and
// its workflow (jobText), attempt its run's attempt; conclusion is GitHub's
// for the ended job; ran says whether a box of the pool ran it (ranUnknown,
// ranHere, ranNot) and ran_on the binding of that box, where known. Added
// columns with constant defaults: SQLite writes no row for them.
var jobFactMigrations = []store.Migration{
	{Kind: store.KindRegistry, Name: "runners/0022_job_facts", Script: `ALTER TABLE runners_jobs ADD COLUMN name TEXT NOT NULL DEFAULT '';
ALTER TABLE runners_jobs ADD COLUMN workflow TEXT NOT NULL DEFAULT '';
ALTER TABLE runners_jobs ADD COLUMN attempt INTEGER NOT NULL DEFAULT 0;
ALTER TABLE runners_jobs ADD COLUMN conclusion TEXT NOT NULL DEFAULT '';
ALTER TABLE runners_jobs ADD COLUMN ran INTEGER NOT NULL DEFAULT 0;
ALTER TABLE runners_jobs ADD COLUMN ran_on TEXT NOT NULL DEFAULT '';`},
}

// runners_jobs.ran: whether a box of the pool ran the job.
const (
	ranUnknown = 0 // not known (not started or ended yet, or recorded before the column)
	ranHere    = 1 // it started on a runner the broker minted, so in a box of the pool
	ranNot     = 2 // GitHub has it on, or ended it on, a runner the broker did not mint
)

// maxJobText is the most characters of a name from GitHub a row keeps.
const maxJobText = 200

// jobText is a name GitHub gave (a job's, a workflow's, a repository's) as
// the broker keeps and shows it: no control or invisible characters, one
// line, at most maxJobText characters ("..." ends one that was cut).
func jobText(s string) string {
	s = strings.Join(strings.Fields(textclean.Clean(s)), " ")
	if r := []rune(s); len(r) > maxJobText {
		return string(r[:maxJobText-3]) + "..."
	}
	return s
}

// learn records what GitHub calls job id and its run's attempt, where it
// said (an empty name or a zero attempt is not saying): a later word
// replaces an earlier one. A job with no row is not recorded. Names are
// shown, never acted on, so a write that fails is logged, not retried: the
// job's next delivery says them again.
func (s *Service) learn(ctx context.Context, id int64, name, workflow string, attempt int) {
	name, workflow = jobText(name), jobText(workflow)
	if name == "" && workflow == "" && attempt <= 0 {
		return
	}
	_, err := s.db().ExecContext(ctx, `UPDATE runners_jobs SET name = CASE WHEN ?1 != '' THEN ?1 ELSE name END,
		workflow = CASE WHEN ?2 != '' THEN ?2 ELSE workflow END, attempt = CASE WHEN ?3 > 0 THEN ?3 ELSE attempt END WHERE job = ?4`,
		name, workflow, attempt, id)
	if err != nil {
		s.logf("runners: job %d: its names not recorded: %v", id, err)
	}
}

// endFacts records what GitHub says of job id's end (end: the job as GitHub
// ended it): its conclusion, when (GitHub's completed_at, else now; the
// first time recorded stays), and whether a box of the pool ran it.
func (s *Service) endFacts(ctx context.Context, id int64, end ghapp.Job) error {
	at := s.now().Unix()
	if t, err := time.Parse(time.RFC3339, end.CompletedAt); err == nil && t.Unix() > 0 {
		at = t.Unix()
	}
	conclusion := jobText(end.Conclusion)
	_, err := s.db().ExecContext(ctx, `UPDATE runners_jobs SET ended_at = CASE WHEN ended_at = 0 THEN ?1 ELSE ended_at END,
		conclusion = CASE WHEN ?2 != '' THEN ?2 ELSE conclusion END WHERE job = ?3`, at, conclusion, id)
	if err != nil {
		return err
	}
	return s.ranBy(ctx, id, end.RunnerName, end.Conclusion != "")
}

// ranBy records whether a box of the pool ran job id from runner, the runner
// GitHub has it on (or ended it on, final). One the broker minted for a job
// of the same repository (mintedRunner) is in a box of the pool: here, on the
// binding of the row that still holds that runner. Any other is not here: a
// runner runs one job, so the job runs nowhere else. No runner says nothing,
// even when GitHub ended the job: GitHub sends an ended job without its
// runner's name both when no runner took it and when it has not said yet
// (runnerTaken), so the broker cannot tell from it that the job never
// started. A runner named like the broker's that its records do not show it
// minted says nothing either. A final word replaces an earlier one; another
// only fills an unknown.
func (s *Service) ranBy(ctx context.Context, id int64, runner string, final bool) error {
	if runner == "" {
		return nil
	}
	if !s.ours(runner) {
		q := `UPDATE runners_jobs SET ran = ?, ran_on = '' WHERE job = ?`
		if !final {
			q += ` AND ran = 0`
		}
		_, err := s.db().ExecContext(ctx, q, ranNot, id)
		return err
	}
	var inst int64
	var repo string
	err := s.db().QueryRowContext(ctx, `SELECT installation, repo FROM runners_jobs WHERE job = ?`, id).Scan(&inst, &repo)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	_, minted, err := s.mintedRunner(ctx, inst, repo, runner)
	if err != nil || !minted {
		return err
	}
	var target string
	err = s.db().QueryRowContext(ctx, `SELECT target FROM runners_jobs WHERE runner = ? AND installation = ? AND repo = ? COLLATE NOCASE
		ORDER BY updated DESC LIMIT 1`, runner, inst, repo).Scan(&target)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return s.ranOn(ctx, id, target)
}

// ranOn records that job id started on a runner of the pool, on the box of
// binding target ("" when not known): the first binding recorded stays.
func (s *Service) ranOn(ctx context.Context, id int64, target string) error {
	_, err := s.db().ExecContext(ctx, `UPDATE runners_jobs SET ran = ?, ran_on = CASE WHEN ran_on = '' THEN ? ELSE ran_on END WHERE job = ?`,
		ranHere, target, id)
	return err
}
