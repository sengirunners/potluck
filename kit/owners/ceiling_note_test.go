package owners_test

import (
	"context"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/owners"
)

// placeholder is the command a GitHubGrant.Note names: the grant to the
// identity itself, with the role left to the owner.
const placeholder = "potluck grant <identity> <role> <project[/area]>"

// carlJoins is a join of carl's node to orchid, approved: the area and
// role are what his grants give.
func carlJoins(t *testing.T, x *ox, carlID int64) (*api.RedeemResponse, error) {
	t.Helper()
	x.gh.Approver(carlID, 0)
	out, err := carlNode(x).join(t, "orchid", "host-b")
	return out.Join, err
}

// billing adds area billing (and sales) to orchid.
func billing(t *testing.T, x *ox) {
	t.Helper()
	for _, a := range []string{"billing", "sales"} {
		if _, err := x.owner.AddArea(context.Background(), "orchid", api.Area{Name: a, Work: []string{"local-" + a + "-*"}}); err != nil {
			t.Fatal(err)
		}
	}
}

// An owner's removal holds against a GitHub user grant naming the person,
// however it is ordered against the removal: made after it, made again
// after a second removal, or joined by an org's grant. The grant's answer
// and the GitHub grants list say the grant does not undo the removal and
// that a grant to the identity does; the owner's grant to the identity
// lets the person back in, and the note goes (zm-eakh.12.23.28; review of
// #583 finding 2).
func TestGitHubUserGrantDoesNotLiftARemoval(t *testing.T) {
	x := newOX(t, "Iv1.fakeclient")
	ctx := context.Background()
	teamProject(t, x, "orchid")
	carl, _ := x.gh.AddUser("carlexample", "User")
	org, _ := x.gh.AddUser("acme-org", "Organization")
	x.gh.AddMember(org.ID, x.viewer, "active")
	x.gh.AddMember(org.ID, carl.ID, "active")
	userGrant := func() api.GitHubGrant {
		t.Helper()
		g, err := x.owner.GrantGitHub(ctx, api.GitHubGrantRequest{Owner: "@carlexample", Role: "member", Project: "orchid"})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	refused := func(when string) {
		t.Helper()
		if j, err := carlJoins(t, x, carl.ID); !api.IsCode(err, api.CodeForbidden) {
			t.Fatalf("removed carl joined %s: %+v, %v; want refused", when, j, err)
		}
	}
	if g := userGrant(); g.Note != "" || len(g.Ceilings) != 0 {
		t.Fatalf("first grant to carl: %+v; want no ceiling, no note", g)
	}
	if j, err := carlJoins(t, x, carl.ID); err != nil || j.Cap.Role != "member" {
		t.Fatalf("carl's first join: %+v, %v", j, err)
	}
	if _, err := x.owner.Revoke(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid"}); err != nil {
		t.Fatal(err)
	}
	refused("on the user grant made before his removal")

	const note = "@carlexample's joins through this grant get less than member: an owner removed carlexample from orchid. " +
		"This GitHub grant does not undo that. A project owner can, by granting that identity itself a role (not @carlexample): " + placeholder
	if g := userGrant(); len(g.Ceilings) != 1 || g.Note != note {
		t.Fatalf("user grant after the removal: %+v; want his removal and the note %q", g, note)
	}
	refused("on a user grant made after his removal")

	if _, err := x.owner.GrantGitHub(ctx, api.GitHubGrantRequest{Owner: "acme-org", Role: "member", Project: "orchid"}); err != nil {
		t.Fatal(err)
	}
	refused("through an org grant")

	// A second removal, with no join in between, then the user grant again.
	if _, err := x.owner.Grant(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid", Role: "guest"}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.owner.Revoke(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid"}); err != nil {
		t.Fatal(err)
	}
	userGrant()
	refused("on a user grant made after a second removal")

	gl, err := x.owner.GitHubGrants(ctx, "orchid")
	if err != nil {
		t.Fatal(err)
	}
	for _, lg := range gl.Grants {
		if lg.Login == "carlexample" && lg.Note != note {
			t.Fatalf("GitHub grants list, carl's grant: %+v; want the note %q", lg, note)
		}
		if lg.Login != "carlexample" && (lg.Note != "" || len(lg.Ceilings) != 0) {
			t.Fatalf("the org's grant shows ceilings: %+v", lg)
		}
	}

	// The command the note names, filled in by the owner.
	if _, err := x.owner.Grant(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid", Role: "member"}); err != nil {
		t.Fatal(err)
	}
	if j, err := carlJoins(t, x, carl.ID); err != nil || j.Cap.Role != "member" {
		t.Fatalf("carl's join after the owner granted his identity member: %+v, %v; want member", j, err)
	}
	if g := userGrant(); g.Note != "" || len(g.Ceilings) != 0 {
		t.Fatalf("grant to carl after the owner's grant: %+v; want no ceiling, no note", g)
	}
}

