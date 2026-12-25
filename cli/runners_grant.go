package cli

// potluck runners grant: one command gives a repository's GitHub Actions
// jobs a per-run Potluck token (docs/daemon.md "Job grants for a
// repository"), and its status, list and cancel.

import (
	"fmt"
	"net/url"
	"strings"

	"github.com/spf13/cobra"

	"github.com/sengirunners/potluck/runners"
)

func (a *app) runnersGrantCmd() *cobra.Command {
	var req runners.JobGrantRequest
	var dry, noWait bool
	c := &cobra.Command{
		Use:   "grant <owner/repo> --workflow <file> [--workflow <file>]... [--dry-run]",
		Short: "Give a repository's workflows a per-run Potluck token: connect, job rule, job grants, in one step",
		Long: `Gives the jobs of a repository's workflow files a Potluck token for each
run, in one step: the repository is connected to the pool, the potluck
issuer gets a job rule for those files (saved to config.json and served at
once, no restart) and each file gets a potluck-token job grant. Each step
is an ensure: run it again and nothing changes; a different rule or grant
already there is refused, naming it.

The App must be given the repository on GitHub. When it is not, the answer
is the one page an owner of the account opens (its installation's settings,
Repository access), and the request waits: the broker finishes it by itself
once GitHub shows the repository (within 5 minutes, for up to 7 days).
No API call can add a repository to an App's installation, so nothing else
is needed or possible.

The token acts in --project (default: the pool project, in the area its
installation is linked to) with at most --role. The jobs run on --event
(default push and schedule) on the repository's default branch, which must
need a reviewed pull request (a ruleset): the answer warns if it does not.

--dry-run (an admin of the area the repository's installation is linked to,
from any machine of the pool) says what would change and changes nothing. Applying runs on the pool's machine, as its
owner, also an owner of the token's project.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, _, err := a.client()
			if err != nil {
				return err
			}
			req.Repo = args[0]
			if noWait {
				f := false
				req.Wait = &f
			}
			path := "/v0/runners/job_grants"
			if dry {
				path += "/plan"
			}
			var ans runners.JobGrantAnswer
			if err := cl.Do(cmd.Context(), "POST", path, req, &ans); err != nil {
				return err
			}
			return a.printJobGrant(ans)
		},
	}
	c.Flags().StringArrayVar(&req.Workflows, "workflow", nil, "a workflow file (.github/workflows/<file>.yml, or just <file>.yml); repeat for more")
	c.Flags().StringArrayVar(&req.Events, "event", nil, "an event the jobs run on (repeat; default push and schedule)")
	c.Flags().StringVar(&req.Project, "project", "", "the project the jobs' token acts in (default the pool project)")
	c.Flags().StringVar(&req.Area, "area", "", "the area of --project the token acts in")
	c.Flags().StringVar(&req.Role, "role", "", "the token's role: guest or member (default member)")
	c.Flags().StringArrayVar(&req.Rights, "right", nil, "a named right on the grant, for a program that reads it (repeat; default none)")
	c.Flags().StringVar(&req.Name, "name", "", "the secret's file name in the job's sandbox (default POTLUCK_TOKEN)")
	c.Flags().BoolVar(&req.Public, "public", false, "yes: serve this public repository's own branches (never a fork's pull request)")
	c.Flags().BoolVar(&dry, "dry-run", false, "say what would change; change nothing")
	c.Flags().BoolVar(&noWait, "no-wait", false, "when the App is not given the repository, say so and keep no request")
	_ = c.MarkFlagRequired("workflow")
	c.AddCommand(a.runnersGrantStatusCmd(), a.runnersGrantLsCmd(), a.runnersGrantCancelCmd())
	return c
}

// printJobGrant prints the answer: a line per step, then what is next.
func (a *app) printJobGrant(ans runners.JobGrantAnswer) error {
	if a.asJSON() {
		return a.printJSON(ans)
	}
	for _, s := range ans.Steps {
		line := fmt.Sprintf("  %-10s %s", s.Step, s.State)
		if s.Say != "" {
			line += ": " + s.Say
		}
		a.say("%s", line)
	}
	for _, w := range ans.Warnings {
		a.say("%s: warning: %s", a.name(), w)
	}
	switch ans.State {
	case runners.JobGrantDone:
		a.say("%s: done: %s has its job grants (%s)", a.name(), ans.Repo, strings.Join(ans.Workflows, ", "))
	case runners.JobGrantWouldChange:
		a.say("%s: dry run: the steps above marked \"would add\" are what %s adds", a.name(), a.cmd("runners grant"))
	case runners.JobGrantNeedsOwner, runners.JobGrantWaiting:
		a.say("%s: next: %s", a.name(), ans.Next.Say)
		a.say("  open: %s", ans.Next.URL)
		if ans.Request != "" {
			a.say("%s: waiting as %s; %s shows it", a.name(), ans.Request, a.cmd("runners grant ls"))
		}
	}
	return nil
}

// runnersGrantStatusCmd is the check a card or script runs: exit 0 only
// when every step is in place.
func (a *app) runnersGrantStatusCmd() *cobra.Command {
	var req runners.JobGrantRequest
	c := &cobra.Command{
		Use:   "status <owner/repo> --workflow <file>... [same flags as grant]",
		Short: "Exit 0 when the repository's workflows have their job grants; 1 while anything is missing (changes nothing)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, _, err := a.client()
			if err != nil {
				return err
			}
			req.Repo = args[0]
			var ans runners.JobGrantAnswer
			if err := cl.Do(cmd.Context(), "POST", "/v0/runners/job_grants/plan", req, &ans); err != nil {
				return err
			}
			if err := a.printJobGrant(ans); err != nil {
				return err
			}
			if ans.State != runners.JobGrantDone {
				return exitSilently(1)
			}
			return nil
		},
	}
	c.Flags().StringArrayVar(&req.Workflows, "workflow", nil, "a workflow file; repeat for more")
	c.Flags().StringArrayVar(&req.Events, "event", nil, "an event the jobs run on (repeat; default push and schedule)")
	c.Flags().StringVar(&req.Project, "project", "", "the project the jobs' token acts in (default the pool project)")
	c.Flags().StringVar(&req.Area, "area", "", "the area of --project")
	c.Flags().StringVar(&req.Role, "role", "", "guest or member (default member)")
	c.Flags().StringArrayVar(&req.Rights, "right", nil, "a named right on the grant (repeat)")
	c.Flags().StringVar(&req.Name, "name", "", "the secret's file name (default POTLUCK_TOKEN)")
	c.Flags().BoolVar(&req.Public, "public", false, "the repository is public and served with its owner's yes")
	_ = c.MarkFlagRequired("workflow")
	return c
}

func (a *app) runnersGrantLsCmd() *cobra.Command {
	var repo string
	c := &cobra.Command{
		Use:   "ls [--repo <owner/repo>]",
		Short: "The job grant requests kept: waiting for the App's repository access, and how each ended",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cl, _, err := a.client()
			if err != nil {
				return err
			}
			path := "/v0/runners/job_grants"
			if repo != "" {
				path += "?repo=" + url.QueryEscape(repo)
			}
			var out struct {
				Requests []runners.JobGrantWait `json:"requests"`
			}
			if err := cl.Do(cmd.Context(), "GET", path, nil, &out); err != nil {
				return err
			}
			if a.asJSON() {
				return a.printJSON(out)
			}
			if len(out.Requests) == 0 {
				a.say("%s: no job grant requests", a.name())
			}
			for _, w := range out.Requests {
				line := fmt.Sprintf("%s  %-9s %s %s  since %s", w.ID, w.State, w.Request.Repo, strings.Join(w.Request.Workflows, ","), w.Created)
				if w.Say != "" {
					line += "  " + w.Say
				}
				a.say("%s", line)
				if w.State == "waiting" && w.URL != "" {
					a.say("  open: %s", w.URL)
				}
			}
			return nil
		},
	}
	c.Flags().StringVar(&repo, "repo", "", "only this repository's")
	return c
}

func (a *app) runnersGrantCancelCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "cancel <request>",
		Short: "Drop a waiting job grant request",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			cl, _, err := a.client()
			if err != nil {
				return err
			}
			var out map[string]string
			if err := cl.Do(cmd.Context(), "DELETE", "/v0/runners/job_grants/"+url.PathEscape(args[0]), nil, &out); err != nil {
				return err
			}
			if a.asJSON() {
				return a.printJSON(out)
			}
			a.say("%s: %s cancelled", a.name(), args[0])
			return nil
		},
	}
}
