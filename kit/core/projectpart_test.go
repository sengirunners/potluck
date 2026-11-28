package core

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/store"
)

// rowsPart carries one test table's rows for a project: each row's value,
// in order. failImport makes Import fail after it wrote; write makes Export
// try to write (the snapshot must refuse).
type rowsPart struct {
	name, table string
	failImport  bool
	write       bool
	modes       []PackMode
	from        []string
	imported    []string
}

func (p *rowsPart) Name() string     { return p.name }
func (p *rowsPart) Tables() []string { return []string{p.table} }

func (p *rowsPart) Imported(_ context.Context, project string, _ PackMode) error {
	p.imported = append(p.imported, project)
	return nil
}

func (p *rowsPart) Export(ctx context.Context, in PartExport) (json.RawMessage, error) {
	tx, project := in.Tx, in.Project
	p.modes = append(p.modes, in.Mode)
	if p.write {
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+p.table+`(project, v) VALUES (?, 'sneaked')`, project); err != nil {
			return nil, err
		}
	}
	rows, err := tx.QueryContext(ctx, `SELECT v FROM `+p.table+` WHERE project = ? ORDER BY v`, project)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var vs []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			return nil, err
		}
		vs = append(vs, v)
	}
	if err := rows.Err(); err != nil || vs == nil {
		return nil, err
	}
	return json.Marshal(vs)
}

func (p *rowsPart) Import(ctx context.Context, in PartImport) error {
	tx, project := in.Tx, in.Project
	p.modes = append(p.modes, in.Mode)
	p.from = append(p.from, in.From)
	var vs []string
	if err := json.Unmarshal(in.Data, &vs); err != nil {
		return err
	}
	for _, v := range vs {
		if _, err := tx.ExecContext(ctx, `INSERT INTO `+p.table+`(project, v) VALUES (?, ?)`, project, v); err != nil {
			return err
		}
	}
	if p.failImport {
		return errors.New("part refused")
	}
	return nil
}

func partDeps(t *testing.T) (*Deps, *rowsPart, *rowsPart) {
	d, _, a, b := partDepsSecret(t)
	return d, a, b
}

// partDepsSecret is partDeps and the secret of victor's guest token in
// orchid's sprout area.
func partDepsSecret(t *testing.T) (*Deps, string, *rowsPart, *rowsPart) {
	t.Helper()
	d, secret := newDeps(t)
	d.AddMigrations(
		store.Migration{Kind: store.KindRegistry, Name: "parttest/0001_a", Script: `CREATE TABLE parttest_a (project TEXT NOT NULL, v TEXT NOT NULL);`},
		store.Migration{Kind: store.KindRegistry, Name: "parttest/0002_b", Script: `CREATE TABLE parttest_b (project TEXT NOT NULL, v TEXT NOT NULL);`},
	)
	if err := d.MigrationsErr(); err != nil {
		t.Fatal(err)
	}
	a, b := &rowsPart{name: "zeta", table: "parttest_a"}, &rowsPart{name: "alpha", table: "parttest_b"}
	d.AddProjectPart(a)
	d.AddProjectPart(b)
	return d, secret, a, b
}

