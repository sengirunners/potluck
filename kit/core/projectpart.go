package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/store"
)

// A project is the unit that moves, backs up and exports (zm-8fkk, owner
// decision A). Its project.db, issues.db and project.toml are its own files,
// but registry.db is shared by every project on the machine, and many
// modules keep rows there keyed by project (grants, asks, GitHub links,
// webhooks...). A ProjectPart is how the module that owns such a table
// writes that one project's rows out and reads them back in, so a project
// pack (parts/<name>.json) is complete without any module reading another's
// tables (each table has one owner). Rows stay in registry.db: nothing here
// runs on a request, and the auth path does not change.
//
// A module registers its part at wiring time (AddProjectPart). zm's
// coverage test fails when a registry.db table with a project column is
// carried by no registered part and is not listed as exempt with a reason.

// PackMode says what a project pack is for. A part decides per mode which
// of its rows go in; the base only passes it.
type PackMode int

const (
	// PackCopy is a copy for somewhere else: an export, an import as a new
	// project, a per-project backup restored as a copy. No token rows, no
	// paired devices; secret values never (they never are, in any mode).
	PackCopy PackMode = iota
	// PackMove is the project itself moving to another machine with the
	// same id: PackCopy's rows plus what lets every member keep working
	// without rejoining (the project's token hash rows and the machines
	// they are bound to; the paired devices of people with grants here).
	PackMove
)

func (m PackMode) String() string {
	switch m {
	case PackCopy:
		return "copy"
	case PackMove:
		return "move"
	}
	return fmt.Sprintf("PackMode(%d)", int(m))
}

// MarshalText writes the mode as "copy" or "move" (a pack's manifest).
func (m PackMode) MarshalText() ([]byte, error) {
	if m != PackCopy && m != PackMove {
		return nil, fmt.Errorf("unknown pack mode %d", int(m))
	}
	return []byte(m.String()), nil
}

// UnmarshalText reads "copy" or "move".
func (m *PackMode) UnmarshalText(b []byte) error {
	switch string(b) {
	case "copy":
		*m = PackCopy
	case "move":
		*m = PackMove
	default:
		return fmt.Errorf("unknown pack mode %q", b)
	}
	return nil
}

// ProjectPack is one project's registry.db rows, part by part, as
// ExportProject wrote them. It records the project it came from and its
// mode, so a move pack (which may hold token hashes) is never imported as a
// copy under another id. A part that changes its JSON shape puts its own
// version in it.
type ProjectPack struct {
	Project string                     `json:"project"`
	Mode    PackMode                   `json:"mode"`
	Parts   map[string]json.RawMessage `json:"parts"`
}

// PartExport is what a part's Export gets.
type PartExport struct {
	// Sub is the caller (an admin of Project, or authz.System): a part that
	// carries per-person rows filters them for it.
	Sub *authz.Subject
	// Tx is a read-only snapshot of registry.db that every part shares, so
	// the pack is one moment. A write through it fails.
	Tx      *sql.Tx
	Project string
	Mode    PackMode
}

// PartImport is what a part's Import gets.
type PartImport struct {
	// Sub is the caller (an admin of Project, or authz.System): a part that
	// writes grants or signers holds them to what the caller may do.
	Sub *authz.Subject
	// Tx is the one registry.db write transaction every part of the pack
	// shares (foreign keys deferred to its commit). Write only through it:
	// a write through the store's own handle waits for this transaction
	// and fails.
	Tx *sql.Tx
	// Project is the target's id; a part writes it in place of From, the
	// id the rows were exported under. In PackMove they are the same.
	Project, From string
	// Mode is what the pack says it is, and a pack is a file a person can
	// edit: in PackCopy a part ignores any credential rows (tokens, paired
	// devices) Data holds rather than trusting they are absent.
	Mode PackMode
	Data json.RawMessage
}

// ProjectPart carries one module's registry.db rows for one project.
type ProjectPart interface {
	// Name is the part's name in a pack: lower-case letters, digits and
	// dashes, unique on a daemon.
	Name() string
	// Tables are the registry.db tables whose rows for a project this part
	// carries or deliberately leaves out (zm's coverage test reads them).
	// Only the module that migrates a table lists it.
	Tables() []string
	// Export is the project's rows as the part's own JSON; nil when the
	// part has nothing for it.
	Export(ctx context.Context, in PartExport) (json.RawMessage, error)
	// Import writes what Export gave (perhaps on another machine, for
	// another project id) as in.Project's rows. An error from any part
	// leaves registry.db as it was.
	Import(ctx context.Context, in PartImport) error
}

// ProjectPartImported is a part that also acts once an import committed
// (publish an event, drop a cache). It cannot undo the import; an error is
// logged.
type ProjectPartImported interface {
	Imported(ctx context.Context, project string, mode PackMode) error
}

var partName = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)

