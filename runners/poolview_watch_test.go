package runners_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/kit/events"
	"github.com/sengirunners/potluck/poolview"
)

// poolLinked links installation inst to the pool (the whole of it) straight in
// the registry, and answers the registry.
func poolLinked(t *testing.T, f *fixture) *sql.DB {
	t.Helper()
	db := f.dm.Deps.Store.Registry()
	p, ok := f.dm.Deps.Projects.Lookup("pool")
	if !ok {
		t.Fatal("no pool")
	}
	if _, err := db.Exec(`INSERT INTO runners_links (installation,account,account_type,project,area,linked_by,token_id,created) VALUES (?,'acme','Organization',?,'','judy','test',1)`,
		inst, p.ID); err != nil {
		t.Fatal(err)
	}
	return db
}

// listen subscribes to the phase events as the system, as a stream would,
// and answers what it heard so far.
func listen(t *testing.T, f *fixture) func() []poolview.JobPhase {
	t.Helper()
	ch, cancel := f.dm.Deps.Events.Subscribe(f.dm.Deps.System(), events.Filter{Types: []string{poolview.EventJobPhase}}, 1024)
	t.Cleanup(cancel)
	var got []poolview.JobPhase
	return func() []poolview.JobPhase {
		for {
			select {
			case e := <-ch:
				var p poolview.JobPhase
				if err := json.Unmarshal(e.Data, &p); err != nil {
					t.Fatal(err)
				}
				got = append(got, p)
			case <-time.After(100 * time.Millisecond):
				return got
			}
		}
	}
}

// Each phase change is told once: a job first seen already ended once, an
// end GitHub reports (which writes no updated) once, a job the broker
// ignored never; and a stream that has just opened hears the next change.
func TestPhaseEventsAreToldOnce(t *testing.T) {
	f := newFixture(t)
	db := poolLinked(t, f)
	ctx := context.Background()
	now := time.Now().Unix()
	add := func(job int64, state string, created, endedAt int64) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO runners_jobs (job,installation,repo,run,labels,state,created,updated,ended_at,conclusion)
			VALUES (?,?,'acme/app',1,'[]',?,?,?,?,CASE WHEN ? > 0 THEN 'success' ELSE '' END)`, job, inst, state, created, created, endedAt, endedAt); err != nil {
			t.Fatal(err)
		}
	}
	add(1, "waiting", now-60, 0)
	f.svc.ForgetPhases() // the daemon's own first read may have come before job 1
	early := listen(t, f)
	f.svc.NotePhases(ctx) // the first read learns job 1
	if got := early(); len(got) != 0 {
		t.Fatalf("the first read told %+v", got)
	}
	heard := listen(t, f)                                // opened between two reads: it hears the next one's changes
	add(2, "done", time.Now().Unix(), time.Now().Unix()) // served and ended between two reads
	add(3, "ignored", time.Now().Unix(), 0)              // not the pool's to serve
	add(4, "waiting", time.Now().Unix(), 0)
	f.svc.NotePhases(ctx)
	f.svc.NotePhases(ctx)
	f.svc.NotePhases(ctx)
	got := heard()
	want := []poolview.JobPhase{{Pool: "pool", Job: 2, Repo: "acme/app", Phase: poolview.JobEnded}, {Pool: "pool", Job: 4, Repo: "acme/app", Phase: poolview.JobQueued}}
	slices.SortFunc(got, func(a, b poolview.JobPhase) int { return int(a.Job - b.Job) })
	if !slices.Equal(got, want) {
		t.Fatalf("events %+v, want %+v", got, want)
	}
	// GitHub ends job 1 and job 4 leaves the open states (a state change,
	// which writes updated); then GitHub ends job 4, which writes no
	// updated: each is told once.
	if _, err := db.Exec(`UPDATE runners_jobs SET ended_at = ?, conclusion = 'cancelled' WHERE job = 1`, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE runners_jobs SET state = 'failed', updated = ? WHERE job = 4`, time.Now().Unix()); err != nil {
		t.Fatal(err)
	}
	f.svc.NotePhases(ctx)
	if _, err := db.Exec(`UPDATE runners_jobs SET state = 'ignored', updated = ? WHERE job = 4`, time.Now().Unix()-2*int64(time.Hour/time.Second)); err != nil {
		t.Fatal(err)
	}
	f.svc.NotePhases(ctx)
	if _, err := db.Exec(`UPDATE runners_jobs SET ended_at = ?, conclusion = 'failure' WHERE job = 4`, now); err != nil {
		t.Fatal(err)
	}
	f.svc.NotePhases(ctx)
	f.svc.NotePhases(ctx)
	got = heard()[2:]
	want = []poolview.JobPhase{
		{Pool: "pool", Job: 1, Repo: "acme/app", From: poolview.JobQueued, Phase: poolview.JobEnded},
		{Pool: "pool", Job: 4, Repo: "acme/app", From: poolview.JobQueued, Phase: poolview.JobFailed},
		{Pool: "pool", Job: 4, Repo: "acme/app", From: poolview.JobFailed, Phase: poolview.JobUnknown},
		{Pool: "pool", Job: 4, Repo: "acme/app", From: poolview.JobUnknown, Phase: poolview.JobEnded},
	}
	if !slices.Equal(got, want) {
		t.Errorf("events %+v, want %+v", got, want)
	}
}