func count(t *testing.T, d *Deps, table, project string) int {
	t.Helper()
	var n int
	if err := d.Store.Registry().QueryRow(`SELECT count(*) FROM `+table+` WHERE project = ?`, project).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func mustPanic(t *testing.T, want string, f func()) {
	t.Helper()
	defer func() {
		r := recover()
		if r == nil || !strings.Contains(r.(string), want) {
			t.Fatalf("panic %v, want one with %q", r, want)
		}
	}()
	f()
}

func TestProjectPartRegister(t *testing.T) {
	d, _, _ := partDeps(t)
	if ps := d.ProjectParts(); len(ps) != 2 || ps[0].Name() != "alpha" || ps[1].Name() != "zeta" {
		t.Fatalf("parts not by name: %v", ps)
	}
	d.AddProjectPart(&rowsPart{name: "zeta", table: "parttest_a"}) // a module built twice: the first stays
	if ps := d.ProjectParts(); len(ps) != 2 {
		t.Fatalf("a part built twice is registered twice: %v", ps)
	}
	mustPanic(t, "added twice, with other tables", func() { d.AddProjectPart(&rowsPart{name: "zeta", table: "other"}) })
	mustPanic(t, "parttest_a is in project parts zeta and beta", func() { d.AddProjectPart(&rowsPart{name: "beta", table: "parttest_a"}) })
	mustPanic(t, "is not [a-z0-9-]+", func() { d.AddProjectPart(&rowsPart{name: "../up", table: "x"}) })
	mustPanic(t, "lists no tables", func() { d.AddProjectPart(&rowsPart{name: "empty"}) })
	mustPanic(t, "or one twice", func() { d.AddProjectPart(twice{&rowsPart{}}) })
}

// One project's rows go out and come back under another id, every part in
// one transaction; the pack is read through a read-only snapshot.
func TestProjectPartRoundTrip(t *testing.T) {
	ctx := context.Background()
	d, a, b := partDeps(t)
	orchid, side := mustID(t, d, "orchid"), mustID(t, d, "side")
	reg := d.Store.Registry()
	for _, q := range []string{
		`INSERT INTO parttest_a VALUES ('` + orchid + `', 'a1'), ('` + orchid + `', 'a2'), ('` + side + `', 'not-mine')`,
		`INSERT INTO parttest_b VALUES ('` + side + `', 'b-side')`,
	} {
		if _, err := reg.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	sys := authz.System("mini")
	pack, err := d.ExportProject(ctx, sys, orchid, PackMove)
	if err != nil {
		t.Fatal(err)
	}
	if pack.Project != orchid || pack.Mode != PackMove || len(pack.Parts) != 1 || string(pack.Parts["zeta"]) != `["a1","a2"]` {
		t.Fatalf("pack: %s", pack)
	}
	if a.modes[0] != PackMove || b.modes[0] != PackMove {
		t.Fatalf("mode not passed: %v %v", a.modes, b.modes)
	}

	// A part cannot write through the export snapshot.
	a.write = true
	if _, err := d.ExportProject(ctx, sys, orchid, PackCopy); err == nil || !strings.Contains(err.Error(), "project part zeta") {
		t.Fatalf("a write through the snapshot: %v", err)
	}
	a.write = false
	if n := count(t, d, "parttest_a", orchid); n != 2 {
		t.Fatalf("export wrote: %d rows", n)
	}

	// A move pack lands only under its own id.
	if err := d.ImportProject(ctx, sys, side, pack); err == nil || !strings.Contains(err.Error(), "only under the project id it came from") {
		t.Fatalf("a move pack under another id: %v", err)
	}
	// The pack survives its JSON form.
	raw, err := json.Marshal(pack)
	if err != nil || !strings.Contains(string(raw), `"mode":"move"`) {
		t.Fatalf("pack JSON: %s %v", raw, err)
	}
	pack, err = d.ExportProject(ctx, sys, orchid, PackCopy)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ = json.Marshal(pack)
	pack = ProjectPack{}
	if err := json.Unmarshal(raw, &pack); err != nil || pack.Mode != PackCopy || pack.Project != orchid {
		t.Fatalf("pack from JSON: %+v %v", pack, err)
	}

	// Import under side's id; one part failing undoes the other's rows.
	b.failImport = true
	pack.Parts["alpha"] = json.RawMessage(`["b1"]`)
	if err := d.ImportProject(ctx, sys, side, pack); err == nil || !strings.Contains(err.Error(), "project part alpha") {
		t.Fatalf("failing part: %v", err)
	}
	if n := count(t, d, "parttest_a", side); n != 1 {
		t.Fatalf("a failed import left rows: %d", n)
	}
	b.failImport = false
	if err := d.ImportProject(ctx, sys, side, pack); err != nil {
		t.Fatal(err)
	}
	if len(a.imported) != 1 || a.imported[0] != side || a.from[len(a.from)-1] != orchid {
		t.Fatalf("follow-up %v, from %v", a.imported, a.from)
	}
	if count(t, d, "parttest_a", side) != 3 || count(t, d, "parttest_b", side) != 2 {
		t.Fatal("import did not write every part")
	}

	// A part this daemon lacks: refused by name, nothing written.
	err = d.ImportProject(ctx, sys, side, ProjectPack{Project: orchid, Parts: map[string]json.RawMessage{"zeta": json.RawMessage(`["x"]`), "ghost": nil}})
	var ae *api.Error
	if !errors.As(err, &ae) || ae.Code != api.CodeBadRequest || !strings.Contains(err.Error(), "ghost") {
		t.Fatalf("unknown part: %v", err)
	}
	if n := count(t, d, "parttest_a", side); n != 3 {
		t.Fatalf("a refused import wrote: %d", n)
	}
}

// Scope is structural: a guest cannot pack or unpack a project, and one it
// cannot see answers exactly like a missing one.
func TestProjectPartScope(t *testing.T) {
	ctx := context.Background()
	d, secret, _, _ := partDepsSecret(t)
	orchid, side := mustID(t, d, "orchid"), mustID(t, d, "side")
	guest := SubjectOf(authed(d, func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+secret) }))
	if guest == nil {
		t.Fatal("victor's token did not authenticate")
	}
	if _, err := d.ExportProject(ctx, guest, orchid, PackCopy); err == nil {
		t.Fatal("a guest exported a project")
	}
	var ae *api.Error
	if _, err := d.ExportProject(ctx, guest, side, PackCopy); !errors.As(err, &ae) || ae.Code != api.CodeNotFound {
		t.Fatalf("a hidden project: %v", err)
	}
	if err := d.ImportProject(ctx, guest, side, ProjectPack{Project: side, Mode: PackMove}); !errors.As(err, &ae) || ae.Code != api.CodeNotFound {
		t.Fatalf("import into a hidden project: %v", err)
	}
	if _, err := d.ExportProject(ctx, nil, orchid, PackCopy); err == nil {
		t.Fatal("no caller exported a project")
	}
	sys := authz.System("mini")
	if _, err := d.ExportProject(ctx, sys, orchid, PackMode(7)); err == nil {
		t.Fatal("an unknown mode")
	}
	// Never the machine's own rows, and only a project that exists here.
	for _, p := range []string{"", api.ProjectNone, "01NOTAPROJECT", "orchid"} {
		if _, err := d.ExportProject(ctx, sys, p, PackCopy); err == nil {
			t.Fatalf("exported %q", p)
		}
		if err := d.ImportProject(ctx, sys, p, ProjectPack{Project: orchid, Parts: map[string]json.RawMessage{}}); err == nil {
			t.Fatalf("imported into %q", p)
		}
	}
	if _, err := d.ExportProject(ctx, d.Projects.Local(""), api.ProjectNone, PackCopy); err == nil {
		t.Fatal("the machine owner exported the machine-level rows")
	}
	if err := d.ImportProject(ctx, sys, orchid, ProjectPack{Parts: map[string]json.RawMessage{}}); err == nil {
		t.Fatal("a pack that names no project")
	}
}

type twice struct{ *rowsPart }

func (twice) Name() string     { return "twice" }
func (twice) Tables() []string { return []string{"t1", "t1"} }
