package runners_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/issuers"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/tunnel"
	"github.com/sengirunners/potluck/runners"
)

// One request gives a repository's workflow its job grant: the App not
// given the repository yet answers the installation's settings page and
// keeps the request; once GitHub shows the repository, the broker finishes
// it by itself, and the job's next run gets a token acting in the rule's
// project, with no restart of the daemon at any point.
func TestJobGrantDoorWaitsForTheOwnersClickThenFinishes(t *testing.T) {
	ctx := context.Background()
	df := newDoorFixture(t, false)
	reg := df.dm.Deps.Projects
	if _, err := df.owner.CreateProject(ctx, api.NewProjectRequest{Slug: "oncall"}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Grant(ctx, reg.Local(""), api.GrantRequest{Identity: "lander", Role: "member", Project: "oncall"}); err != nil {
		t.Fatal(err)
	}
	// The issuer runs with a rule for another repository only.
	df.restart(t, func(c *config.Config) {
		c.File.Tunnel.URL = "https://authority.example"
		c.File.Secrets = config.Secrets{Issuers: map[string]config.SecretsIssuer{"pool": {Kind: issuers.KindPotluck, As: "lander",
			Ceiling: []config.SecretsCeiling{{Project: "oncall", Role: "member", Repo: "acme/other", Workflows: []string{".github/workflows/y.yml"}}}}}}
	})
	df.startIssuer(t)
	if err := df.cfg.Save(); err != nil { // a daemon's config is its file: the editor edits that
		t.Fatal(err)
	}

	// GitHub: the App's installation on acme is not given acme/app yet.
	covered := false
	df.gh.mu.Lock()
	inner := df.gh.extra
	df.gh.extra = func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/repos/acme/app/installation":
			if !covered {
				w.WriteHeader(404)
				fmt.Fprint(w, `{"message":"Not Found"}`)
				return true
			}
		case "/users/acme/installation":
			fmt.Fprintf(w, `{"id":%d}`, inst)
			return true
		}
		return inner != nil && inner(w, r)
	}
	df.gh.mu.Unlock()
	setCovered := func() { df.gh.mu.Lock(); covered = true; df.gh.mu.Unlock() }

	req := runners.JobGrantRequest{Repo: "acme/app", Workflows: []string{"x.yml"}, Events: []string{"push"}, Project: "oncall"}
	var plan runners.JobGrantAnswer
	if err := df.owner.Do(ctx, "POST", "/v0/runners/job_grants/plan", req, &plan); err != nil {
		t.Fatal(err)
	}
	wantURL := fmt.Sprintf("/organizations/acme/settings/installations/%d", inst)
	if plan.State != runners.JobGrantNeedsOwner || plan.Next == nil || !strings.HasSuffix(plan.Next.URL, wantURL) {
		t.Fatalf("the dry run: %+v, want needs_owner with ...%s", plan, wantURL)
	}
	var ans runners.JobGrantAnswer
	if err := df.owner.Do(ctx, "POST", "/v0/runners/job_grants", req, &ans); err != nil {
		t.Fatal(err)
	}
	if ans.State != runners.JobGrantWaiting || ans.Request == "" || ans.Next == nil || ans.Next.URL != plan.Next.URL {
		t.Fatalf("the apply: %+v, want waiting with the same page", ans)
	}
	var again runners.JobGrantAnswer
	if err := df.owner.Do(ctx, "POST", "/v0/runners/job_grants", req, &again); err != nil || again.Request != ans.Request {
		t.Fatalf("the same request again: %+v %v, want the one kept (%s)", again, err, ans.Request)
	}
	if n, err := jobGrants(ctx, df); err != nil || n != 0 {
		t.Fatalf("job grants while waiting: %d %v, want none", n, err)
	}
	df.svc.Sweep(ctx) // still not given: it waits
	var waits struct {
		Requests []runners.JobGrantWait `json:"requests"`
	}
	if err := df.owner.Do(ctx, "GET", "/v0/runners/job_grants?repo=acme/app", nil, &waits); err != nil || len(waits.Requests) != 1 || waits.Requests[0].State != "waiting" {
		t.Fatalf("waiting: %+v %v", waits, err)
	}

	// The owner adds the repository on GitHub's page; nobody runs anything.
	setCovered()
	df.clock.advance(2 * time.Minute)
	df.svc.Sweep(ctx)
	if err := df.owner.Do(ctx, "GET", "/v0/runners/job_grants?repo=acme/app", nil, &waits); err != nil || len(waits.Requests) != 1 || waits.Requests[0].State != "done" {
		t.Fatalf("after the click: %+v %v, want done", waits, err)
	}
	var status runners.JobGrantAnswer
	if err := df.owner.Do(ctx, "POST", "/v0/runners/job_grants/plan", req, &status); err != nil || status.State != runners.JobGrantDone {
		t.Fatalf("the status after: %+v %v, want done", status, err)
	}
	for _, s := range status.Steps {
		if s.State == "would add" || s.State == "missing" {
			t.Errorf("step %s is %s after done", s.Step, s.State)
		}
	}
	// Applying again changes nothing.
	if err := df.owner.Do(ctx, "POST", "/v0/runners/job_grants", req, &again); err != nil || again.State != runners.JobGrantDone {
		t.Fatalf("again: %+v %v", again, err)
	}
	for _, s := range again.Steps {
		if s.State == "added" {
			t.Errorf("again: step %s added", s.Step)
		}
	}
	if n, err := jobGrants(ctx, df); err != nil || n != 1 {
		t.Fatalf("job grants: %d %v, want one", n, err)
	}

	// The job's run now gets its token, from the issuer started before the
	// rule was added.
	df.set(func(d *doorGitHub) { d.runs[790] = doorRun{event: "push", branch: "main", sha: mainSHA} })
	df.served(t, 7901, 790, 1)
	df.ready(t, 1)
	df.deliver(t, "workflow_job", df.startOn(7901, 790, "acme/app", "potluck-a1-7901"))
	eventually(t, "the marker", df.marked)
	var cred string
	for _, s := range df.boxSecrets() {
		if s[0] == "POTLUCK_TOKEN" {
			cred = s[1]
		}
	}
	if cred == "" {
		t.Fatalf("no POTLUCK_TOKEN in the box: %v", df.boxSecrets())
	}
	c, err := tunnel.ParseBoxCredential(cred)
	if err != nil {
		t.Fatal(err)
	}
	reg = df.dm.Deps.Projects // the daemon restarted above
	sub, err := reg.FromTokenAt(ctx, c.Token, true, tunnel.BoxKeyID(c.Key))
	oncall, _ := reg.Lookup("oncall")
	if err != nil || sub.Cap == nil || sub.Cap.Project != oncall.ID || sub.Cap.Role != "member" {
		t.Fatalf("the token: %+v %v, want member on oncall", sub, err)
	}
}

