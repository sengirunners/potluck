package runtarget_test

import (
	"context"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/ids"
)

// A host shares with a project by id only when this machine knows which
// authority holds that id: one of its own projects, a join it records (in
// any state), or an id a join bound to an authority's key and a leave kept.
// An id it never joined is refused, so no authority that answers a later
// join with it takes the share.
func TestHostShareRefusesAnIDNeverJoined(t *testing.T) {
	home, drv := hostFixture(t)
	revoked, left := ids.New(), ids.New()
	h := startHost(t, home, drv, joined(revoked, "old", api.RemoteRevoked))
	ctx := context.Background()
	if err := h.svc.BindKeyForTest(left); err != nil {
		t.Fatal(err)
	}
	own, err := h.owner.CreateProject(ctx, api.NewProjectRequest{Slug: "home"})
	if err != nil {
		t.Fatal(err)
	}
	bind := func(share string) error {
		_, err := computeclient.BindRunTarget(ctx, h.owner, computeapi.BindRunTargetRequest{Host: true, Replace: true, Share: []string{share}, Target: sandboxBox})
		return err
	}
	never := ids.New()
	if err := bind(never); !api.IsCode(err, api.CodeBadRequest) || !strings.Contains(err.Error(), "no join or authority key") {
		t.Fatalf("share with an id this machine never joined: %v, want a refusal", err)
	}
	for name, id := range map[string]string{"own project": own.ID, "revoked join": revoked, "bound after a leave": left} {
		if err := bind(id); err != nil {
			t.Errorf("share with the id of a %s: %v", name, err)
		}
	}
}