// The phase watch and the view cost in proportion to the open jobs, not to
// the history the broker keeps: a read with 100k ended rows kept takes about
// what it takes with none.
func TestPhaseWatchCostsOpenJobsNotHistory(t *testing.T) {
	if testing.Short() {
		t.Skip("fills 100k rows")
	}
	f := newFixture(t)
	db := poolLinked(t, f)
	ctx := context.Background()
	now := time.Now().Unix()
	tx, err := db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 100; i++ { // open now
		if _, err := tx.Exec(`INSERT INTO runners_jobs (job,installation,repo,run,labels,state,created,updated) VALUES (?,?,'acme/app',1,'[]','waiting',?,?)`,
			1_000_000+i, inst, now-60, now-60); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	f.svc.ForgetPhases() // the daemon's own first read may have come before these
	heard := listen(t, f)
	timed := func() (watch, view time.Duration) {
		watch, view = time.Hour, time.Hour
		for range 5 {
			at := time.Now()
			f.svc.NotePhases(ctx)
			watch = min(watch, time.Since(at))
			at = time.Now()
			var v poolview.View
			if err := f.owner.Do(ctx, "GET", poolview.Path, nil, &v); err != nil || v.JobCounts == nil || v.JobCounts.Queued != 100 {
				t.Fatalf("view: %+v %v", v.JobCounts, err)
			}
			view = min(view, time.Since(at))
		}
		return watch, view
	}
	watch0, view0 := timed()
	tx, err = db.Begin()
	if err != nil {
		t.Fatal(err)
	}
	stmt, err := tx.Prepare(`INSERT INTO runners_jobs (job,installation,repo,run,labels,state,created,updated,ended_at,conclusion,ran,ran_on,target)
		VALUES (?,?,'acme/app',1,'[]',?,?,?,?,'success',1,'small','small')`)
	if err != nil {
		t.Fatal(err)
	}
	for i := int64(1); i <= 100_000; i++ {
		state, at := "done", now-int64(2*24*time.Hour/time.Second)-i // ended days ago
		if i%20 == 0 {
			state = "failed"
		}
		if _, err := stmt.Exec(i, inst, state, at, at, at); err != nil {
			t.Fatal(err)
		}
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	watch, view := timed()
	t.Logf("100 open jobs; with no other rows kept: watch %s, view %s; with 100k kept: watch %s, view %s", watch0, view0, watch, view)
	if watch > 10*watch0+20*time.Millisecond || view > 10*view0+50*time.Millisecond {
		t.Errorf("the reads grow with the history kept: watch %s -> %s, view %s -> %s", watch0, watch, view0, view)
	}
	if got := heard(); len(got) != 0 {
		t.Errorf("old rows told: %d events", len(got))
	}
}

// A part that fails in the daemon itself (here a query) says only
// "internal error" to a member: the text may name this machine's paths or
// other projects. The machine's owner on the socket, whose log it is, is
// told the text.
func TestPoolViewHidesTheDaemonsOwnFailures(t *testing.T) {
	f := newFixture(t)
	poolLinked(t, f)
	ann := f.memberOf(t, "ann", "")
	if _, err := f.dm.Deps.Store.Registry().Exec(`ALTER TABLE runners_jobs RENAME TO runners_jobs_gone`); err != nil {
		t.Fatal(err)
	}
	if v := view(t, ann); !slices.Contains(v.Unknown, "jobs: internal error") || v.Jobs != nil {
		t.Errorf("a member is told: %v", v.Unknown)
	}
	v := view(t, f.owner)
	if !slices.ContainsFunc(v.Unknown, func(u string) bool {
		return strings.HasPrefix(u, "jobs: internal error: ") && strings.Contains(u, "runners_jobs")
	}) {
		t.Errorf("the machine's owner is told: %v", v.Unknown)
	}
}

// Ended jobs: every one of the last hour, and each machine's newest five of
// the last day, so a quiet machine still shows what it ran; the ended count
// is the last hour's.
func TestPoolViewListsEachMachinesLastEndedJobs(t *testing.T) {
	f := newFixture(t)
	db := poolLinked(t, f)
	now := time.Now().Unix()
	add := func(job int64, target string, ended int64) {
		t.Helper()
		if _, err := db.Exec(`INSERT INTO runners_jobs (job,installation,repo,run,labels,state,created,updated,ended_at,conclusion,ran,ran_on,target)
			VALUES (?,?,'acme/app',1,'[]','done',?,?,?,'success',1,?,?)`, job, inst, ended-60, ended, ended, target, target); err != nil {
			t.Fatal(err)
		}
	}
	for i := int64(1); i <= 8; i++ {
		add(i, "small", now-3*3600-i) // job 1 the newest
	}
	add(20, "mac@lender", now-20*3600)
	add(21, "mac@lender", now-21*3600)
	add(22, "mac@lender", now-30*3600) // past the day
	add(30, "small", now-600)
	v := view(t, f.owner)
	var ids []int64
	for _, j := range v.Jobs {
		ids = append(ids, j.ID)
	}
	slices.Sort(ids)
	if want := []int64{1, 2, 3, 4, 20, 21, 30}; !slices.Equal(ids, want) {
		t.Errorf("ended jobs listed %v, want %v", ids, want)
	}
	if v.JobCounts == nil || v.JobCounts.Ended != 1 {
		t.Errorf("counts %+v", v.JobCounts)
	}
}
