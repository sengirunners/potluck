package cli

// potluck view: the pool's machines, sandboxes and GitHub jobs in one read
// (GET /v0/pool/view, poolview), for a person, or in one of the view's
// formats for a monitor (--format prometheus for a textfile collector).

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/api/textclean"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/poolview"
)

func (a *app) viewCmd() *cobra.Command {
	var format string
	cmd := &cobra.Command{Use: "view [--format " + strings.ReplaceAll(poolview.FormatNames(), ", ", "|") + "]",
		Short: "The pool in one read: its machines, the sandboxes you may see, and its GitHub jobs",
		Long: `Reads the pool's view from the machine that runs it: each machine shared
with the pool (up or not, the sizes it lends, whether it refuses work now), the live sandboxes
you may see, and the GitHub jobs of the areas you read, each with one phase
(queued, running, failed, ended or unknown). --format writes it for a
program: json is the view itself (docs/pool-view.md), prometheus its numbers
as Prometheus text.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if format == "" && a.asJSON() {
				format = "json"
			}
			f, ok := poolview.FormatNamed(format)
			if format != "" && !ok {
				return exitWith{2, fmt.Errorf("--format is one of %s", poolview.FormatNames())}
			}
			c, err := a.inPool(cmd.Context())
			if err != nil {
				return err
			}
			v, err := a.readView(cmd.Context(), c)
			if err != nil {
				return err
			}
			if format == "" {
				a.printView(v)
				return nil
			}
			if f.Name == "json" {
				return a.printJSON(v) // indented and cleaned, as every --json
			}
			b, err := f.Write(v)
			if err != nil {
				return err
			}
			_, err = a.host.Stdout.Write(b)
			return err
		}}
	cmd.Flags().StringVar(&format, "format", "", "write the view for a program: "+poolview.FormatNames())
	return cmd
}

// readView is the pool's view as c's caller may see it.
func (a *app) readView(ctx context.Context, c *client.Client) (poolview.View, error) {
	var v poolview.View
	err := c.Do(ctx, "GET", poolview.Path, nil, &v)
	if api.IsNoRoute(err) {
		return v, api.Errorf(api.CodeUnavailable, "the pool's view cannot be read: the daemon on this machine, or on the machine that runs the pool, is older than this command").
			WithHint("update " + a.name() + " on both and restart their daemons; until then " + a.cmd("sandbox ls --all") + " and " + a.cmd("runners jobs") + " show its parts")
	}
	return v, err
}

// printView prints v for people: a line per machine, then the jobs not
// ended, then what is not known.
func (a *app) printView(v poolview.View) {
	w := a.host.Stdout
	fmt.Fprintf(w, "pool %s at %s\n", textclean.Clean(v.Pool), v.At)
	if v.Filling {
		fmt.Fprintln(w, "(its machine started under a minute ago: a machine may not have been heard from yet)")
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "MACHINE\tUP\tSIZES\tSANDBOXES\tJOBS\tNOW")
	for _, m := range v.Machines {
		var sizes []string
		for _, b := range m.Boxes {
			if size := textclean.Clean(b.Size); size != "" && !slices.Contains(sizes, size) {
				sizes = append(sizes, size)
			}
		}
		// A box that serves a listed job counts as the job's, not twice.
		boxes, jobs := 0, 0
		for _, s := range v.Sandboxes {
			if s.Machine == m.Name && s.Job == 0 {
				boxes++
			}
		}
		sandboxes := strconv.Itoa(boxes)
		if v.Sandboxes == nil {
			sandboxes = "?" // not known: Unknown says why
		}
		for _, j := range v.Jobs {
			if j.Machine == m.Name && j.Phase == poolview.JobRunning {
				jobs++
			}
		}
		up, now := "down", ""
		if m.Up {
			up = "up"
		}
		if r := m.Refusing; r != nil {
			now = fmt.Sprintf("refusing until %s (pushed back %d times): %s", r.Until, r.Pushed, r.Reason)
		} else if m.State != "" && m.State != "accepting" {
			now = m.State
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\n", textclean.Clean(m.Name), up, orDash(strings.Join(sizes, ",")), sandboxes, jobs, textclean.Clean(now))
	}
	tw.Flush()
	if c := v.JobCounts; c != nil {
		line := fmt.Sprintf("jobs: %d queued, %d running, %d failed, %d ended in the last hour", c.Queued, c.Running, c.Failed, c.Ended)
		if t, err := time.Parse(time.RFC3339, c.OldestQueuedAt); err == nil {
			at, _ := time.Parse(time.RFC3339, v.At)
			line += fmt.Sprintf("; the oldest has waited %s", at.Sub(t).Round(time.Second))
		}
		if c.Truncated {
			line += " (at least: more are open than one view reads)"
		}
		fmt.Fprintln(w, line)
		tw = tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		shown := false
		for _, j := range v.Jobs {
			if j.Phase == poolview.JobEnded {
				continue
			}
			if !shown {
				fmt.Fprintln(tw, "JOB\tPHASE\tMACHINE\tSIZE\tREPO\tNAME\tWHY")
				shown = true
			}
			name := j.Name
			if j.Workflow != "" {
				name = j.Workflow + " / " + name
			}
			fmt.Fprintf(tw, "%d\t%s\t%s\t%s\t%s\t%s\t%s\n", j.ID, j.Phase, orDash(textclean.Clean(j.Machine)), orDash(textclean.Clean(j.Size)), textclean.Clean(j.Repo),
				orDash(textclean.Clean(name)), textclean.Clean(j.Why))
		}
		tw.Flush()
	}
	for _, u := range v.Unknown {
		fmt.Fprintln(w, "not known:", textclean.Clean(u))
	}
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
