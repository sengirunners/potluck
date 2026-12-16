package teamlink_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/tailnet/tailnettest"
	"github.com/sengirunners/potluck/kit/teamlink"
)

// A replica's call of a route its authority lacks says the authority is
// older; the authority's own not_found on a route it has is passed on.
func TestCallRemoteNamesAnAuthorityWithoutTheRoute(t *testing.T) {
	teamlink.BeatsOff.Store(true)
	t.Cleanup(func() { teamlink.BeatsOff.Store(false) })
	ctx := context.Background()
	tn := tailnettest.New()
	h := startHome(t, tn, tempHome(t), "mini", "mini-human",
		tailnettest.Identity{NodeID: "nMINI", NodeKey: "nodekey:mini", Login: "judy@example.com", Host: "mini"}, nil)
	m := startHome(t, tn, tempHome(t), "laptop", "laptop-human",
		tailnettest.Identity{NodeID: "nLAPTOP", NodeKey: "nodekey:laptop", Login: "ana@example.com", Host: "laptop"}, nil)
	p, err := h.c.CreateProject(ctx, api.NewProjectRequest{Slug: "orchid"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.c.ProjectTeam(ctx, "orchid"); err != nil {
		t.Fatal(err)
	}
	inv, err := h.c.Invite(ctx, api.InviteRequest{Project: "orchid", As: "ana", Role: api.RoleMember})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.c.Join(ctx, api.JoinRequest{Code: inv.Code}); err != nil {
		t.Fatal(err)
	}
	x := m.link.ByName(p.ID)
	var ne *api.Error
	raw := m.link.CallRemote(ctx, x, http.MethodGet, "/v0/team/no-such-route", nil, nil)
	if !errors.As(raw, &ne) || !strings.Contains(string(ne.Data), `"no_route":true`) {
		t.Fatalf("a missing route does not carry no_route in its data: %v", raw)
	}
	call := func(path string) error {
		return teamlink.OlderFor(m.link.CallRemote(ctx, x, http.MethodGet, path, nil, nil), x, "this")
	}
	if err := call("/v0/team/no-such-route"); !api.IsCode(err, api.CodeUnavailable) {
		t.Fatalf("missing route: %v", err)
	}
	if err := call("/v0/projects/nope"); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("missing project: %v", err)
	}
}
