package cli

import (
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/computeapi"
)

// The --job-* flags: all three of repo, workflow and ref (no ref assumed),
// events repeatable, never with --identity or --role; refused before any
// daemon is asked.
func TestGrantAddJobFlags(t *testing.T) {
	a := &app{host: Host{Prefix: "potluck", Stdout: io.Discard, Stderr: io.Discard}}
	job := []string{"--name", "GH_TOKEN", "--kind", "github-token", "--job-repo", "octo-org/app", "--job-workflow", ".github/workflows/x.yml"}
	for want, args := range map[string][]string{
		"missing --job-ref":                             job,
		"missing --job-repo, --job-workflow, --job-ref": {"--name", "GH_TOKEN", "--job-event", "push"},
		"takes no --identity or --role":                 append(slices.Clone(job), "--job-ref", "refs/heads/main", "--role", "member"),
	} {
		c := a.grantAddCmd()
		c.SetArgs(args)
		c.SetOut(io.Discard)
		c.SetErr(io.Discard)
		if err := c.Execute(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%v: %v, want %q", args, err, want)
		}
	}

	c := a.grantAddCmd()
	if err := c.ParseFlags(append(slices.Clone(job), "--job-ref", "refs/heads/main", "--job-event", "push", "--job-event", "workflow_dispatch")); err != nil {
		t.Fatal(err)
	}
	var j computeapi.GrantJob
	j.Repo, _ = c.Flags().GetString("job-repo")
	j.Workflow, _ = c.Flags().GetString("job-workflow")
	j.Ref, _ = c.Flags().GetString("job-ref")
	j.Events, _ = c.Flags().GetStringArray("job-event")
	got, err := grantJobFlags(c, j)
	if err != nil || got == nil || got.Repo != "octo-org/app" || got.Ref != "refs/heads/main" || !slices.Equal(got.Events, []string{"push", "workflow_dispatch"}) {
		t.Fatalf("grantJobFlags: %+v %v", got, err)
	}
	plain := a.grantAddCmd()
	if err := plain.ParseFlags([]string{"--name", "API_KEY", "--role", "member"}); err != nil {
		t.Fatal(err)
	}
	if got, err := grantJobFlags(plain, computeapi.GrantJob{}); got != nil || err != nil {
		t.Fatalf("no job flags: %+v %v", got, err)
	}
}

func TestGrantAddLine(t *testing.T) {
	g := computeapi.SecretGrant{ID: "01G", Kind: "github-token", Name: "GH_TOKEN", HostClass: "trusted", Scopes: []string{"box"},
		To: computeapi.GrantTo{Job: &computeapi.GrantJob{Repo: "octo-org/app", Workflow: ".github/workflows/x.yml", Ref: "refs/heads/main", Events: []string{"push"}}}}
	if s := grantAddLine(g); !strings.HasPrefix(s, "added 01G: job octo-org/app") {
		t.Errorf("added: %q", s)
	}
	g.Existing = true
	if s := grantAddLine(g); !strings.HasPrefix(s, "already 01G: job octo-org/app") {
		t.Errorf("already: %q", s)
	}
}
