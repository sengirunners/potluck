package runners_test

import (
	"context"
	"database/sql"
	"errors"
	"testing"
	"time"

	"github.com/sengirunners/potluck/internal/parked"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/project"
	"github.com/sengirunners/potluck/runners"
	"github.com/sengirunners/potluck/wiring"
)

// Removing a project while runners setup moves the broker to another pool
// must not stall: the setup writes registry.db (it drops the old pool's
// pending states) while it saves config.json, and Remove's transaction holds
// registry.db's write lock while the broker's hook reads the runners config.
// If the save held that config's lock across its write, each would wait for
// the other until SQLite's busy limit failed the setup. A hook registered
// before the modules' parks the setup at its write; Remove must still finish
// at once, and the setup after it. A setup onto the pool being removed is
// refused: the broker stays on the pool it had.
func TestRemoveWhileSetupMovesThePool(t *testing.T) {
	t.Run("another pool", func(t *testing.T) { removeWhileSetup(t, "other", "other", false) })
	t.Run("the pool being removed", func(t *testing.T) { removeWhileSetup(t, "gone", "pool", true) })
}

func removeWhileSetup(t *testing.T, to, want string, refused bool) {
	var reg *project.Registry
	var owner *client.Client
	setupDone := make(chan error, 1)
	park := func(ctx context.Context, _ *sql.Tx, _ project.RemoveTarget, _ project.RemoveOptions) error {
		go func() {
			setupDone <- owner.Do(context.WithoutCancel(ctx), "POST", "/v0/runners/setup", runners.SetupRequest{Pool: to}, nil)
		}()
		parked.Wait(t, "runners.(*Service).setup", "ExecContext") // inside its config save, waiting for the write lock
		return nil
	}
	wire := func(d *core.Deps) ([]core.Module, error) {
		reg = d.Projects
		reg.OnRemove(park) // before the modules': it runs first
		return wiring.Compute(d)
	}
	f := newPoolFixtureWired(t, func(r *config.Runners) { r.GitHub.Slug = "z3-compute" }, nil, wire)
	owner = f.owner
	ctx := context.Background()
	for _, slug := range []string{"other", "gone"} {
		if _, err := f.owner.CreateProject(ctx, api.NewProjectRequest{Slug: slug, RepoRules: api.RepoRules{Paths: []string{t.TempDir()}}}); err != nil {
			t.Fatal(err)
		}
	}

	removed := make(chan error, 1)
	go func() {
		_, err := reg.Remove(ctx, reg.Local(""), "gone", project.RemoveOptions{})
		removed <- err
	}()
	select {
	case err := <-removed:
		if err != nil {
			t.Fatalf("Remove: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Remove waited for a setup that waits for its transaction")
	}
	select {
	case err := <-setupDone:
		var e *api.Error
		if refused && (!errors.As(err, &e) || e.Code != api.CodeNotFound) || !refused && err != nil {
			t.Fatalf("setup: %v, want refused %v", err, refused)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("the setup did not finish once Remove committed")
	}
	if st := f.setup(t); st.Pool != want {
		t.Errorf("the broker's pool is %q, want %s", st.Pool, want)
	}
}
