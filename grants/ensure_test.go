package grants_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/grants"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/project"
	"github.com/sengirunners/potluck/kit/store"
)

// mintKind is a minted kind for these tests: any ceiling, kept as sent.
type mintKind struct{}

func (mintKind) Kind() string                                         { return computeapi.SecretKindGitHubToken }
func (mintKind) Ceiling(raw json.RawMessage) (json.RawMessage, error) { return raw, nil }
func (mintKind) Within(c, p json.RawMessage) error                    { return nil }

type ensureEnv struct {
	d    *core.Deps
	s    *grants.Service
	r    *core.Router
	proj string
}

func newEnsureEnv(t *testing.T) *ensureEnv {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	st, err := store.Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := &config.Config{Home: home, Human: "judy", Machine: "mini"}
	reg, err := project.Open(ctx, st, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reg.Create(ctx, reg.Local(""), api.NewProjectRequest{Slug: "acme"}); err != nil {
		t.Fatal(err)
	}
	if _, err := reg.AddArea(ctx, reg.Local(""), "acme", api.Area{Name: "team"}); err != nil {
		t.Fatal(err)
	}
	ref, _ := reg.Lookup("acme")
	d := &core.Deps{Config: cfg, Store: st, Projects: reg, Log: slog.New(slog.NewTextHandler(io.Discard, nil))}
	grants.ProvideIssuer(d, mintKind{})
	s := grants.New(d)
	if err := st.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	r := core.NewRouter()
	s.Routes(r)
	return &ensureEnv{d: d, s: s, r: r, proj: ref.ID}
}

// ctx is a call in acme as sub.
func (e *ensureEnv) ctx(sub *authz.Subject) context.Context {
	return core.WithResolveInput(core.WithSubject(context.Background(), sub), project.ResolveInput{Explicit: "acme", ExplicitFrom: project.RuleFlag})
}

func (e *ensureEnv) owner() *authz.Subject { return e.d.Projects.Local("") }

// someone holds rel on the whole project, and areaRel on team when set.
func (e *ensureEnv) someone(id string, rel, areaRel authz.Relation) *authz.Subject {
	tuples := []authz.Tuple{{Subject: id, Relation: rel, Object: authz.ProjectObject(e.proj)}}
	if areaRel != "" {
		tuples = append(tuples, authz.Tuple{Subject: id, Relation: areaRel, Object: authz.AreaObject(e.proj, "team")})
	}
	return &authz.Subject{Identity: api.Identity{ID: id, Name: id}, Address: "human:" + id, Scope: authz.FromTuples(tuples, nil)}
}

// post is POST /v0/secret_grants as sub: the status and the answer.
func (e *ensureEnv) post(t *testing.T, sub *authz.Subject, req computeapi.AddSecretGrantRequest) (int, computeapi.SecretGrant, string) {
	t.Helper()
	b, _ := json.Marshal(req)
	hr := httptest.NewRequest(http.MethodPost, "/v0/secret_grants", bytes.NewReader(b)).WithContext(e.ctx(sub))
	rec := httptest.NewRecorder()
	e.r.ServeHTTP(rec, hr)
	var g computeapi.SecretGrant
	_ = json.Unmarshal(rec.Body.Bytes(), &g)
	return rec.Code, g, rec.Body.String()
}

// rows is the table's rows (the defaults left out).
func (e *ensureEnv) rows(t *testing.T) []computeapi.SecretGrant {
	t.Helper()
	hr := httptest.NewRequest(http.MethodGet, "/v0/secret_grants", nil).WithContext(e.ctx(e.owner()))
	rec := httptest.NewRecorder()
	e.r.ServeHTTP(rec, hr)
	var l computeapi.SecretGrantList
	if err := json.Unmarshal(rec.Body.Bytes(), &l); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	var out []computeapi.SecretGrant
	for _, g := range l.Grants {
		if !g.Builtin {
			out = append(out, g)
		}
	}
	return out
}

func jobReq(mut func(*computeapi.AddSecretGrantRequest)) computeapi.AddSecretGrantRequest {
	r := computeapi.AddSecretGrantRequest{
		To:   computeapi.GrantTo{Job: &computeapi.GrantJob{Repo: "octo-org/app", Workflow: ".github/workflows/x.yml", Ref: "refs/heads/main", Events: []string{"push", "schedule"}}},
		Kind: computeapi.SecretKindGitHubToken, Name: "GH_TOKEN", Scopes: []string{computeapi.SecretScopeBox},
		Ceiling: json.RawMessage(`{"repos":["octo-org/app"],"permissions":{"contents":"write"}}`)}
	if mut != nil {
		mut(&r)
	}
	return r
}

// A job grant added again answers the same row, existing, and stores one
// row: events in another order, the ceiling's keys in another order, the
// repository in another case are the same grant.
func TestJobGrantEnsured(t *testing.T) {
	e := newEnsureEnv(t)
	if grants.From(e.d) != e.s {
		t.Fatal("From does not answer the module New made")
	}
	code, first, body := e.post(t, e.owner(), jobReq(nil))
	if code != http.StatusOK || first.ID == "" || first.Existing {
		t.Fatalf("first add: %d %s", code, body)
	}
	again := []computeapi.AddSecretGrantRequest{
		jobReq(nil),
		jobReq(func(r *computeapi.AddSecretGrantRequest) { r.To.Job.Events = []string{"schedule", "push", "push"} }),
		jobReq(func(r *computeapi.AddSecretGrantRequest) {
			r.Ceiling = json.RawMessage(`{ "permissions": {"contents":"write"}, "repos": ["octo-org/app"] }`)
		}),
		jobReq(func(r *computeapi.AddSecretGrantRequest) { r.To.Job.Repo = "Octo-Org/App" }),
	}
	for i, req := range again {
		code, g, body := e.post(t, e.owner(), req)
		if code != http.StatusOK || g.ID != first.ID || !g.Existing {
			t.Fatalf("repeat %d: %d %s, want %s existing", i, code, body, first.ID)
		}
	}
	if rows := e.rows(t); len(rows) != 1 || rows[0].ID != first.ID || rows[0].Existing {
		t.Fatalf("rows after repeats: %+v", rows)
	}
	// Add and Plan, as another module calls them.
	g, existing, err := e.s.Add(e.ctx(e.owner()), e.owner(), jobReq(nil))
	if err != nil || !existing || g.ID != first.ID {
		t.Fatalf("Add: %+v %v %v", g, existing, err)
	}
	if what, g, err := e.s.Plan(e.ctx(e.owner()), e.owner(), jobReq(nil)); err != nil || what != grants.PlanAlready || g.ID != first.ID {
		t.Fatalf("Plan of the same: %q %+v %v", what, g, err)
	}
	other := jobReq(func(r *computeapi.AddSecretGrantRequest) { r.To.Job.Workflow = ".github/workflows/y.yml" })
	if what, g, err := e.s.Plan(e.ctx(e.owner()), e.owner(), other); err != nil || what != grants.PlanWouldAdd || g.ID != "" {
		t.Fatalf("Plan of another job: %q %+v %v", what, g, err)
	}
	if rows := e.rows(t); len(rows) != 1 {
		t.Fatalf("Plan wrote: %d rows", len(rows))
	}
	// Another job, area, name or ref is another grant.
	for i, req := range []computeapi.AddSecretGrantRequest{
		other,
		jobReq(func(r *computeapi.AddSecretGrantRequest) { r.To.Job.Ref = "refs/heads/release" }),
		jobReq(func(r *computeapi.AddSecretGrantRequest) { r.Name = "GH_TOKEN_TWO" }),
		jobReq(func(r *computeapi.AddSecretGrantRequest) { r.Area = "team" }),
	} {
		if code, g, body := e.post(t, e.owner(), req); code != http.StatusOK || g.Existing || g.ID == first.ID {
			t.Fatalf("another grant %d: %d %s", i, code, body)
		}
	}
	if rows := e.rows(t); len(rows) != 5 {
		t.Fatalf("%d rows, want 5", len(rows))
	}
}

// A job grant of the same job, kind and name that differs is refused,
// naming the row there and what differs; Plan refuses it the same way.
func TestJobGrantDifferingRefused(t *testing.T) {
	e := newEnsureEnv(t)
	_, first, _ := e.post(t, e.owner(), jobReq(nil))
	for want, req := range map[string]computeapi.AddSecretGrantRequest{
		"events":  jobReq(func(r *computeapi.AddSecretGrantRequest) { r.To.Job.Events = []string{"push"} }),
		"ceiling": jobReq(func(r *computeapi.AddSecretGrantRequest) { r.Ceiling = json.RawMessage(`{"repos":["octo-org/app"]}`) }),
		"scopes":  jobReq(func(r *computeapi.AddSecretGrantRequest) { r.Scopes = []string{"exec"} }),
		"targets": jobReq(func(r *computeapi.AddSecretGrantRequest) { r.Targets = []string{"box"} }),
	} {
		code, _, body := e.post(t, e.owner(), req)
		if code != http.StatusConflict || !strings.Contains(body, first.ID) || !strings.Contains(body, want) || strings.Contains(body, "GH_TOKEN") {
			t.Errorf("%s differs: %d %s, want a conflict naming %s and %s (and no secret name)", want, code, body, first.ID, want)
		}
		if _, _, err := e.s.Plan(e.ctx(e.owner()), e.owner(), req); code0(err) != api.CodeConflict || !strings.Contains(err.Error(), first.ID) {
			t.Errorf("Plan, %s differs: %v", want, err)
		}
	}
	if rows := e.rows(t); len(rows) != 1 {
		t.Fatalf("%d rows after refusals, want 1", len(rows))
	}
}

func code0(err error) string { return code(err) }

// A grant to an identity or a role is added every time, as before.
func TestNonJobGrantsUnchanged(t *testing.T) {
	e := newEnsureEnv(t)
	req := computeapi.AddSecretGrantRequest{To: computeapi.GrantTo{Role: "member"}, Kind: computeapi.SecretKindValue, Name: "API_KEY"}
	_, a, _ := e.post(t, e.owner(), req)
	code, b, body := e.post(t, e.owner(), req)
	if code != http.StatusOK || b.ID == a.ID || b.Existing || a.Existing {
		t.Fatalf("second role grant: %d %s", code, body)
	}
	if rows := e.rows(t); len(rows) != 2 {
		t.Fatalf("%d rows, want 2", len(rows))
	}
	if what, _, err := e.s.Plan(e.ctx(e.owner()), e.owner(), req); err != nil || what != grants.PlanWouldAdd {
		t.Fatalf("Plan of a role grant: %q %v", what, err)
	}
}

// Only an admin of the grant's area adds a job grant, through the route,
// Add or Plan; a repeat answers no one else the existing row either.
func TestJobGrantAdminOnly(t *testing.T) {
	e := newEnsureEnv(t)
	_, first, _ := e.post(t, e.owner(), jobReq(nil))
	ana := e.someone("ANA", authz.Member, "")
	if code, _, body := e.post(t, ana, jobReq(nil)); code != http.StatusForbidden {
		t.Fatalf("a member repeats a pool-wide job grant: %d %s", code, body)
	}
	if _, _, err := e.s.Add(e.ctx(ana), ana, jobReq(nil)); code0(err) != api.CodeForbidden {
		t.Fatalf("Add as a member: %v", err)
	}
	if _, _, err := e.s.Plan(e.ctx(ana), ana, jobReq(nil)); code0(err) != api.CodeForbidden {
		t.Fatalf("Plan as a member: %v", err)
	}
	// An area's owner adds and ensures in that area only.
	tom := e.someone("TOM", authz.Member, authz.Owner)
	inTeam := jobReq(func(r *computeapi.AddSecretGrantRequest) { r.Area = "team" })
	code, g, body := e.post(t, tom, inTeam)
	if code != http.StatusOK || g.Existing || g.ID == first.ID {
		t.Fatalf("an area owner adds in the area: %d %s", code, body)
	}
	if code, g2, body := e.post(t, tom, inTeam); code != http.StatusOK || !g2.Existing || g2.ID != g.ID {
		t.Fatalf("an area owner repeats it: %d %s", code, body)
	}
	if code, _, body := e.post(t, tom, jobReq(nil)); code != http.StatusForbidden {
		t.Fatalf("an area owner repeats a pool-wide grant: %d %s", code, body)
	}
}

// putRow stores a row as it is, as an older build or a damaged table might
// hold it.
func (e *ensureEnv) putRow(t *testing.T, id, to, ceiling string) {
	t.Helper()
	db, err := e.d.Store.Project(e.d.System().Scope, authz.Write, e.proj)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(), `INSERT INTO secret_grants (id, area, to_json, kind, name, ceiling, host_class, scopes, targets, created_by, created)
  VALUES (?, '', ?, 'github-token', 'GH_TOKEN', ?, 'trusted', 'box', '[]', 'judy', ?)`, id, to, ceiling, "2026-01-01T00:00:00.000000000Z"+id); err != nil {
		t.Fatal(err)
	}
}

