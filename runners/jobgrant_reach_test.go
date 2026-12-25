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
	"github.com/sengirunners/potluck/runners"
)

// reachFixture is a pool machine with project oncall, where the issuer's
// as identity (lander) is a member, project hr, where it is nothing, and a
// guest rule for acme/app's y.yml in oncall; mac is the pool owner's token
// on another machine, capped to the pool: it reads neither oncall nor hr.
// cover says whether GitHub shows the App acme/app (at first it does).
type reachFixture struct {
	*doorFixture
	mac   *client.Client
	cover func(bool)
}

func newReachFixture(t *testing.T) reachFixture {
	t.Helper()
	ctx := context.Background()
	df := newDoorFixture(t, false)
	reg := df.dm.Deps.Projects
	for _, slug := range []string{"oncall", "hr"} {
		if _, err := df.owner.CreateProject(ctx, api.NewProjectRequest{Slug: slug}); err != nil {
			t.Fatal(err)
		}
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
	covered := true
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
	tok, err := df.owner.MintToken(ctx, api.MintTokenRequest{As: "bo", Project: "pool", Role: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	mac := client.WithHandler(df.dm.Handler)
	mac.Token, mac.Project, mac.ProjectFrom = tok.Secret, "pool", "flag"
	if _, err := mac.GetProject(ctx, "oncall"); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("the Mac reads oncall: %v, want not_found", err)
	}
	return reachFixture{df, mac, func(on bool) { df.gh.mu.Lock(); covered = on; df.gh.mu.Unlock() }}
}

func (rf reachFixture) plan(t *testing.T, c *client.Client, req runners.JobGrantRequest) (runners.JobGrantAnswer, error) {
	t.Helper()
	var ans runners.JobGrantAnswer
	err := c.Do(context.Background(), "POST", "/v0/runners/job_grants/plan", req, &ans)
	return ans, err
}

// stepState is the state of the answer's step name ("" when it has none).
func stepState(ans runners.JobGrantAnswer, name string) string {
	for _, s := range ans.Steps {
		if s.Step == name {
			return s.State
		}
	}
	return ""
}

// The pool's owner on another machine, whose token reads only the pool,
// plans a pass that acts in a project it cannot read: the plan says whether
// that project and its area exist and whether a job rule or a pass is in the
// way, and nothing more (not the rule in the way, nor the issuer's members).
// Anyone who may not operate the pool learns nothing: a project they cannot
// read answers as a missing one.
func TestJobGrantPlanOfAProjectThePoolOperatorCannotRead(t *testing.T) {
	ctx := context.Background()
	rf := newReachFixture(t)
	req := runners.JobGrantRequest{Repo: "acme/app", Workflows: []string{"x.yml"}, Events: []string{"push"}, Project: "oncall"}
	var ans runners.JobGrantAnswer
	if err := rf.owner.Do(ctx, "POST", "/v0/runners/job_grants", req, &ans); err != nil || ans.State != runners.JobGrantDone {
		t.Fatalf("the pool machine's owner gives the pass: %+v %v", ans, err)
	}

	// The pass there, as asked: done.
	if ans, err := rf.plan(t, rf.mac, req); err != nil || ans.State != runners.JobGrantDone ||
		stepState(ans, "rule") != "already" || stepState(ans, "grant .github/workflows/x.yml") != "already" {
		t.Fatalf("the pass as it is: %+v %v, want done", ans, err)
	}
	// The pass there without the right: a conflict, never done.
	with := req
	with.Rights = []string{"answer-contact"}
	if ans, err := rf.plan(t, rf.mac, with); !api.IsCode(err, api.CodeConflict) || !strings.Contains(err.Error(), "ceiling") {
		t.Fatalf("the pass with a right it lacks: %+v %v, want a conflict over its ceiling", ans, err)
	}
	// Another project, a made-up one or a made-up area: refused, never done.
	other := req
	other.Project = "billing"
	if ans, err := rf.plan(t, rf.mac, other); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("a missing project: %+v %v, want not_found", ans, err)
	}
	area := req
	area.Area = "nope"
	if ans, err := rf.plan(t, rf.mac, area); !api.IsCode(err, api.CodeBadRequest) || !strings.Contains(err.Error(), "nope") {
		t.Fatalf("a missing area: %+v %v, want bad_request naming it", ans, err)
	}
	// A rule of another reach in the way: said, not shown.
	y := req
	y.Workflows = []string{"y.yml"}
	if ans, err := rf.plan(t, rf.mac, y); !api.IsCode(err, api.CodeConflict) || !strings.Contains(err.Error(), "job rule") || strings.Contains(err.Error(), "guest") {
		t.Fatalf("a rule of another reach: %+v %v, want a conflict naming no role", ans, err)
	}
	// The issuer's other reasons may name its members: not to this caller.
	hr := req
	hr.Project, hr.Workflows = "hr", []string{"w.yml"}
	if ans, err := rf.plan(t, rf.mac, hr); !api.IsCode(err, api.CodeConflict) || strings.Contains(err.Error(), "lander") || strings.Contains(err.Error(), "already has a job rule") {
		t.Fatalf("a project the issuer's identity is not in: %+v %v, want a conflict naming no identity", ans, err)
	}
	if err := rf.owner.Do(ctx, "POST", "/v0/runners/job_grants/plan", hr, &ans); err == nil || !strings.Contains(err.Error(), "lander") {
		t.Fatalf("the pool machine's owner: %+v %v, want the reason", ans, err)
	}
	// A new workflow in oncall: what it would add.
	z := req
	z.Workflows = []string{"z.yml"}
	if ans, err := rf.plan(t, rf.mac, z); err != nil || ans.State != runners.JobGrantWouldChange || stepState(ans, "rule") != "would add" {
		t.Fatalf("a new workflow: %+v %v, want would_change", ans, err)
	}

	// A guest of the pool, and an owner of hr who is nothing in the pool:
	// oncall, which they cannot read, answers as billing, which is missing.
	gtok, err := rf.owner.MintToken(ctx, api.MintTokenRequest{As: "gus", Project: "pool", Role: "guest"})
	if err != nil {
		t.Fatal(err)
	}
	htok, err := rf.owner.MintToken(ctx, api.MintTokenRequest{As: "hana", Project: "hr", Role: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	for _, tok := range []string{gtok.Secret, htok.Secret} {
		c := client.WithHandler(rf.dm.Handler)
		c.Token = tok
		_, hidden := rf.plan(t, c, req)
		_, missing := rf.plan(t, c, other)
		if hidden == nil || missing == nil || hidden.Error() != missing.Error() {
			t.Errorf("hidden %v, missing %v: want the same refusal", hidden, missing)
		}
	}
}

// Before the owner's click on GitHub, the plan reads the project, area, rule
// and passes as it does after: what the apply would refuse after the click
// is refused now, with nothing kept, and a request that can finish waits and
// then finishes, its plan done from the other machine.
func TestJobGrantPlanBeforeTheClickReadsTheRest(t *testing.T) {
	ctx := context.Background()
	rf := newReachFixture(t)
	req := runners.JobGrantRequest{Repo: "acme/app", Workflows: []string{"x.yml"}, Events: []string{"push"}, Project: "oncall"}
	var ans runners.JobGrantAnswer
	if err := rf.owner.Do(ctx, "POST", "/v0/runners/job_grants", req, &ans); err != nil || ans.State != runners.JobGrantDone {
		t.Fatalf("the pass: %+v %v", ans, err)
	}
	rf.cover(false) // the App lost the repository

	if ans, err := rf.plan(t, rf.mac, req); err != nil || ans.State != runners.JobGrantNeedsOwner || ans.Next == nil ||
		stepState(ans, "app") != "missing" || stepState(ans, "rule") != "already" || stepState(ans, "grant .github/workflows/x.yml") != "already" {
		t.Fatalf("the pass as it is: %+v %v, want needs_owner with the rule and grant there", ans, err)
	}
	with := req
	with.Rights = []string{"answer-contact"}
	if ans, err := rf.plan(t, rf.mac, with); !api.IsCode(err, api.CodeConflict) || !strings.Contains(err.Error(), "ceiling") {
		t.Fatalf("the pass with a right it lacks: %+v %v, want a conflict over its ceiling", ans, err)
	}
	other := req
	other.Project = "no-such-project"
	if ans, err := rf.plan(t, rf.mac, other); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("a missing project: %+v %v, want not_found", ans, err)
	}
	area := req
	area.Area = "nope"
	if ans, err := rf.plan(t, rf.mac, area); !api.IsCode(err, api.CodeBadRequest) {
		t.Fatalf("a missing area: %+v %v, want bad_request", ans, err)
	}
	y := req
	y.Workflows = []string{"y.yml"}
	if ans, err := rf.plan(t, rf.mac, y); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("a rule of another reach: %+v %v, want conflict", ans, err)
	}
	// The apply refuses the same at once and keeps nothing.
	if err := rf.owner.Do(ctx, "POST", "/v0/runners/job_grants", with, &ans); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("the apply with a right the pass lacks: %+v %v, want conflict", ans, err)
	}
	var waits struct {
		Requests []runners.JobGrantWait `json:"requests"`
	}
	if err := rf.owner.Do(ctx, "GET", "/v0/runners/job_grants", nil, &waits); err != nil || len(waits.Requests) != 0 {
		t.Fatalf("kept: %+v %v, want none", waits, err)
	}

	// A new workflow: needs_owner, its rule and grant would be added; kept,
	// and done once GitHub shows the repository.
	z := req
	z.Workflows = []string{"z.yml"}
	if ans, err := rf.plan(t, rf.mac, z); err != nil || ans.State != runners.JobGrantNeedsOwner ||
		stepState(ans, "rule") != "would add" || stepState(ans, "grant .github/workflows/z.yml") != "would add" {
		t.Fatalf("a new workflow: %+v %v, want needs_owner, adding its rule and grant", ans, err)
	}
	if err := rf.owner.Do(ctx, "POST", "/v0/runners/job_grants", z, &ans); err != nil || ans.State != runners.JobGrantWaiting {
		t.Fatalf("the apply: %+v %v, want waiting", ans, err)
	}
	rf.cover(true)
	rf.clock.advance(2 * time.Minute)
	rf.svc.Sweep(ctx)
	if ans, err := rf.plan(t, rf.mac, z); err != nil || ans.State != runners.JobGrantDone {
		t.Fatalf("after the click: %+v %v, want done", ans, err)
	}
}

