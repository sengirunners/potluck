package runners

import (
	"context"
	"database/sql"
	"errors"
	"slices"

	"github.com/sengirunners/potluck/ghapp"
	"github.com/sengirunners/potluck/placement"
)

// ranElsewhere stands a served job down when GitHub says it is in progress
// on runner, a runner this broker did not mint (another broker's, under
// another App, serving the same repository and label: docs/daemon.md "Two
// brokers, one repository"). Both brokers mint and boot for every job; the
// one whose runner lost holds a box no job is going to use, so it lets it go.
//
// A job waiting here to be served (again) is not served: it ends. A job
// served here is stood down only while it waits on its own runner: not
// started, its runner taken by no job, and not on runner. Before its box is
// recorded (launch still booting it, in the serve lane) the row ends, and
// launch's own record step, finding the row no longer serving, deletes the
// runner and releases the box, or, if GitHub has the runner busy with another
// job by then (or the delete fails), serves again with the box (keepTaken).
// Once its box is recorded, our runner is deleted first and the box released
// only after GitHub confirmed the delete: GitHub refuses it when it has just
// given the runner to another job, whose in_progress then records a swap on
// this box (started), and any other failure is retried (the delivery, else
// the sweep) with the box kept. Do not reorder: releasing first would kill
// that job.
//
// One log line per stand-down, so duplicate boots can be counted from the
// log.
func (s *Service) ranElsewhere(ctx context.Context, id int64, runner string) error {
	if err := s.ranBy(ctx, id, runner, false); err != nil { // not on a box of the pool, whatever becomes of its row
		return err
	}
	for try := 0; try < 3; try++ {
		j, err := s.job(ctx, id)
		if errors.Is(err, sql.ErrNoRows) {
			return nil // not a job of ours
		}
		if err != nil {
			return err
		}
		why := clip("GitHub gave it to another runner, " + placement.Quote(runner) + ": box released")
		if slices.Contains(toServe, j.state) {
			res, err := s.db().ExecContext(ctx, `UPDATE runners_jobs SET state = ?, why = ?, updated = ? WHERE job = ? AND state IN (?, ?, ?)`,
				jobDone, clip("GitHub has it running on another runner, "+placement.Quote(runner)+": not served again"), s.now().Unix(), id,
				toServe[0], toServe[1], toServe[2])
			if err != nil {
				return err
			}
			if rows, _ := res.RowsAffected(); rows == 0 {
				continue // a serve took it meanwhile: read it again
			}
			return nil
		}
		if j.state != jobServing || j.started || j.runs != 0 || j.runner == runner {
			return nil
		}
		if j.handle == "" {
			res, err := s.db().ExecContext(ctx, `UPDATE runners_jobs SET state = ?, why = ?, updated = ? WHERE job = ? AND state = ? AND started = 0 AND runs = 0 AND handle = ''`,
				jobDone, why, s.now().Unix(), id, jobServing)
			if err != nil {
				return err
			}
			if rows, _ := res.RowsAffected(); rows == 0 {
				continue // launch recorded its box meanwhile: read it again
			}
			s.logf("runners: job %d started on another broker's runner %s: its box is released as it comes up", id, runner)
			return nil
		}
		l, err := s.link(ctx, j.installation)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if err == nil { // no link: nothing to delete it with; the box going stops it
			derr := s.deleteRunner(ctx, l, j)
			if ghapp.RunnerBusy(derr) {
				s.logf("runners: job %d started on another broker's runner %s, and GitHub has its runner %s busy with another job: its box is kept", id, runner, j.runner)
				return nil // that job's in_progress applies as a swap
			}
			if derr != nil {
				return derr // the box stays until GitHub confirms the runner is gone
			}
		}
		if _, err := s.db().ExecContext(ctx, `UPDATE runners_jobs SET why = ? WHERE job = ? AND state = ? AND started = 0`, why, id, jobServing); err != nil {
			return err
		}
		if err := s.finishAs(ctx, id, jobDone); err != nil {
			return err
		}
		s.logf("runners: job %d started on another broker's runner %s: box released", id, runner)
		s.nudge(ctx)
		return nil
	}
	return nil
}

// waitsOwnRunner reports whether job is served here and has not started: its
// box waits for it on our runner.
func (s *Service) waitsOwnRunner(ctx context.Context, job int64) (bool, error) {
	var n int
	err := s.db().QueryRowContext(ctx, `SELECT count(*) FROM runners_jobs WHERE job = ? AND state = ? AND started = 0 AND runs = 0`, job, jobServing).Scan(&n)
	return n > 0, err
}
