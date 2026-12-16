package project

import (
	"strings"
	"testing"

	"github.com/sengirunners/potluck/kit/api"
)

// join is who's GitHub join from node to orchid (area "" for the whole
// project) through a GitHub grant, as account github:<who>.
func (f *fixture) join(who, node, area, role string) (Admitted, error) {
	return f.reg.Admit(f.ctx, AdmitInput{Node: node, Machine: strings.ToLower(node) + "-mac", Identity: who, Project: f.orchid.ID, Area: area,
		Role: role, By: "github:9 grant:github:8:", Account: "github:" + who})
}

// A whole-project grant an owner gives after removing an area does not
// open that area to a GitHub join, and the area join it would have let in
// leaves nothing behind for a later whole-project removal to miss: the
// person stays out of the area until an owner grants the area itself
// (zm-eakh.12.23.28, review of #583 finding 1).
func TestWholeProjectGrantDoesNotOpenARemovedArea(t *testing.T) {
	f := teamFixture(t)
	grant := func(area, role string) {
		t.Helper()
		if _, err := f.reg.Grant(f.ctx, f.local, api.GrantRequest{Identity: "ann", Project: "orchid", Area: area, Role: role}); err != nil {
			t.Fatal(err)
		}
	}
	grant("billing", "member")
	if _, err := f.reg.Revoke(f.ctx, f.local, api.GrantRequest{Identity: "ann", Project: "orchid", Area: "billing"}); err != nil {
		t.Fatal(err)
	}
	grant("", "member")
	if out, err := f.join("ann", "nANN1", "billing", "guest"); !api.IsCode(err, api.CodeForbidden) {
		t.Fatalf("ann's billing join after the owner granted her the whole project: %+v, %v; want refused", out.Cap, err)
	}
	if _, err := f.reg.Revoke(f.ctx, f.local, api.GrantRequest{Identity: "ann", Project: "orchid"}); err != nil {
		t.Fatal(err)
	}
	if out, err := f.join("ann", "nANN2", "billing", "guest"); !api.IsCode(err, api.CodeForbidden) {
		t.Fatalf("ann's billing join after the owner then removed the whole project: %+v, %v; want refused", out.Cap, err)
	}
	if got, err := f.reg.JoinCap(f.ctx, "ann", "github:ann", f.orchid.ID, "billing", "member"); err != nil || got != "" {
		t.Fatalf("JoinCap of ann's billing join: %q, %v; want refused, as the join is", got, err)
	}
}

// A whole-project removal holds an area join even when an earlier lowering
// left the area's own ceiling above it.
func TestWholeProjectRemovalHoldsAnAreaCeilingAboveIt(t *testing.T) {
	f := teamFixture(t)
	if _, err := f.join("carol", "nCAROL1", "billing", "member"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reg.Grant(f.ctx, f.local, api.GrantRequest{Identity: "carol", Project: "orchid", Area: "billing", Role: "guest"}); err != nil {
		t.Fatal(err)
	}
	who, err := f.reg.Identity(f.ctx, "carol")
	if err != nil {
		t.Fatal(err)
	}
	// The GitHub grant that let her in goes, and its grant row with it; the
	// billing ceiling (guest) stays.
	if gone, err := f.reg.RevokeAdmitted(f.ctx, who.ID, f.orchid.ID, "billing", "github:9 grant:github:8:"); err != nil || !gone {
		t.Fatalf("revoking the admitted grant: %v, %v", gone, err)
	}
	if _, err := f.reg.Grant(f.ctx, f.local, api.GrantRequest{Identity: "carol", Project: "orchid", Role: "member"}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.reg.Revoke(f.ctx, f.local, api.GrantRequest{Identity: "carol", Project: "orchid"}); err != nil {
		t.Fatal(err)
	}
	if out, err := f.join("carol", "nCAROL2", "billing", "guest"); !api.IsCode(err, api.CodeForbidden) {
		t.Fatalf("carol, removed from the whole project, joined billing under its older guest ceiling: %+v, %v; want refused", out.Cap, err)
	}
}

// A lowering that removes an invite the identity's area grant already
// covered says so in its answer (zm-eakh.12.23.29).
func TestLoweringNamesTheInvitesItCancels(t *testing.T) {
	f := teamFixture(t)
	for _, area := range []string{"", "billing"} {
		if _, err := f.reg.Grant(f.ctx, f.local, api.GrantRequest{Identity: "dan", Project: "orchid", Area: area, Role: "member"}); err != nil {
			t.Fatal(err)
		}
	}
	inviteSecret(t, f, "dan", "billing", "member")
	g, err := f.reg.Grant(f.ctx, f.local, api.GrantRequest{Identity: "dan", Project: "orchid", Role: "guest"})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.CancelledInvites) != 1 || g.CancelledInvites[0].As != "dan" || g.CancelledInvites[0].Area != "billing" || g.CancelledInvites[0].Role != "member" {
		t.Fatalf("lowering dan: cancelled invites %+v; want his billing member invite", g.CancelledInvites)
	}
}

// A lowering's answer shows an area's admin only the cancelled invites on
// its area: an area removal also cancels the identity's whole-project
// invite (it would cover the area), which that admin is not shown.
func TestCancelledInvitesShownOnlyWhereTheCallerIsAdmin(t *testing.T) {
	f := teamFixture(t)
	if _, err := f.reg.Grant(f.ctx, f.local, api.GrantRequest{Identity: "dan", Project: "orchid", Area: "billing", Role: "member"}); err != nil {
		t.Fatal(err)
	}
	inviteSecret(t, f, "dan", "", "member")
	inviteSecret(t, f, "dan", "billing", "guest")
	tok, err := f.reg.Mint(f.ctx, f.local, api.MintTokenRequest{As: "ada", Project: "orchid", Area: "billing", Role: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	ada, err := f.reg.FromToken(f.ctx, tok.Secret, true)
	if err != nil {
		t.Fatal(err)
	}
	g, err := f.reg.Revoke(f.ctx, ada, api.GrantRequest{Identity: "dan", Project: "orchid", Area: "billing"})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.CancelledInvites) != 1 || g.CancelledInvites[0].Area != "billing" || g.CancelledInvites[0].Role != "guest" {
		t.Fatalf("billing admin's removal of dan: cancelled invites %+v; want only his billing guest invite", g.CancelledInvites)
	}
	invs, err := f.reg.Invites(f.ctx)
	if err != nil {
		t.Fatal(err)
	}
	for _, inv := range invs {
		if inv.As == "dan" {
			t.Fatalf("dan's invite %+v outlived the removal; want both cancelled", inv)
		}
	}
}