func jobGrants(ctx context.Context, df *doorFixture) (int, error) {
	gl, err := computeclient.SecretGrants(ctx, df.owner)
	n := 0
	for _, g := range gl.Grants {
		if g.To.Job != nil {
			n++
		}
	}
	return n, err
}

// A dry run of a repository the App is given says what would change and
// changes nothing; a rule already there for the same workflow with another
// reach is refused, with nothing written; a person who is not the pool's
// owner cannot apply; nor can a request skip the issuer's checks (owner).
func TestJobGrantDoorDryRunAndRefusals(t *testing.T) {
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
			Ceiling: []config.SecretsCeiling{{Project: "oncall", Role: "guest", Repo: "acme/app", Workflows: []string{".github/workflows/y.yml"}}}}}}
	})
	df.startIssuer(t)
	if err := df.cfg.Save(); err != nil {
		t.Fatal(err)
	}
	req := runners.JobGrantRequest{Repo: "acme/app", Workflows: []string{"x.yml"}, Events: []string{"push"}, Project: "oncall"}
	var plan runners.JobGrantAnswer
	if err := df.owner.Do(ctx, "POST", "/v0/runners/job_grants/plan", req, &plan); err != nil {
		t.Fatal(err)
	}
	if plan.State != runners.JobGrantWouldChange {
		t.Fatalf("the dry run: %+v, want would_change", plan)
	}
	if n, _ := jobGrants(ctx, df); n != 0 || len(issuers.JobRules(df.dm.Deps).Rules()) != 1 {
		t.Fatalf("the dry run wrote: %d job grants, rules %+v", n, issuers.JobRules(df.dm.Deps).Rules())
	}
	var repos struct {
		Repos []runners.Repo `json:"repos"`
	}
	if err := df.owner.Do(ctx, "GET", "/v0/runners/repos", nil, &repos); err != nil {
		t.Fatal(err)
	}
	for _, r := range repos.Repos {
		if r.Repo == "acme/app" && r.By != "" && plan.Steps[2].State == "would add" {
			t.Fatalf("the dry run connected acme/app")
		}
	}

	// y.yml has a guest rule: asking member for it is another reach.
	bad := runners.JobGrantRequest{Repo: "acme/app", Workflows: []string{"y.yml"}, Events: []string{"push"}, Project: "oncall"}
	var ans runners.JobGrantAnswer
	if err := df.owner.Do(ctx, "POST", "/v0/runners/job_grants", bad, &ans); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("another reach for y.yml: %+v %v, want conflict", ans, err)
	}
	if n, _ := jobGrants(ctx, df); n != 0 {
		t.Fatalf("a refused request added %d job grants", n)
	}
	// An owner role is never a job's.
	owner := req
	owner.Role = "owner"
	if err := df.owner.Do(ctx, "POST", "/v0/runners/job_grants", owner, &ans); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("role owner: %v, want bad_request", err)
	}
	// The apply is the machine owner's, on its socket: a member's token is refused.
	tok, err := df.owner.MintToken(ctx, api.MintTokenRequest{As: "bo", Project: "pool", Role: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	member := client.WithHandler(df.dm.Handler)
	member.Token, member.Project, member.ProjectFrom = tok.Secret, "pool", "flag"
	if err := member.Do(ctx, "POST", "/v0/runners/job_grants", req, &ans); err == nil {
		t.Fatalf("a member applied: %+v", ans)
	}
	if n, _ := jobGrants(ctx, df); n != 0 {
		t.Fatalf("refused requests added %d job grants", n)
	}

	// A refusal at any step writes nothing at all: a bad name, a grant of
	// another reach already there for one of two files, the --public yes
	// on a private repository. The dry run answers the same refusal.
	rulesNow := func() int { return len(issuers.JobRules(df.dm.Deps).Rules()) }
	connected := func() bool {
		var rs struct {
			Repos []runners.Repo `json:"repos"`
		}
		_ = df.owner.Do(ctx, "GET", "/v0/runners/repos", nil, &rs)
		for _, r := range rs.Repos {
			if strings.EqualFold(r.Repo, "acme/app") {
				return true
			}
		}
		return false
	}
	wasConnected := connected()
	badName := req
	badName.Name = "bad-name"
	if err := df.owner.Do(ctx, "POST", "/v0/runners/job_grants/plan", badName, &ans); !api.IsCode(err, api.CodeBadRequest) {
		t.Errorf("a bad name's dry run: %+v %v, want bad_request", ans, err)
	}
	if err := df.owner.Do(ctx, "POST", "/v0/runners/job_grants", badName, &ans); !api.IsCode(err, api.CodeBadRequest) {
		t.Errorf("a bad name: %v, want bad_request", err)
	}
	var links struct {
		Links []runners.Link `json:"links"`
	}
	if err := df.owner.Do(ctx, "GET", "/v0/runners/links", nil, &links); err != nil || len(links.Links) != 1 {
		t.Fatalf("links %+v %v", links, err)
	}
	if _, err := computeclient.AddSecretGrant(ctx, df.owner, computeapi.AddSecretGrantRequest{Area: links.Links[0].Area,
		To:   computeapi.GrantTo{Job: &computeapi.GrantJob{Repo: "acme/app", Workflow: ".github/workflows/y.yml", Ref: "refs/heads/main", Events: []string{"push"}}},
		Kind: computeapi.SecretKindPotluckToken, Name: "POTLUCK_TOKEN", Scopes: []string{"box"}, HostClass: "trusted",
		Ceiling: json.RawMessage(`{"role":"guest"}`)}); err != nil {
		t.Fatal(err)
	}
	two := runners.JobGrantRequest{Repo: "acme/app", Workflows: []string{"x.yml", "y.yml"}, Events: []string{"push"}, Project: "oncall", Role: "guest"}
	if err := df.owner.Do(ctx, "POST", "/v0/runners/job_grants/plan", two, &ans); err == nil && ans.State != runners.JobGrantDone {
		// y.yml's rule (guest) and grant (guest) are there as asked; x.yml would add
		if ans.State != runners.JobGrantWouldChange {
			t.Errorf("two files' dry run: %+v", ans)
		}
	}
	twoMember := two
	twoMember.Role = "member"
	if err := df.owner.Do(ctx, "POST", "/v0/runners/job_grants/plan", twoMember, &ans); !api.IsCode(err, api.CodeConflict) {
		t.Errorf("a dry run over a rule of another reach: %+v %v, want conflict", ans, err)
	}
	if err := df.owner.Do(ctx, "POST", "/v0/runners/job_grants", twoMember, &ans); !api.IsCode(err, api.CodeConflict) {
		t.Errorf("an apply over a rule of another reach: %+v %v, want conflict", ans, err)
	}
	pub := req
	pub.Public = true
	if err := df.owner.Do(ctx, "POST", "/v0/runners/job_grants", pub, &ans); !api.IsCode(err, api.CodeBadRequest) {
		t.Errorf("--public on a private repository: %+v %v, want bad_request", ans, err)
	}
	if n, _ := jobGrants(ctx, df); n != 1 || rulesNow() != 1 || connected() != wasConnected {
		t.Fatalf("refusals wrote: %d job grants (want the 1 added by hand), %d rules (want 1), connected %v (was %v)", n, rulesNow(), connected(), wasConnected)
	}

	// The dry run and the requests list are an operator's of the pool: a
	// guest learns nothing.
	gtok, err := df.owner.MintToken(ctx, api.MintTokenRequest{As: "gus", Project: "pool", Role: "guest"})
	if err != nil {
		t.Fatal(err)
	}
	guest := client.WithHandler(df.dm.Handler)
	guest.Token, guest.Project, guest.ProjectFrom = gtok.Secret, "pool", "flag"
	if err := guest.Do(ctx, "POST", "/v0/runners/job_grants/plan", req, &ans); err == nil {
		t.Errorf("a guest's dry run: %+v", ans)
	}
	if err := guest.Do(ctx, "GET", "/v0/runners/job_grants", nil, &ans); err == nil {
		t.Errorf("a guest listed the requests")
	}
	// An admin of the pool on another machine, who cannot read the rule's
	// project, learns only that a rule is in the way, never its project or
	// reach.
	otok, err := df.owner.MintToken(ctx, api.MintTokenRequest{As: "ops", Project: "pool", Role: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	op := client.WithHandler(df.dm.Handler)
	op.Token, op.Project, op.ProjectFrom = otok.Secret, "pool", "flag"
	inPool := runners.JobGrantRequest{Repo: "acme/app", Workflows: []string{"y.yml"}, Events: []string{"push"}}
	err = op.Do(ctx, "POST", "/v0/runners/job_grants/plan", inPool, &ans)
	if !api.IsCode(err, api.CodeConflict) || strings.Contains(err.Error(), "oncall") || strings.Contains(err.Error(), "guest") {
		t.Errorf("an admin's dry run over another project's rule: %v, want a conflict naming neither project nor role", err)
	}
}
