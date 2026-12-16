package runtarget_test

import (
	"context"
	"os"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/server"
	"github.com/sengirunners/potluck/runtarget"
	"github.com/sengirunners/potluck/wiring"
)

// Removing a pool is refused while an acquire holds the lock of any of its
// sizes, also one the pool's project.toml did not name when Remove read it
// (a size bound since): the removal reads the pool before its transaction.
func TestRemoveRefusedWhileASizeBoundSinceIsMakingABox(t *testing.T) {
	home, err := os.MkdirTemp("", "zm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	t.Setenv("HOME", home)
	cfg, err := config.LoadFrom(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Human, cfg.Machine = "judy", "mini"
	dm, err := server.New(context.Background(), cfg, nil, wiring.Compute)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dm.Close() })
	var svc *runtarget.Service
	for _, m := range dm.Modules() {
		if s, ok := m.(*runtarget.Service); ok {
			svc = s
		}
	}
	ctx := context.Background()
	owner := client.WithHandler(dm.SocketHandler())
	p, err := owner.CreateProject(ctx, api.NewProjectRequest{Slug: "acme", RepoRules: api.RepoRules{Paths: []string{t.TempDir()}}})
	if err != nil {
		t.Fatal(err)
	}
	release := svc.HoldBinding(p.ID, "late")
	_, err = owner.RemoveProject(ctx, p.ID, false)
	if !api.IsCode(err, api.CodeConflict) || !strings.Contains(err.Error(), "a sandbox is being made in pool acme (size late)") {
		release()
		t.Fatalf("remove while size late makes a box: %v", err)
	}
	release()
	if _, err := owner.RemoveProject(ctx, p.ID, false); err != nil {
		t.Fatalf("remove once it is made: %v", err)
	}
}
