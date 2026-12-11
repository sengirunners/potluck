package runtarget

// A database recipe's previous image. When an admin's set replaces a recipe,
// the authority keeps the recipe it replaced, one per name, in the project's
// own store (never in project.toml). While lenders catch up with a new image,
// a binding that lends only the replaced one boots that instead of refusing.
// The previous is kept beside the image it was replaced by and counts only
// while the recipe still has that image. Only Put and Remove write the
// section while a daemon runs; a hand edit is read when one starts, and
// Start then forgets every previous whose recipe is gone or has another
// image (forgetStalePrevious), so a recipe written any other way has none,
// even one put back by hand as it was.

import (
	"context"
	"database/sql"
	"errors"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/database"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/store"
	"github.com/sengirunners/potluck/protocol"
)

var databasePreviousMigrations = []store.Migration{
	{Kind: store.KindProject, Name: "runtarget/0014_database_previous", Script: `CREATE TABLE run_database_previous (
  name     TEXT PRIMARY KEY,
  current  TEXT NOT NULL,
  image    TEXT NOT NULL,
  manifest TEXT NOT NULL
);`},
}

// databaseSets serializes a set or remove of one recipe with the record of
// its previous, so two sets never leave the older one's previous standing.
var databaseSets keyLocks

// recordPrevious keeps replaced as recipe name's previous while the recipe's
// image is current; replaced nil (a new name) forgets any.
func (s *Service) recordPrevious(ctx context.Context, project, name, current string, replaced *database.Recipe) error {
	db, err := s.d.Store.Project(s.d.System().Scope, authz.Write, project)
	if err != nil {
		return err
	}
	if replaced == nil {
		_, err = db.ExecContext(ctx, `DELETE FROM run_database_previous WHERE name=?`, name)
		return err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO run_database_previous (name, current, image, manifest) VALUES (?, ?, ?, ?)
ON CONFLICT (name) DO UPDATE SET current=excluded.current, image=excluded.image, manifest=excluded.manifest`,
		name, current, replaced.Image, replaced.Manifest)
	return err
}

// previousRecipe is current's previous: nil when none was recorded, it was
// recorded for another image than current's, or it no longer checks.
func (s *Service) previousRecipe(ctx context.Context, current *protocol.Database) *protocol.Database {
	db, err := s.d.Store.Project(s.d.System().Scope, authz.Read, current.Project)
	if err != nil {
		return nil
	}
	var by string
	p := protocol.Database{Project: current.Project, Name: current.Name}
	err = db.QueryRowContext(ctx, `SELECT current, image, manifest FROM run_database_previous WHERE name=?`, current.Name).Scan(&by, &p.Image, &p.Manifest)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.d.Log.Warn("database recipe: previous unreadable", "project", current.Project, "name", current.Name, "err", err)
		}
		return nil
	}
	if by != current.Image || p.Image == current.Image {
		return nil
	}
	if _, err := database.Check(&p); err != nil {
		return nil
	}
	return &p
}

// chooseDatabase is the recipe a new box of binding b boots: current when b
// lends its image, or when nobody can tell what b lends (lendsDatabaseImage
// then lets the host's driver answer, as before); else current's previous
// when b is known to lend that; else current, which the acquire refuses as
// unlent.
func (s *Service) chooseDatabase(ctx context.Context, b computeapi.RunTarget, current *protocol.Database) *protocol.Database {
	if lends, known := s.lendsPin(ctx, b, current.Image); lends || !known {
		return current
	}
	if p := s.previousRecipe(ctx, current); p != nil {
		if lends, _ := s.lendsPin(ctx, b, p.Image); lends {
			return p
		}
	}
	return current
}

// forgetStalePrevious drops, in every project, each previous whose recipe is
// gone or no longer has the image that replaced it: at daemon start, after
// project.toml was read, before an acquire can choose one.
func (s *Service) forgetStalePrevious(ctx context.Context) {
	for _, p := range s.d.Store.Projects(s.d.System().Scope, authz.Write) {
		images := map[string]string{}
		for _, r := range database.Recipes(s.d.Projects, p.ID) {
			images[r.Name] = r.Image
		}
		rows, err := p.DB.QueryContext(ctx, `SELECT name, current FROM run_database_previous`)
		if err != nil {
			s.d.Log.Warn("database recipe: previous unreadable", "project", p.ID, "err", err)
			continue
		}
		var stale []string
		for rows.Next() {
			var name, current string
			if rows.Scan(&name, &current) == nil && images[name] != current {
				stale = append(stale, name)
			}
		}
		_ = rows.Close()
		for _, name := range stale {
			if _, err := p.DB.ExecContext(ctx, `DELETE FROM run_database_previous WHERE name=? AND current<>?`, name, images[name]); err != nil {
				s.d.Log.Warn("database recipe: stale previous not forgotten", "project", p.ID, "name", name, "err", err)
			}
		}
	}
}