// AddProjectPart registers p (a module's New, at wiring time). A part of a
// name already registered with the same tables does nothing (a module built
// twice on one daemon, as AddMigrations allows; the first stays). A bad
// name, a part with no tables or an empty table name, a name registered
// with other tables, or a table another part already lists panics: those
// are programming errors, and two owners of one table would carry its rows
// twice.
func (d *Deps) AddProjectPart(p ProjectPart) {
	if p == nil {
		panic("core: nil project part")
	}
	name := p.Name()
	if !partName.MatchString(name) {
		panic("core: project part name " + name + " is not [a-z0-9-]+")
	}
	tables := p.Tables()
	if len(tables) == 0 || slices.Contains(tables, "") || len(slices.Compact(slices.Sorted(slices.Values(tables)))) != len(tables) {
		panic("core: project part " + name + " lists no tables, an empty name or one twice")
	}
	d.hooks.mu.Lock()
	defer d.hooks.mu.Unlock()
	for _, q := range d.hooks.projectParts {
		if q.Name() == name {
			if slices.Equal(slices.Sorted(slices.Values(q.Tables())), slices.Sorted(slices.Values(tables))) {
				return
			}
			panic("core: project part " + name + " added twice, with other tables")
		}
		for _, t := range q.Tables() {
			if slices.Contains(tables, t) {
				panic("core: table " + t + " is in project parts " + q.Name() + " and " + name)
			}
		}
	}
	d.hooks.projectParts = append(d.hooks.projectParts, p)
}

// ProjectParts are the registered parts, by name.
func (d *Deps) ProjectParts() []ProjectPart {
	d.hooks.mu.Lock()
	ps := slices.Clone(d.hooks.projectParts)
	d.hooks.mu.Unlock()
	sort.Slice(ps, func(i, j int) bool { return ps[i].Name() < ps[j].Name() })
	return ps
}

// ExportProject is every registered part's rows for project (an id); a
// part with nothing for it is left out. sub must be an admin of the project
// (daemon callers pass authz.System). The parts read one snapshot of
// registry.db through a read-only connection of its own, which takes no
// write lock: writers go on while a pack is written.
func (d *Deps) ExportProject(ctx context.Context, sub *authz.Subject, project string, mode PackMode) (ProjectPack, error) {
	if err := d.packAllowed(sub, project, mode); err != nil {
		return ProjectPack{}, err
	}
	parts := d.ProjectParts()
	db, err := store.OpenFile(ctx, filepath.Join(d.Store.Home(), store.FileRegistry), 1, 5*time.Second, true)
	if err != nil {
		return ProjectPack{}, err
	}
	defer db.Close()
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return ProjectPack{}, err
	}
	defer tx.Rollback()
	pack := ProjectPack{Project: project, Mode: mode, Parts: map[string]json.RawMessage{}}
	for _, p := range parts {
		b, err := p.Export(ctx, PartExport{Sub: sub, Tx: tx, Project: project, Mode: mode})
		if err != nil {
			return ProjectPack{}, fmt.Errorf("project part %s: %w", p.Name(), err)
		}
		if b != nil {
			pack.Parts[p.Name()] = b
		}
	}
	return pack, nil
}

// ImportProject writes pack as project's rows, in the pack's mode, every
// part in one registry.db transaction (foreign keys checked at its commit):
// a failure leaves registry.db as it was. sub must be an admin of project,
// which must exist here (the caller creates it first). A move pack lands
// only under the id it was exported from. A part name this daemon has not
// registered is refused by name before anything is written (its rows would
// be lost); a registered part the pack does not name is not called. The
// transaction holds registry.db's write lock while the parts write: keep a
// part's import to its rows.
func (d *Deps) ImportProject(ctx context.Context, sub *authz.Subject, project string, pack ProjectPack) error {
	if err := d.packAllowed(sub, project, pack.Mode); err != nil {
		return err
	}
	if pack.Project == "" {
		return api.Errorf(api.CodeBadRequest, "the pack does not say which project it came from")
	}
	if pack.Mode == PackMove && pack.Project != project {
		return api.Errorf(api.CodeBadRequest, "a move pack lands only under the project id it came from (%s); export it as a copy to import it as another project", pack.Project)
	}
	registered := d.ProjectParts()
	var unknown []string
	for name := range pack.Parts {
		if !slices.ContainsFunc(registered, func(p ProjectPart) bool { return p.Name() == name }) {
			unknown = append(unknown, name)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return api.Errorf(api.CodeBadRequest, "the pack has parts this zm does not know: %s (update zm on this machine and import again)", strings.Join(unknown, ", "))
	}
	var done []ProjectPart
	err := store.Tx(ctx, d.Store.Registry(), func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `PRAGMA defer_foreign_keys = ON`); err != nil {
			return err
		}
		for _, p := range registered {
			data, ok := pack.Parts[p.Name()]
			if !ok {
				continue
			}
			in := PartImport{Sub: sub, Tx: tx, Project: project, From: pack.Project, Mode: pack.Mode, Data: data}
			if err := p.Import(ctx, in); err != nil {
				return fmt.Errorf("project part %s: %w", p.Name(), err)
			}
			done = append(done, p)
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, p := range done {
		if h, ok := p.(ProjectPartImported); ok {
			if err := h.Imported(ctx, project, pack.Mode); err != nil {
				d.logger().Warn("project import: a part's follow-up failed", "part", p.Name(), "project", project, "err", err)
			}
		}
	}
	return nil
}

func (d *Deps) packAllowed(sub *authz.Subject, project string, mode PackMode) error {
	if mode != PackCopy && mode != PackMove {
		return api.Errorf(api.CodeBadRequest, "unknown pack mode %d", int(mode))
	}
	if project == "" || project == api.ProjectNone {
		return api.Errorf(api.CodeBadRequest, "a pack is of one project, not the machine")
	}
	if d.Store == nil || d.Projects == nil {
		return api.Errorf(api.CodeUnavailable, "this daemon has no store")
	}
	if err := sub.Check(authz.Admin, authz.Object{Project: project}, "project", project); err != nil {
		return err
	}
	if ref, ok := d.Projects.Lookup(project); !ok || ref.ID != project {
		return api.NotFound("project", project)
	}
	return nil
}
