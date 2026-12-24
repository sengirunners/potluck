package runners_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/issuers"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/runners"
)

// A job grant carries the rights its owner names, shown in the grant list
// and gone with it; none without asking; and nobody but the machine's owner
// adds one, by any route.
func TestJobGrantRights(t *testing.T) {
	ctx := context.Background()
	df := newDoorFixture(t, false)
	reg := df.dm.Deps.Projects
	if _, err := df.owner.CreateProject(ctx, api.NewProjectRequest{Slug: "oncall"}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Grant(ctx, reg.Local(""), api.GrantRequest{Identity: "lander", Role: "member", Project: "oncall"}); err != nil {
		t.Fatal(err)
	}
	df.restart(t, func(c *config.Config) {
		c.File.Tunnel.URL = "https://authority.example"
		c.File.Secrets = config.Secrets{Issuers: map[string]config.SecretsIssuer{"pool": {Kind: issuers.KindPotluck, As: "lander",
			Ceiling: []config.SecretsCeiling{{Project: "oncall", Role: "member", Repo: "acme/other", Workflows: []string{".github/workflows/y.yml"}}}}}}
	})
	df.startIssuer(t)
	if err := df.cfg.Save(); err != nil {
		t.Fatal(err)
	}
	ceilings := func() (out []string) {
		gl, err := computeclient.SecretGrants(ctx, df.owner)
		if err != nil {
			t.Fatal(err)
		}
		for _, g := range gl.Grants {
			if g.To.Job != nil {
				out = append(out, g.To.Job.Workflow+" "+string(g.Ceiling))
			}
		}
		return out
	}
	var ans runners.JobGrantAnswer
	apply := func(req runners.JobGrantRequest) error {
		return df.owner.Do(ctx, "POST", "/v0/runners/job_grants", req, &ans)
	}
	base := runners.JobGrantRequest{Repo: "acme/app", Workflows: []string{"x.yml"}, Events: []string{"push"}, Project: "oncall"}
	with := base
	with.Rights = []string{"answer-contact", "answer-contact"}
	bad := base
	bad.Rights = []string{"Not A Right"}
	if err := apply(bad); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("a bad right: %v", err)
	}
	if err := apply(with); err != nil {
		t.Fatal(err)
	}
	if got := ceilings(); len(got) != 1 || got[0] != `.github/workflows/x.yml {"role":"member","rights":["answer-contact"]}` {
		t.Fatalf("the grant list: %q", got)
	}
	if err := apply(with); err != nil || ans.State != runners.JobGrantDone {
		t.Fatalf("again: %+v %v", ans, err)
	}
	// Without the right it is another grant: refused, never changed in place.
	if err := apply(base); !api.IsCode(err, api.CodeConflict) || !strings.Contains(err.Error(), "ceiling") {
		t.Fatalf("the same grant without its right: %v", err)
	}
	// An owner of the pool project on another machine adds none, by the grants route either.
	tok, err := df.owner.MintToken(ctx, api.MintTokenRequest{As: "bo", Project: "pool", Role: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	remote := client.WithHandler(df.dm.Handler)
	remote.Token, remote.Project, remote.ProjectFrom = tok.Secret, "pool", "flag"
	add := func(c *client.Client, to computeapi.GrantTo, ceiling string) error {
		_, err := computeclient.AddSecretGrant(ctx, c, computeapi.AddSecretGrantRequest{To: to, Kind: computeapi.SecretKindPotluckToken,
			Name: "POTLUCK_TOKEN", Scopes: []string{"box"}, HostClass: "trusted", Ceiling: json.RawMessage(ceiling)})
		return err
	}
	z := computeapi.GrantTo{Job: &computeapi.GrantJob{Repo: "acme/app", Workflow: ".github/workflows/z.yml", Ref: "refs/heads/main", Events: []string{"push"}}}
	if err := add(remote, z, `{"role":"member","rights":["answer-contact"]}`); !api.IsCode(err, api.CodeForbidden) {
		t.Fatalf("a remote owner gave a right: %v", err)
	}
	if err := add(df.owner, computeapi.GrantTo{Role: "member"}, `{"role":"member","rights":["answer-contact"]}`); !api.IsCode(err, api.CodeForbidden) {
		t.Fatalf("a right on a person's grant: %v", err)
	}
	if err := add(remote, z, `{"role":"member"}`); err != nil {
		t.Fatalf("a remote owner's plain grant: %v", err)
	}
	if got := ceilings(); len(got) != 2 || strings.Contains(got[1], "rights") {
		t.Fatalf("after: %q", got)
	}
}