// A lowering holds a GitHub user grant made after it at the lowered role,
// and the grant's answer says so (zm-eakh.12.23.28).
func TestGitHubUserGrantDoesNotLiftALowering(t *testing.T) {
	x := newOX(t, "Iv1.fakeclient")
	ctx := context.Background()
	teamProject(t, x, "orchid")
	carl, _ := x.gh.AddUser("carlexample", "User")
	if _, err := x.owner.GrantGitHub(ctx, api.GitHubGrantRequest{Owner: "@carlexample", Role: "member", Project: "orchid"}); err != nil {
		t.Fatal(err)
	}
	if j, err := carlJoins(t, x, carl.ID); err != nil || j.Cap.Role != "member" {
		t.Fatalf("carl's first join: %+v, %v", j, err)
	}
	if _, err := x.owner.Grant(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid", Role: "guest"}); err != nil {
		t.Fatal(err)
	}
	g, err := x.owner.GrantGitHub(ctx, api.GitHubGrantRequest{Owner: "@carlexample", Role: "member", Project: "orchid"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(g.Note, "@carlexample's joins through this grant get less than member: an owner lowered carlexample to guest in orchid. This GitHub grant does not undo that.") {
		t.Fatalf("user grant after the lowering: note %q; want the lowering's", g.Note)
	}
	if j, err := carlJoins(t, x, carl.ID); err != nil || j.Cap.Role != "guest" {
		t.Fatalf("lowered carl's join on a later user grant: %+v, %v; want guest", j, err)
	}
}

// The note is only for a ceiling that holds this grant's joins back: not
// one at or above the grant's role, not one on another area, and not when
// a grant the identity holds on the grant's own object floors the join
// (review of #583 at df4bf169).
func TestNoteOnlyWhenACeilingHoldsThisGrantBack(t *testing.T) {
	x := newOX(t, "Iv1.fakeclient")
	ctx := context.Background()
	teamProject(t, x, "orchid")
	billing(t, x)
	carl, _ := x.gh.AddUser("carlexample", "User")
	gh := func(area, role string) api.GitHubGrant {
		t.Helper()
		g, err := x.owner.GrantGitHub(ctx, api.GitHubGrantRequest{Owner: "@carlexample", Role: role, Project: "orchid", Area: area})
		if err != nil {
			t.Fatal(err)
		}
		return g
	}
	gh("", "member")
	if j, err := carlJoins(t, x, carl.ID); err != nil || j.Cap.Role != "member" {
		t.Fatalf("carl's first join: %+v, %v", j, err)
	}
	if _, err := x.owner.Grant(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid", Role: "guest"}); err != nil {
		t.Fatal(err)
	}
	if g := gh("", "guest"); len(g.Ceilings) != 1 || g.Note != "" {
		t.Fatalf("guest grant over a lowering to guest: %+v; want the ceiling listed, no note", g)
	}
	if g := gh("", "member"); g.Note == "" {
		t.Fatalf("member grant over a lowering to guest: %+v; want a note", g)
	}

	// Removed from billing only: a grant of sales is not held back by it.
	if _, err := x.owner.Grant(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid", Role: "member"}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.owner.RevokeGitHub(ctx, api.GitHubGrantRequest{Owner: "@carlexample", Project: "orchid"}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.owner.Grant(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid", Area: "billing", Role: "member"}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.owner.Revoke(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid", Area: "billing"}); err != nil {
		t.Fatal(err)
	}
	if g := gh("sales", "member"); g.Note != "" {
		t.Fatalf("sales grant after a billing removal: note %q; want none", g.Note)
	}
	// With the whole project lowered to guest too, a sales grant's note
	// names that lowering, not billing's removal.
	for _, role := range []string{"member", "guest"} {
		if _, err := x.owner.Grant(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid", Role: role}); err != nil {
			t.Fatal(err)
		}
	}
	if g := gh("sales", "member"); !strings.Contains(g.Note, "lowered carlexample to guest in orchid.") || strings.Contains(g.Note, "billing") {
		t.Fatalf("sales grant after a billing removal and a whole-project lowering: note %q; want the lowering only", g.Note)
	}
	// A billing grant: billing's removal holds it back, the whole project's
	// lowering to guest does not hold a guest grant back.
	if g := gh("billing", "member"); !strings.Contains(g.Note, "an owner removed carlexample from orchid/billing.") {
		t.Fatalf("billing grant after a billing removal: note %q; want the removal", g.Note)
	}
	if g := gh("billing", "guest"); !strings.Contains(g.Note, "an owner removed carlexample from orchid/billing.") || strings.Contains(g.Note, "lowered") {
		t.Fatalf("billing guest grant: note %q; want billing's removal only", g.Note)
	}

	// Removed from the whole project, with a billing guest grant the owner
	// gave the identity itself: a GitHub billing guest grant's joins get
	// guest (that grant floors them), so no note, though the ceilings stay.
	if _, err := x.owner.Revoke(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid"}); err != nil {
		t.Fatal(err)
	}
	if _, err := x.owner.Grant(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid", Area: "billing", Role: "guest"}); err != nil {
		t.Fatal(err)
	}
	if g := gh("billing", "guest"); len(g.Ceilings) != 2 || g.Note != "" {
		t.Fatalf("billing guest grant once the identity holds billing guest: %+v; want both ceilings listed, no note", g)
	}
	// The sales grant (member) would win the join; take it.
	if _, err := x.owner.RevokeGitHub(ctx, api.GitHubGrantRequest{Owner: "@carlexample", Project: "orchid", Area: "sales"}); err != nil {
		t.Fatal(err)
	}
	if j, err := carlJoins(t, x, carl.ID); err != nil || j.Cap.Role != "guest" || j.Cap.Area != "billing" {
		t.Fatalf("carl's join on the billing guest grant: %+v, %v; want billing guest, as the note's absence says", j, err)
	}
}

// After an area removal, a whole-project GitHub grant's joins are held too
// (a whole-project join covers the area): the note names the area's
// removal, and the owner's grant of the area to the identity lets the
// whole-project join in (review of #583 at 5dc8683e, finding 3).
func TestNoteAfterAnAreaRemovalHoldsAWholeProjectGrant(t *testing.T) {
	x := newOX(t, "Iv1.fakeclient")
	ctx := context.Background()
	teamProject(t, x, "orchid")
	billing(t, x)
	carl, _ := x.gh.AddUser("carlexample", "User")
	if _, err := x.owner.GrantGitHub(ctx, api.GitHubGrantRequest{Owner: "@carlexample", Role: "member", Project: "orchid", Area: "billing"}); err != nil {
		t.Fatal(err)
	}
	if j, err := carlJoins(t, x, carl.ID); err != nil || j.Cap.Area != "billing" {
		t.Fatalf("carl's billing join: %+v, %v", j, err)
	}
	if _, err := x.owner.Revoke(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid", Area: "billing"}); err != nil {
		t.Fatal(err)
	}
	g, err := x.owner.GrantGitHub(ctx, api.GitHubGrantRequest{Owner: "@carlexample", Role: "member", Project: "orchid"})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(g.Note, "@carlexample's joins through this grant get less than member: an owner removed carlexample from orchid/billing.") {
		t.Fatalf("whole-project grant after a billing removal: note %q", g.Note)
	}
	if j, err := carlJoins(t, x, carl.ID); !api.IsCode(err, api.CodeForbidden) {
		t.Fatalf("carl's whole-project join after his billing removal: %+v, %v; want refused", j, err)
	}
	if _, err := x.owner.Grant(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid", Area: "billing", Role: "member"}); err != nil {
		t.Fatal(err)
	}
	if j, err := carlJoins(t, x, carl.ID); err != nil || j.Cap.Role != "member" || j.Cap.Area != "" {
		t.Fatalf("carl's whole-project join after the owner granted billing: %+v, %v; want member of orchid", j, err)
	}
}

// An admin of an area only is not told of a whole-project removal it
// cannot see: its GitHub grant of the area to the person shows no ceiling
// and no note, while the project owner's grant of the same names it.
func TestAreaAdminIsNotToldOfAWholeProjectRemoval(t *testing.T) {
	x := newOX(t, "Iv1.fakeclient")
	ctx := context.Background()
	teamProject(t, x, "orchid")
	billing(t, x)
	carl, _ := x.gh.AddUser("carlexample", "User")
	if _, err := x.owner.GrantGitHub(ctx, api.GitHubGrantRequest{Owner: "@carlexample", Role: "member", Project: "orchid"}); err != nil {
		t.Fatal(err)
	}
	if _, err := carlJoins(t, x, carl.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := x.owner.Revoke(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid"}); err != nil {
		t.Fatal(err)
	}
	mint, err := x.owner.MintToken(ctx, api.MintTokenRequest{As: "ada", Project: "orchid", Area: "billing", Role: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	ada, err := x.dm.Deps.Projects.FromToken(ctx, mint.Secret, true)
	if err != nil {
		t.Fatal(err)
	}
	g, err := x.svc.Grant(ctx, ada, api.GitHubGrantRequest{Owner: "@carlexample", Role: "member", Project: "orchid", Area: "billing"})
	if err != nil || len(g.Ceilings) != 0 || g.Note != "" {
		t.Fatalf("billing admin's grant to carl: %+v, %v; want no ceiling and no note", g, err)
	}
	g, err = x.owner.GrantGitHub(ctx, api.GitHubGrantRequest{Owner: "@carlexample", Role: "member", Project: "orchid", Area: "billing"})
	if err != nil || !strings.Contains(g.Note, "an owner removed carlexample from orchid.") {
		t.Fatalf("the owner's grant of billing to carl: %+v, %v; want the removal named", g, err)
	}
}

// A GitHub user grant lifts nothing for an identity that is or was also
// another account's: a grant to either account leaves the shared
// identity's removal holding both (zm-eakh.12.23.33).
func TestUserGrantLiftsNoSharedIdentity(t *testing.T) {
	x := newOX(t, "Iv1.fakeclient")
	ctx := context.Background()
	teamProject(t, x, "orchid")
	carl, _ := x.gh.AddUser("carlexample", "User")
	mal, _ := x.gh.AddUser("malexample", "User")
	if _, err := x.owner.GrantGitHub(ctx, api.GitHubGrantRequest{Owner: "@carlexample", Role: "member", Project: "orchid"}); err != nil {
		t.Fatal(err)
	}
	x.gh.Approver(carl.ID, 0)
	if out, err := carlNode(x).join(t, "orchid", "host-b"); err != nil || out.Join.Identity != "carlexample" {
		t.Fatalf("carl's join: %+v, %v", out, err)
	}
	// The identity is unlinked from carl and linked to mal: both accounts
	// are or were it.
	if _, err := x.owner.UnlinkGitHubIdentity(ctx, "carlexample", false); err != nil {
		t.Fatal(err)
	}
	who, err := x.dm.Deps.Projects.Identity(ctx, "carlexample")
	if err != nil {
		t.Fatal(err)
	}
	if err := owners.LinkNow(x.svc, ctx, who, acct(mal, "User")); err != nil {
		t.Fatal(err)
	}
	if _, err := x.owner.Revoke(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid"}); err != nil {
		t.Fatal(err)
	}
	for _, acc := range []struct {
		login string
		id    int64
		node  string
	}{{"malexample", mal.ID, "nMAL1"}, {"carlexample", carl.ID, "nCARL9"}} {
		g, err := x.owner.GrantGitHub(ctx, api.GitHubGrantRequest{Owner: "@" + acc.login, Role: "member", Project: "orchid"})
		if err != nil || len(g.Ceilings) != 1 || !strings.Contains(g.Note, "an owner removed carlexample from orchid. This GitHub grant does not undo that.") {
			t.Fatalf("user grant to @%s: %+v, %v; want the shared identity's removal shown, not undone", acc.login, g, err)
		}
		x.gh.Approver(acc.id, 0)
		nd := node{x: x, rm: core.Remote{Login: acc.login + "@example.com", Node: acc.node, NodeID: acc.node, NodeKey: "nodekey:" + acc.node}}
		if out, err := nd.join(t, "orchid", strings.ToLower(acc.node)); !api.IsCode(err, api.CodeForbidden) {
			t.Fatalf("@%s joined over the shared identity's removal: %+v, %v; want refused", acc.login, out.Join, err)
		}
	}
}

// Somebody joining only through an org's grant in a project where an owner
// removed someone is let in, and the owners (not the joiner) are told: it
// may be the removed person on a second account in the org
// (zm-eakh.12.23.30).
func TestOrgJoinAfterARemovalTellsTheOwners(t *testing.T) {
	x := newOX(t, "Iv1.fakeclient")
	ctx := context.Background()
	teamProject(t, x, "orchid")
	carl, _ := x.gh.AddUser("carlexample", "User")
	alt, _ := x.gh.AddUser("carl-alt", "User")
	org, _ := x.gh.AddUser("acme-org", "Organization")
	for _, id := range []int64{x.viewer, carl.ID, alt.ID} {
		x.gh.AddMember(org.ID, id, "active")
	}
	if _, err := x.owner.GrantGitHub(ctx, api.GitHubGrantRequest{Owner: "acme-org", Role: "member", Project: "orchid"}); err != nil {
		t.Fatal(err)
	}
	told := func() string { return strings.Join(x.mail.to("orchid", "owners"), "\n") }
	x.gh.Approver(carl.ID, 0)
	if _, err := carlNode(x).join(t, "orchid", "host-b"); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(told(), "only through org") {
		t.Fatalf("a join with no removal in the project was flagged: %s", told())
	}
	if _, err := x.owner.Revoke(ctx, api.GrantRequest{Identity: "carlexample", Project: "orchid"}); err != nil {
		t.Fatal(err)
	}
	x.gh.Approver(alt.ID, 0)
	nd := node{x: x, rm: core.Remote{Login: "carl@example.com", Node: "host-z", NodeID: "nALT1", NodeKey: "nodekey:alt"}}
	out, err := nd.join(t, "orchid", "host-z")
	if err != nil || out.Join.Identity != "carl-alt" {
		t.Fatalf("the second account's join: %+v, %v; want let in as carl-alt", out, err)
	}
	if m := told(); !strings.Contains(m, "@carl-alt") || !strings.Contains(m, "only through org @acme-org") || !strings.Contains(m, "carlexample") {
		t.Fatalf("owners were not told of the org-only join after carl's removal: %s", m)
	}
	if m := strings.Join(x.mail.to("orchid", "human:carl-alt"), "\n"); strings.Contains(m, "only through org") {
		t.Fatalf("the joiner was told what the owners were: %s", m)
	}

	// carl-alt's second machine is not a new person: no second notice.
	x.gh.Approver(alt.ID, 0)
	nd2 := node{x: x, rm: core.Remote{Login: "carl@example.com", Node: "host-y", NodeID: "nALT2", NodeKey: "nodekey:alt2"}}
	if out, err := nd2.join(t, "orchid", "host-y"); err != nil || out.Join.Identity != "carl-alt" {
		t.Fatalf("carl-alt's second machine: %+v, %v", out, err)
	}
	if n := strings.Count(told(), "only through org"); n != 1 {
		t.Fatalf("owners got %d org-only notices after carl-alt's second machine; want the first only: %s", n, told())
	}

	// An account an admin also granted by name joins through the org's
	// stronger grant: it is no stranger, so no notice.
	dee, _ := x.gh.AddUser("dee", "User")
	x.gh.AddMember(org.ID, dee.ID, "active")
	if _, err := x.owner.GrantGitHub(ctx, api.GitHubGrantRequest{Owner: "@dee", Role: "guest", Project: "orchid"}); err != nil {
		t.Fatal(err)
	}
	x.gh.Approver(dee.ID, 0)
	nd3 := node{x: x, rm: core.Remote{Login: "dee@example.com", Node: "host-d", NodeID: "nDEE1", NodeKey: "nodekey:dee"}}
	if out, err := nd3.join(t, "orchid", "host-d"); err != nil || out.Join.Cap.Role != "member" {
		t.Fatalf("dee's join through the org: %+v, %v; want member", out, err)
	}
	if m := told(); strings.Count(m, "only through org") != 1 {
		t.Fatalf("owners were told of dee, whom an admin granted by name: %s", m)
	}
}