const sameJobTo = `{"job":{"repo":"octo-org/app","workflow":".github/workflows/x.yml","ref":"refs/heads/main","events":["push","schedule"]}}`

// Two rows of the same job, one as asked and one wider: the add is a
// conflict naming the wider one, not "already" on the one that matches,
// whichever is older.
func TestJobGrantDuplicateRowsConflict(t *testing.T) {
	for _, order := range [][2]string{{"A", "B"}, {"B", "A"}} {
		e := newEnsureEnv(t)
		exact, wide := order[0], order[1]
		e.putRow(t, exact, sameJobTo, `{"repos":["octo-org/app"],"permissions":{"contents":"write"}}`)
		e.putRow(t, wide, sameJobTo, `{"repos":["octo-org/app"],"permissions":{"contents":"write","actions":"write"}}`)
		code, _, body := e.post(t, e.owner(), jobReq(nil))
		if code != http.StatusConflict || !strings.Contains(body, "grant "+wide+" ") || !strings.Contains(body, "ceiling") {
			t.Errorf("rows %v: %d %s, want a conflict naming %s", order, code, body, wide)
		}
		if what, _, err := e.s.Plan(e.ctx(e.owner()), e.owner(), jobReq(nil)); code0(err) != api.CodeConflict {
			t.Errorf("Plan, rows %v: %q %v", order, what, err)
		}
	}
}

