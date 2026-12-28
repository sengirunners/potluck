package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/menubar"
	"github.com/sengirunners/potluck/runtarget"
	"github.com/sengirunners/potluck/runtarget/rt"
	"github.com/sengirunners/potluck/vmhost"
)

// daemonWait bounds what host jobs asks the daemon.
const daemonWait = 8 * time.Second

// potluck host jobs: every job this machine's sizes ran, the counts and the
// electricity estimate (the menu bar item's job window, docs/menubar.md).

func (a *app) hostJobsCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "jobs",
		Short: "Every job this machine ran: when, how long, its size and pool, how it ended; counts and estimated electricity",
		Long: `Jobs lists every job the sizes this machine shares have run, newest
first: when it started, how long it was up, its size, the pool it came from
and how it ended. Then the counts (running now, started in the last 12 hours,
per day for two weeks) and an estimate of the electricity they used, with how
it is worked out. It reads the sizes' own state directories (each driver
keeps a job's record for a week, then a line for it in jobs.jsonl), so it
needs no daemon; with one running it also reads the sizes of pools this
machine runs, and names each pool. With --json it prints the window the
macOS menu bar item draws (docs/menubar.md).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			v := menubar.BuildJobs(a.jobFacts(cmd.Context()))
			if a.asJSON() {
				return a.printJSON(v)
			}
			a.say("%s", jobsText(v))
			return nil
		},
	}
}

// jobFacts reads every job of the box sizes this machine serves: those in
// its own bindings file, and, when the daemon answers, those of pools it
// runs; each state directory once. A job's pool is named from the host's
// ledger when a pool on another machine asked for it through a relay, and
// from the pool's own handles when it is a pool this machine runs (its
// acquires reach the driver here, and the ledger holds only relayed ones).
func (a *app) jobFacts(ctx context.Context) menubar.JobFacts {
	now := time.Now()
	f := menubar.JobFacts{Loc: time.Local, Now: now, Pools: map[string]string{}}
	var configs []map[string]string
	home := ""
	if cfg, err := a.loadClient(); err == nil {
		home = cfg.Home
		var unread []string
		configs, unread = hostFileBoxes(home)
		f.Unread = append(f.Unread, unread...)
	} else {
		f.Unread = append(f.Unread, err.Error())
	}
	names, named := map[string]string{}, false // project id -> slug; named: both lists answered
	// every: each pool this machine runs was read, with every handle of
	// each size it serves here made since from; only then is a handle none
	// of them holds one started here, from no pool.
	every, from := false, time.Time{}
	f.Here = map[string]bool{} // the sizes this machine serves itself
	// The daemon adds what it knows; the state directories are local, so a
	// slow daemon or pool never keeps the window (which waits 25 s) empty.
	// The pool names first: they are the daemon's own lists.
	dctx, cancel := context.WithTimeout(ctx, daemonWait)
	defer cancel()
	if c, err := a.readClient(); err == nil {
		rs, rerr := c.Remotes(dctx)
		ps, perr := c.LocalProjects(dctx)
		for _, r := range rs {
			names[r.Project.ID] = r.Project.Slug
		}
		for _, p := range ps {
			names[p.ID] = p.Slug
		}
		named = rerr == nil && perr == nil
		type served struct{ pool, binding string }
		var ours []served
		running, verr := eachServed(dctx, c, false, func(pool string, v computeapi.RunTargetView) {
			if v.Kind == computeapi.RunTargetKindBox {
				configs = append(configs, v.Config)
				if pool != "" {
					ours = append(ours, served{pool, v.Name})
				} else {
					f.Here[v.Name] = true
				}
			}
		})
		every = running && perr == nil && verr == nil
		for _, s := range ours {
			l, err := computeclient.HandlesPage(dctx, inPool(c, s.pool), s.binding, computeclient.HandleFilter{})
			if err != nil {
				every = false
				f.Unread = append(f.Unread, fmt.Sprintf("which jobs pool %s asked for on %s: %s", s.pool, s.binding, oneLineErr(err)))
				continue
			}
			for _, h := range l.Handles {
				if h.Handle != "" {
					f.Pools[h.Handle] = s.pool
				}
			}
			if t, ok := listedSince(l); !ok {
				every = false
			} else if t.After(from) {
				from = t
			}
		}
		switch {
		case dctx.Err() != nil:
			f.Unread = append(f.Unread, fmt.Sprintf("Potluck did not answer within %s, so some pools may not be named and the sizes of pools this Mac runs may be missing", daemonWait))
		case !running:
			f.Unread = append(f.Unread, "Potluck is not running, so pools are not named and the sizes of pools this Mac runs are not read")
		case !named:
			f.Unread = append(f.Unread, "the pools this Mac is in could not be listed, so they are not named")
		case verr != nil:
			f.Unread = append(f.Unread, "the sizes of pools this Mac runs: "+verr.Error())
		}
	}
	if home != "" {
		held, err := runtarget.HostHandleProjects(home)
		if err != nil {
			f.Unread = append(f.Unread, "which pool each job came from: "+err.Error())
		} else if every {
			// The ledger forgets a handle HostLedgerKeep after a call last
			// touched it; a day's margin covers a job that ran on untouched.
			f.PoolsFrom = now.Add(-runtarget.HostLedgerKeep + 24*time.Hour)
			if !from.IsZero() {
				// A pool's handle row is made when its ask arrives, and its
				// driver starts the job a little after: an hour's margin.
				f.ListedFrom = from.Add(time.Hour)
			}
		}
		for h, id := range held {
			switch {
			case names[id] != "":
				f.Pools[h] = names[id]
			case named:
				f.Pools[h] = "a pool this Mac is not in now"
			default:
				f.Pools[h] = "a pool (its name could not be read now)"
			}
		}
	}
	jobs, unread := boxJobs(configs, func(dir string) ([]vmhost.Job, error) { return vmhost.Jobs(dir, now) })
	f.Jobs, f.Unread = jobs, append(f.Unread, unread...)
	return f
}

// listedSince is when the oldest handle in l, a pool's list of one size's
// handles, newest first, was made, when l holds only the newest (zero when it
// holds them all): a job of that size from before it may be the pool's. ok is
// false when that time cannot be read.
func listedSince(l computeapi.RunTargetHandles) (since time.Time, ok bool) {
	n := len(l.Handles)
	if !l.Truncated || n == 0 {
		return time.Time{}, true
	}
	t, err := time.Parse(time.RFC3339Nano, l.Handles[n-1].Created)
	return t, err == nil
}

// hostFileBoxes is the configs of the box bindings in home's bindings file
// (none when it has no file), and why it could not be read.
func hostFileBoxes(home string) (configs []map[string]string, unread []string) {
	b, err := os.ReadFile(filepath.Join(home, runtarget.HostFile))
	switch {
	case errors.Is(err, fs.ErrNotExist):
		return nil, nil
	case err != nil:
		return nil, []string{err.Error()}
	}
	ts, _, err := rt.ParseHostRunTargets(string(b))
	if err != nil {
		unread = append(unread, err.Error())
	}
	for _, t := range ts {
		if t.Kind == computeapi.RunTargetKindBox {
			configs = append(configs, t.Config)
		}
	}
	return configs, unread
}

// boxJobs is every box job that read finds in the state directories configs
// name and in the driver's own default one, each directory once (however
// its path is spelled: trailing slash, dot segments, a symlink), and why a
// directory could not be read. The default is read even when no config
// names it: a driver whose binding this home does not hold (another
// program's daemon lent it, or the daemon is gone and its supervisor runs
// on) keeps its jobs there.
func boxJobs(configs []map[string]string, read func(dir string) ([]vmhost.Job, error)) (jobs []vmhost.Job, unread []string) {
	seen := map[string]bool{}
	for _, c := range append(slices.Clone(configs), map[string]string{}) {
		dir, err := vmhost.StateDir(c)
		if err != nil {
			unread = append(unread, err.Error())
			continue
		}
		key := filepath.Clean(dir)
		if real, err := filepath.EvalSymlinks(key); err == nil {
			key = real
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		js, err := read(dir)
		if err != nil {
			unread = append(unread, fmt.Sprintf("%s: %v", dir, err))
			continue
		}
		for _, j := range js {
			if j.Kind == computeapi.RunTargetKindBox { // what this machine lends; a run binding may share the directory
				jobs = append(jobs, j)
			}
		}
	}
	return jobs, unread
}

// recordedBoxJobs is the box jobs read finds in the state directories this
// machine's own bindings file and the driver's default name: the ones that
// hold their slot past their end (vmhost.StuckJobs), and, when the daemon
// does not answer, those running (vmhost.RunningJobs), since a driver's
// supervisor runs its job on without it. Both read the drivers' records
// only, not their archives of ended jobs, which the menu would otherwise
// parse every few seconds. What cannot be read counts no job (host jobs
// says why).
func (a *app) recordedBoxJobs(read func(dir string, now time.Time) ([]vmhost.Job, error)) []vmhost.Job {
	var configs []map[string]string
	if cfg, err := a.loadClient(); err == nil {
		configs, _ = hostFileBoxes(cfg.Home)
	}
	now := time.Now()
	js, _ := boxJobs(configs, func(dir string) ([]vmhost.Job, error) { return read(dir, now) })
	return js
}

// jobsText is the window as text: the counts, the estimate, the days with
// jobs, then the jobs.
func jobsText(v menubar.JobsView) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%s\n%s\n%s\n%s\n", v.Title, v.Summary, v.Energy.Line, v.Energy.How)
	if v.Note != "" {
		fmt.Fprintf(&b, "%s\n", v.Note)
	}
	var days []string
	for _, d := range v.Days {
		if d.Jobs > 0 {
			days = append(days, fmt.Sprintf("  %-12s %d, %s", d.Label, d.Jobs, d.Energy))
		}
	}
	if len(days) > 0 {
		fmt.Fprintf(&b, "\njobs per day (the last two weeks):\n%s\n", strings.Join(days, "\n"))
	}
	if len(v.Jobs) == 0 {
		b.WriteString("\nno jobs yet\n")
		return strings.TrimRight(b.String(), "\n")
	}
	b.WriteString("\n")
	tw := tabwriter.NewWriter(&b, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "STARTED\tUP\tSIZE\tPOOL\tENDED\tELECTRICITY")
	for _, j := range v.Jobs {
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n", j.When, j.Took, j.Size, j.Pool, j.Ended, j.Energy)
	}
	_ = tw.Flush()
	return strings.TrimRight(b.String(), "\n")
}
