package wiring_test

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sengirunners/potluck/internal/parked"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/project"
	"github.com/sengirunners/potluck/kit/server"
	"github.com/sengirunners/potluck/wiring"
)

// Removing a pool while another switches to a team must not stall: a switch
// holds the registry's lock while it waits for registry.db's write lock, and
// Remove's transaction holds that write lock while its hooks (the runners
// and run targets modules') run, so a hook that asks the registry waits for
// the switch, which waits for the transaction, until the busy timeout fails
// the switch. A hook registered before the modules' parks the switch at that
// point; Remove must still finish at once.
func TestRemoveWhileAnotherSwitchesToTeam(t *testing.T) {
	home, err := os.MkdirTemp("", "zm")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	cfg, err := config.LoadFrom(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Human, cfg.Machine = "judy", "mini"

	var reg *project.Registry
	var other string // the pool the test switches
	switched := make(chan error, 1)
	parkSwitch := func(ctx context.Context, _ *sql.Tx, _ project.RemoveTarget, _ project.RemoveOptions) error {
		go func() { switched <- reg.SetTeam(context.WithoutCancel(ctx), other, true) }()
		parked.Wait(t, "project.(*Registry).SetTeam", "ExecContext") // holds the registry lock, waits for the write lock
		return nil
	}
	first := func(d *core.Deps) ([]core.Module, error) {
		reg = d.Projects
		reg.OnRemove(parkSwitch) // before the modules': it runs first
		return wiring.Compute(d)
	}
	dm, err := server.New(context.Background(), cfg, nil, first)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dm.Close() })

	owner := reg.Local("")
	mk := func(slug string) api.ProjectRef {
		t.Helper()
		p, err := reg.Create(context.Background(), owner, api.NewProjectRequest{Slug: slug,
			RepoRules: api.RepoRules{Paths: []string{filepath.Join(t.TempDir(), slug)}}})
		if err != nil {
			t.Fatal(err)
		}
		return p.Ref()
	}
	gone := mk("gone")
	other = mk("other").ID

	removed := make(chan error, 1)
	go func() {
		_, err := reg.Remove(context.Background(), owner, gone.Slug, project.RemoveOptions{})
		removed <- err
	}()
	select {
	case err := <-removed:
		if err != nil {
			t.Fatalf("Remove: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Remove waited for a switch that waits for its transaction")
	}
	if err := <-switched; err != nil {
		t.Fatalf("the switch failed: %v", err)
	}
	if !reg.IsTeam(other) {
		t.Fatal("the other pool did not become a team")
	}
}