// A stored row naming a job and a role (or an identity) is corrupt: it is
// never answered as already.
func TestJobGrantMixedRowIsCorrupt(t *testing.T) {
	for _, extra := range []string{`"role":"member",`, `"identity_id":"ANA",`, `"identity":"ana",`} {
		e := newEnsureEnv(t)
		e.putRow(t, "M", `{`+extra+sameJobTo[1:], `{"repos":["octo-org/app"],"permissions":{"contents":"write"}}`)
		if code, _, body := e.post(t, e.owner(), jobReq(nil)); code != http.StatusConflict || !strings.Contains(body, "corrupt") {
			t.Errorf("%s: %d %s, want a conflict: the row is corrupt", extra, code, body)
		}
	}
}

// Ceilings compare as JSON written: a duplicate key, or numbers equal only
// as floats, are not the same ceiling.
func TestJobGrantCeilingStrictJSON(t *testing.T) {
	for _, c := range []struct{ stored, asked string }{
		{`{"repos":["octo-org/app"],"permissions":{"contents":"write"}}`, `{"repos":["octo-org/app"],"permissions":{"contents":"admin","contents":"write"}}`},
		{`{"repos":["octo-org/app"],"permissions":{"contents":"admin","contents":"write"}}`, `{"repos":["octo-org/app"],"permissions":{"contents":"write"}}`},
		{`{"n":9007199254740993}`, `{"n":9007199254740992}`},
	} {
		e := newEnsureEnv(t)
		e.putRow(t, "S", sameJobTo, c.stored)
		req := jobReq(func(r *computeapi.AddSecretGrantRequest) { r.Ceiling = json.RawMessage(c.asked) })
		if code, _, body := e.post(t, e.owner(), req); code != http.StatusConflict || !strings.Contains(body, "ceiling") {
			t.Errorf("stored %s, asked %s: %d %s, want a conflict on the ceiling", c.stored, c.asked, code, body)
		}
	}
	e := newEnsureEnv(t)
	e.putRow(t, "S", sameJobTo, `{"n":9007199254740993,"repos":["octo-org/app"]}`)
	req := jobReq(func(r *computeapi.AddSecretGrantRequest) {
		r.Ceiling = json.RawMessage(`{"repos":["octo-org/app"], "n":9007199254740993}`)
	})
	if code, g, body := e.post(t, e.owner(), req); code != http.StatusOK || !g.Existing || g.ID != "S" {
		t.Errorf("the same ceiling, keys reordered: %d %s", code, body)
	}
}