// A waiting request whose rule the issuer refuses before the owner's click
// (here config.json edited by hand) keeps waiting and says why; once the
// edit is undone it says the page again, and after the click it finishes.
func TestJobGrantWaitOutlivesARefusalBeforeTheClick(t *testing.T) {
	ctx := context.Background()
	rf := newReachFixture(t)
	rf.cover(false)
	req := runners.JobGrantRequest{Repo: "acme/app", Workflows: []string{"z.yml"}, Events: []string{"push"}, Project: "oncall"}
	var ans runners.JobGrantAnswer
	if err := rf.owner.Do(ctx, "POST", "/v0/runners/job_grants", req, &ans); err != nil || ans.State != runners.JobGrantWaiting || ans.Next == nil {
		t.Fatalf("the apply: %+v %v, want waiting", ans, err)
	}
	page := ans.Next.Say
	wait := func() runners.JobGrantWait {
		t.Helper()
		var waits struct {
			Requests []runners.JobGrantWait `json:"requests"`
		}
		if err := rf.owner.Do(ctx, "GET", "/v0/runners/job_grants", nil, &waits); err != nil || len(waits.Requests) != 1 {
			t.Fatalf("requests: %+v %v, want one", waits, err)
		}
		return waits.Requests[0]
	}
	hand := config.SecretsCeiling{Project: "oncall", Role: "guest", Repo: "acme/hand", Workflows: []string{".github/workflows/h.yml"}}
	edit := func(add bool) {
		t.Helper()
		if _, err := config.Update(rf.dm.Deps.Config.Home, func(f *config.File) error {
			is := f.Secrets.Issuers["pool"]
			if add {
				is.Ceiling = append(is.Ceiling, hand)
			} else {
				is.Ceiling = is.Ceiling[:len(is.Ceiling)-1]
			}
			f.Secrets.Issuers["pool"] = is
			return nil
		}); err != nil {
			t.Fatal(err)
		}
	}
	sweep := func() {
		rf.clock.advance(20 * time.Minute)
		rf.svc.Sweep(ctx)
	}

	edit(true)
	sweep()
	if w := wait(); w.State != "waiting" || !strings.Contains(w.Say, "restart the daemon") {
		t.Fatalf("after a hand edit: %+v, want waiting, saying why", w)
	}
	edit(false)
	sweep()
	if w := wait(); w.State != "waiting" || w.Say != page {
		t.Fatalf("the edit undone: %+v, want waiting with the page (%q)", w, page)
	}
	rf.cover(true)
	sweep()
	if w := wait(); w.State != "done" {
		t.Fatalf("after the click: %+v, want done", w)
	}
}

