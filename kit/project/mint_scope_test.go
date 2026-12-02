package project

import (
	"testing"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
)

// A plain mint needs the caller's own scope to cover everything the new
// token could reach. A token with no project reaches every project its
// identity holds a grant in, now or later, so only an unrestricted caller
// (the socket's owner, the daemon) mints one; a capped session or a token
// caller is refused with or without a project it administers.
func TestMintNeedsTheCallersScopeToCoverTheToken(t *testing.T) {
	f := newFixture(t)
	helper, err := f.reg.Mint(f.ctx, f.local, api.MintTokenRequest{As: "helper", Project: "orchid", Role: "owner"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.reg.Grant(f.ctx, f.local, api.GrantRequest{Identity: "helper", Project: "side", Role: "owner"}); err != nil {
		t.Fatal(err)
	}
	remote, err := f.reg.FromToken(f.ctx, helper.Secret, true)
	if err != nil {
		t.Fatal(err)
	}
	capped := func(r authz.Relation) *authz.Subject {
		s := f.local.ForSession("mini/abcd1234")
		s.Scope = s.Scope.Capped(f.orchid.ID, r)
		return s
	}
	refused := map[string]struct {
		sub  *authz.Subject
		req  api.MintTokenRequest
		code string
	}{
		"a capped member, no project":        {capped(authz.Member), api.MintTokenRequest{As: "judy", Role: "owner"}, api.CodeForbidden},
		"a capped owner, no project":         {capped(authz.Owner), api.MintTokenRequest{As: "helper", Role: "owner"}, api.CodeForbidden},
		"a capped owner, no project, member": {capped(authz.Owner), api.MintTokenRequest{As: "helper", Role: "member"}, api.CodeForbidden},
		"a capped owner, a new identity":     {capped(authz.Owner), api.MintTokenRequest{As: "newcomer", Role: "owner"}, api.CodeForbidden},
		"a capped owner, no grant":           {capped(authz.Owner), api.MintTokenRequest{As: "helper", Role: "owner", NoGrant: true}, api.CodeForbidden},
		"a capped member, its project":       {capped(authz.Member), api.MintTokenRequest{As: "helper", Project: "orchid", Role: "member"}, api.CodeForbidden},
		"a capped owner, another project":    {capped(authz.Owner), api.MintTokenRequest{As: "helper", Project: "side", Role: "owner"}, api.CodeNotFound},
		"a token caller, no project":         {remote, api.MintTokenRequest{As: "helper", Role: "owner"}, api.CodeForbidden},
		"no caller, no project":              {nil, api.MintTokenRequest{As: "helper", Role: "owner"}, api.CodeForbidden},
		"no caller, a project":               {nil, api.MintTokenRequest{As: "helper", Project: "orchid", Role: "owner"}, api.CodeForbidden},
	}
	tokens, grants, identities := f.count(t, "tokens"), f.count(t, "grants"), f.count(t, "identities")
	for name, c := range refused {
		if out, err := f.reg.Mint(f.ctx, c.sub, c.req); !api.IsCode(err, c.code) {
			t.Errorf("%s: %+v, %v; want %s", name, out.Token, err, c.code)
		}
	}
	if f.count(t, "tokens") != tokens || f.count(t, "grants") != grants || f.count(t, "identities") != identities {
		t.Fatal("a refused mint wrote something")
	}

	// What the caller covers still mints: a capped owner inside its project,
	// and the socket's owner with no project.
	if _, err := f.reg.Mint(f.ctx, capped(authz.Owner), api.MintTokenRequest{As: "helper", Project: "orchid", Role: "owner"}); err != nil {
		t.Errorf("a capped owner in its own project: %v", err)
	}
	if _, err := f.reg.Mint(f.ctx, f.local, api.MintTokenRequest{As: "helper", Role: "owner"}); err != nil {
		t.Errorf("the socket's owner, no project: %v", err)
	}
	if _, err := f.reg.Mint(f.ctx, f.local.ForSession("mini/abcd1234"), api.MintTokenRequest{As: "helper", Role: "owner"}); err != nil {
		t.Errorf("an uncapped session, no project: %v", err)
	}
}