// A job grant whose ref is not known yet is planned against the rows of the
// same job on every ref: one as asked is there; one that differs, perhaps
// another branch's, is answered by its ref and is no refusal (Add on the
// ref, once known, judges the row there). It names no ref, and only a plan
// does without one.
func TestJobGrantPlanAnyRef(t *testing.T) {
	e := newEnsureEnv(t)
	_, first, _ := e.post(t, e.owner(), jobReq(func(r *computeapi.AddSecretGrantRequest) { r.To.Job.Ref = "refs/heads/trunk" }))
	noRef := func(f func(*computeapi.AddSecretGrantRequest)) computeapi.AddSecretGrantRequest {
		return jobReq(func(r *computeapi.AddSecretGrantRequest) {
			r.To.Job.Ref = ""
			if f != nil {
				f(r)
			}
		})
	}
	if what, g, differ, err := e.s.PlanAnyRef(e.ctx(e.owner()), e.owner(), noRef(nil), nil); err != nil || what != grants.PlanAlready || g.ID != first.ID || len(differ) != 0 {
		t.Fatalf("the same job on trunk: %q %+v %+v %v, want already", what, g, differ, err)
	}
	wider := noRef(func(r *computeapi.AddSecretGrantRequest) { r.Ceiling = json.RawMessage(`{"repos":["octo-org/app"]}`) })
	what, _, differ, err := e.s.PlanAnyRef(e.ctx(e.owner()), e.owner(), wider, nil)
	if err != nil || what != grants.PlanWouldAdd || len(differ) != 1 || differ[0].Grant.ID != first.ID ||
		differ[0].Grant.To.Job.Ref != "refs/heads/trunk" || !strings.Contains(strings.Join(differ[0].Why, "; "), "ceiling") {
		t.Fatalf("the same job with another ceiling: %q %+v %v, want would add, the row on trunk differing in its ceiling", what, differ, err)
	}
	onTrunk := jobReq(func(r *computeapi.AddSecretGrantRequest) {
		r.To.Job.Ref = "refs/heads/trunk"
		r.Ceiling = wider.Ceiling
	})
	if _, _, err := e.s.Plan(e.ctx(e.owner()), e.owner(), onTrunk); code0(err) != api.CodeConflict || !strings.Contains(err.Error(), first.ID) {
		t.Fatalf("the same on trunk itself: %v, want a conflict naming %s", err, first.ID)
	}
	other := noRef(func(r *computeapi.AddSecretGrantRequest) { r.To.Job.Workflow = ".github/workflows/y.yml" })
	if what, _, differ, err := e.s.PlanAnyRef(e.ctx(e.owner()), e.owner(), other, nil); err != nil || what != grants.PlanWouldAdd || len(differ) != 0 {
		t.Fatalf("another job: %q %+v %v, want would add", what, differ, err)
	}
	if _, _, _, err := e.s.PlanAnyRef(e.ctx(e.owner()), e.owner(), jobReq(nil), nil); code0(err) != api.CodeBadRequest {
		t.Fatalf("a request naming a ref: %v, want bad_request", err)
	}
	if _, _, err := e.s.Plan(e.ctx(e.owner()), e.owner(), noRef(nil)); code0(err) != api.CodeBadRequest {
		t.Fatalf("Plan with no ref: %v, want bad_request", err)
	}
	if _, _, err := e.s.Add(e.ctx(e.owner()), e.owner(), noRef(nil)); code0(err) != api.CodeBadRequest {
		t.Fatalf("Add with no ref: %v, want bad_request", err)
	}
	if rows := e.rows(t); len(rows) != 1 {
		t.Fatalf("%d rows, want 1", len(rows))
	}
}
