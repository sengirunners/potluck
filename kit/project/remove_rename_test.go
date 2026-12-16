package project

import (
	"context"
	"database/sql"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sengirunners/potluck/internal/parked"
	"github.com/sengirunners/potluck/kit/api"
)

// A rename of a pool waiting on registry.db's write lock while Remove's
// transaction holds it answers not found once the pool is gone, and leaves
// neither name pointing at it: both resolve to nothing, both can be created
// again, and the new pool can be removed.
func TestRenameDuringRemoveAnswersNotFound(t *testing.T) {
	f := newFixture(t)
	fern := "fern"
	renamed := make(chan error, 1)
	var once sync.Once // the first Remove only
	f.reg.OnRemove(func(ctx context.Context, _ *sql.Tx, _ RemoveTarget, _ RemoveOptions) error {
		once.Do(func() {
			go func() {
				_, err := f.reg.Update(context.WithoutCancel(ctx), f.local, f.orchid.ID, api.UpdateProjectRequest{Slug: &fern})
				renamed <- err
			}()
			parked.Wait(t, "project.(*Registry).Update", "ExecContext") // holds the registry lock, waits for the write lock
		})
		return nil
	})
	r, err := f.reg.Remove(f.ctx, f.local, "orchid", RemoveOptions{})
	if err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if r.Project.Slug != "orchid" {
		t.Fatalf("removed %+v, want orchid", r.Project)
	}
	if err := <-renamed; !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("rename of the removed pool: %v, want not found", err)
	}
	f.nothingLeft(t, "orchid", "fern")
}

// A rename that lands after Remove read the pool but before its transaction
// leaves no name of the pool behind: Remove drops the new slug, not the one
// it read. registry.db's write lock, held here, keeps Remove waiting in that
// gap; the rename is started once Remove has waited long enough that
// SQLite's busy wait polls far less often for it than for the rename, so the
// rename takes the lock first.
func TestRenameBeforeRemoveTransaction(t *testing.T) {
	f := newFixture(t)
	fern := "fern"
	hold, err := f.st.Registry().BeginTx(f.ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Rollback()
	if _, err := hold.Exec(`UPDATE projects SET name = name WHERE id = ?`, f.side.ID); err != nil {
		t.Fatal(err)
	}
	removed := make(chan error, 1)
	go func() {
		_, err := f.reg.Remove(context.Background(), f.local, "orchid", RemoveOptions{})
		removed <- err
	}()
	parked.Wait(t, "project.(*Registry).Remove", "BeginTx") // has read the pool, waits for the write lock
	time.Sleep(400 * time.Millisecond)
	renamed := make(chan error, 1)
	go func() {
		_, err := f.reg.Update(context.Background(), f.local, f.orchid.ID, api.UpdateProjectRequest{Slug: &fern})
		renamed <- err
	}()
	parked.Wait(t, "project.(*Registry).Update", "ExecContext")
	if err := hold.Commit(); err != nil {
		t.Fatal(err)
	}
	renameErr := <-renamed
	if err := <-removed; err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if renameErr != nil && !api.IsCode(renameErr, api.CodeNotFound) {
		t.Fatalf("rename: %v", renameErr)
	}
	f.nothingLeft(t, "orchid", "fern")
	if renameErr != nil {
		t.Skip("Remove took the write lock first: the rename in the gap was not reached")
	}
}

// nothingLeft checks no slug names a project any more, each can be taken by
// a new one, and that one can be removed.
func (f *fixture) nothingLeft(t *testing.T, slugs ...string) {
	t.Helper()
	for _, s := range slugs {
		if p, ok := f.reg.Lookup(s); ok {
			t.Fatalf("%s still names %+v", s, p)
		}
	}
	for _, s := range slugs {
		if _, err := f.reg.Create(f.ctx, f.local, api.NewProjectRequest{Slug: s,
			RepoRules: api.RepoRules{Paths: []string{filepath.Join(t.TempDir(), s)}}}); err != nil {
			t.Fatalf("create %s again: %v", s, err)
		}
		if _, err := f.reg.Remove(f.ctx, f.local, s, RemoveOptions{}); err != nil {
			t.Fatalf("remove the new %s: %v", s, err)
		}
	}
}