// Before the owner's click, a pass of the same job on another branch that
// differs refuses nothing. Of a repository GitHub named the default branch
// of (connected), the plan reads that branch's pass alone; of one it never
// did, the pass of any branch, and one that differs is said, naming its ref.
func TestJobGrantPlanBeforeTheClickWarnsOfAnotherBranch(t *testing.T) {
	ctx := context.Background()
	rf := newReachFixture(t)
	rf.cover(false)
	var links struct {
		Links []runners.Link `json:"links"`
	}
	if err := rf.owner.Do(ctx, "GET", "/v0/runners/links", nil, &links); err != nil || len(links.Links) != 1 {
		t.Fatalf("links %+v %v", links, err)
	}
	release, err := computeclient.AddSecretGrant(ctx, rf.owner, computeapi.AddSecretGrantRequest{Area: links.Links[0].Area,
		To:   computeapi.GrantTo{Job: &computeapi.GrantJob{Repo: "acme/app", Workflow: ".github/workflows/y.yml", Ref: "refs/heads/release", Events: []string{"schedule"}}},
		Kind: computeapi.SecretKindPotluckToken, Name: "POTLUCK_TOKEN", Scopes: []string{"box"}, HostClass: "trusted",
		Ceiling: json.RawMessage(`{"role":"guest"}`)})
	if err != nil {
		t.Fatal(err)
	}
	req := runners.JobGrantRequest{Repo: "acme/app", Workflows: []string{"y.yml"}, Project: "oncall", Role: "guest"} // as the rule there
	const grant = "grant .github/workflows/y.yml"

	// Connected: GitHub named main its default branch.
	if ans, err := rf.plan(t, rf.mac, req); err != nil || ans.State != runners.JobGrantNeedsOwner || stepState(ans, grant) != "would add" || len(ans.Warnings) != 0 {
		t.Fatalf("connected: %+v %v, want needs_owner, a pass on main to add, no warning", ans, err)
	}

	// Not connected: the default branch is not known.
	var gone map[string]string
	if err := rf.owner.Do(ctx, "DELETE", "/v0/runners/repos/acme/app", nil, &gone); err != nil {
		t.Fatal(err)
	}
	ans, err := rf.plan(t, rf.mac, req)
	if err != nil || ans.State != runners.JobGrantNeedsOwner || stepState(ans, grant) != "would add" ||
		len(ans.Warnings) != 1 || !strings.Contains(ans.Warnings[0], "refs/heads/release") || !strings.Contains(ans.Warnings[0], release.ID) {
		t.Fatalf("not connected: %+v %v, want needs_owner, warning of the pass on refs/heads/release", ans, err)
	}
	if err := rf.owner.Do(ctx, "POST", "/v0/runners/job_grants", req, &ans); err != nil || ans.State != runners.JobGrantWaiting {
		t.Fatalf("the apply: %+v %v, want waiting", ans, err)
	}
	rf.cover(true)
	rf.clock.advance(2 * time.Minute)
	rf.svc.Sweep(ctx)
	if ans, err := rf.plan(t, rf.mac, req); err != nil || ans.State != runners.JobGrantDone {
		t.Fatalf("after the click: %+v %v, want done", ans, err)
	}

	// The App loses the repository: the default branch the click's steps
	// read is the ref planned, and its pass is there.
	rf.cover(false)
	if ans, err := rf.plan(t, rf.mac, req); err != nil || ans.State != runners.JobGrantNeedsOwner || stepState(ans, grant) != "already" || len(ans.Warnings) != 0 {
		t.Fatalf("without the App: %+v %v, want needs_owner, the pass already there, no warning", ans, err)
	}
}
