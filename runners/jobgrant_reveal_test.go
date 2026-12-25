package runners_test

import (
	"context"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/runners"
)

// passReq asks a pass for acme/app's workflow on push, acting in project.
func passReq(project, workflow string) runners.JobGrantRequest {
	return runners.JobGrantRequest{Repo: "acme/app", Workflows: []string{workflow}, Events: []string{"push"}, Project: project}
}

// A job grant plan from off the pool machine's socket names only what was
// asked: the issuer's own reasons stay with that machine's owner even for a
// caller who reads the token's project, a project asked by its ULID is
// echoed as asked, and a member of the pool who is not an admin of the
// link's area cannot tell a project that is there, blocked or missing apart.
func TestJobGrantPlanNamesOnlyWhatWasAsked(t *testing.T) {
	ctx := context.Background()
	rf := newReachFixture(t)
	reg := rf.dm.Deps.Projects
	req := passReq("oncall", "x.yml")

	// bo owns hr too; a token of bo's with no project reads both pool and
	// hr, from another machine. The issuer's as identity is nothing in hr:
	// its reason names that identity, which this caller does not see.
	if _, err := reg.Grant(ctx, reg.Local(""), api.GrantRequest{Identity: "bo", Role: "owner", Project: "hr"}); err != nil {
		t.Fatal(err)
	}
	wtok, err := rf.owner.MintToken(ctx, api.MintTokenRequest{As: "bo", Role: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	wide := client.WithHandler(rf.dm.Handler)
	wide.Token, wide.Project, wide.ProjectFrom = wtok.Secret, "pool", "flag"
	if _, err := wide.GetProject(ctx, "hr"); err != nil {
		t.Fatalf("the wide token reads hr: %v", err)
	}
	hr := passReq("hr", "w.yml")
	if ans, err := rf.plan(t, wide, hr); !api.IsCode(err, api.CodeConflict) || strings.Contains(err.Error(), "lander") {
		t.Errorf("a reader of hr off the socket: %+v %v, want a conflict naming no identity", ans, err)
	}

	// The project by its ULID, with an area it lacks: the refusal names the
	// ULID as asked, never the slug of a project the caller cannot read.
	oncall, ok := reg.Lookup("oncall")
	if !ok {
		t.Fatal("no oncall")
	}
	byID := req
	byID.Project, byID.Area = oncall.ID, "nope"
	if ans, err := rf.plan(t, rf.mac, byID); !api.IsCode(err, api.CodeBadRequest) || strings.Contains(err.Error(), "oncall") ||
		!strings.Contains(err.Error(), oncall.ID) {
		t.Errorf("oncall by its ULID: %+v %v, want bad_request naming the ULID and not the slug", ans, err)
	}

	// A member of the pool operates it but is no admin of the link's area:
	// oncall (there), oncall's y.yml (a rule in the way) and billing
	// (missing) answer alike.
	mtok, err := rf.owner.MintToken(ctx, api.MintTokenRequest{As: "mo", Project: "pool", Role: "member"})
	if err != nil {
		t.Fatal(err)
	}
	member := client.WithHandler(rf.dm.Handler)
	member.Token, member.Project, member.ProjectFrom = mtok.Secret, "pool", "flag"
	_, there := rf.plan(t, member, req)
	_, blocked := rf.plan(t, member, passReq("oncall", "y.yml"))
	_, missing := rf.plan(t, member, passReq("billing", "x.yml"))
	if there == nil || blocked == nil || missing == nil || there.Error() != missing.Error() || blocked.Error() != missing.Error() {
		t.Errorf("a member: there %v, blocked %v, missing %v: want one refusal", there, blocked, missing)
	}
	if !api.IsCode(missing, api.CodeForbidden) {
		t.Errorf("a member: %v, want forbidden", missing)
	}
}
