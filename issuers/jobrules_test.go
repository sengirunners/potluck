package issuers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/core"
)

// The potluck issuer's job rules, edited live (docs/daemon.md "Job rules,
// edited live"): through JobRuleEditor and its routes, with no restart.

// editorEnv is a jobProjectEnv whose config is on disk in the daemon's
// home, with the editor over its issuer.
type editorEnv struct {
	*jobProjectEnv
	ed    *JobRuleEditor
	woken int
	mu    sync.Mutex
}

func newEditorEnv(t *testing.T, pool string, rules ...config.SecretsCeiling) *editorEnv {
	t.Helper()
	j := newJobProjectEnv(t, rules...)
	j.cfg.Runners.Pool.Project = pool
	if err := (&config.Config{Home: j.d.Config.Home, File: j.cfg}).Save(); err != nil {
		t.Fatal(err)
	}
	e := &editorEnv{jobProjectEnv: j}
	e.ed = newJobRuleEditor(j.d.Config.Home, j.iss, func() { e.mu.Lock(); e.woken++; e.mu.Unlock() })
	if e.ed == nil {
		t.Fatal("no editor for a potluck issuer")
	}
	return e
}

func (e *editorEnv) file() []byte {
	e.t.Helper()
	b, err := os.ReadFile(filepath.Join(e.d.Config.Home, config.FileConfig))
	if err != nil {
		e.t.Fatal(err)
	}
	return b
}

func (e *editorEnv) owner() *authz.Subject { return e.d.Projects.Local("") }

// localAs is a socket caller whose scope is name's grants (a session
// capped to them, say).
func (e *editorEnv) localAs(name string) *authz.Subject {
	e.t.Helper()
	ctx := context.Background()
	id, err := e.d.Projects.Identity(ctx, name)
	if err != nil {
		e.t.Fatal(err)
	}
	tuples, err := e.d.Projects.Tuples(ctx, id.ID)
	if err != nil {
		e.t.Fatal(err)
	}
	return &authz.Subject{Identity: id, Address: "human:" + name, Via: authz.ViaLocal, Scope: authz.FromTuples(tuples, nil)}
}

func landerJobRule() JobRule {
	return JobRule{Project: "oncall", Role: "member", Repo: "acme/app", Workflows: []string{landerWorkflow}, Events: []string{"push"}}
}

func (e *editorEnv) events(typ string) []computeapi.SecretCeilingEvent {
	e.bus.mu.Lock()
	defer e.bus.mu.Unlock()
	var out []computeapi.SecretCeilingEvent
	for _, in := range e.bus.ins {
		if in.Type == typ {
			out = append(out, in.Data.(computeapi.SecretCeilingEvent))
		}
	}
	return out
}

// A job rule added through the editor lets a job mint at once, with no
// restart; it is in config.json, announced, and adding it again answers
// already.
func TestJobRuleAddedServesWithoutRestart(t *testing.T) {
	ctx := context.Background()
	e := newEditorEnv(t, "")
	req := e.req(trustedBox)
	if _, err := e.issue(req); codeOf(err) != api.CodeForbidden {
		t.Fatalf("issued with no rule: %v", err)
	}
	if st, err := e.ed.Plan(landerJobRule()); err != nil || st != JobRuleWouldAdd {
		t.Fatalf("plan: %q %v, want would add", st, err)
	}
	if st, err := e.ed.Ensure(ctx, e.owner(), landerJobRule()); err != nil || st != JobRuleAdded {
		t.Fatalf("ensure: %q %v, want added", st, err)
	}
	e.mustIssue(req)
	sub, err := boxAuth(e.d.Projects, e.bx.get(req.Box, "POTLUCK_TOKEN"))
	if err != nil || sub.Cap == nil || sub.Cap.Project != e.oncall {
		t.Fatalf("the token acts with cap %+v (%v), want oncall", sub, err)
	}
	saved, err := config.LoadFrom(e.d.Config.Home)
	if err != nil {
		t.Fatal(err)
	}
	if c := saved.File.Secrets.Issuers["gh"].Ceiling; len(c) != 1 || c[0].Repo != "acme/app" || c[0].Project != "oncall" {
		t.Fatalf("config.json ceiling %+v", c)
	}
	if evs := e.events(computeapi.EventSecretCeilingAdded); len(evs) != 1 || evs[0].Issuer != "gh" || evs[0].Rule.Repo != "acme/app" || evs[0].By == "" {
		t.Fatalf("secret_ceiling.added events %+v", evs)
	}
	before := e.file()
	for _, f := range []func() (string, error){
		func() (string, error) { return e.ed.Plan(landerJobRule()) },
		func() (string, error) { return e.ed.Ensure(ctx, e.owner(), landerJobRule()) },
		func() (string, error) { // the same rule, by the project's ULID and in another order
			r := landerJobRule()
			r.Project, r.Workflows = e.oncall, []string{landerWorkflow, landerWorkflow}
			return e.ed.Ensure(ctx, e.owner(), r)
		},
	} {
		if st, err := f(); err != nil || st != JobRuleAlready {
			t.Fatalf("again: %q %v, want already", st, err)
		}
	}
	if !bytes.Equal(before, e.file()) {
		t.Fatal("an already answer rewrote config.json")
	}
	if got := e.ed.Rules(); len(got) != 1 || got[0].Repo != "acme/app" {
		t.Fatalf("rules served %+v", got)
	}
}

// Every refusal leaves config.json and the rules served as they were.
func TestJobRuleRefusalsChangeNothing(t *testing.T) {
	existing := config.SecretsCeiling{Project: "oncall", Area: "ops", Role: "guest", Repo: "acme/app", Workflows: []string{landerWorkflow}, Events: []string{"push"}}
	with := func(f func(*JobRule)) JobRule { r := landerJobRule(); f(&r); return r }
	other := ".github/workflows/other.yml"
	cases := []struct {
		name  string
		pool  string
		rules []config.SecretsCeiling
		sub   func(*editorEnv) *authz.Subject
		rule  JobRule
		code  string
		want  string
		// inTheWay: RuleInTheWay tells this refusal from the others.
		inTheWay bool
	}{
		{name: "owner role", rule: with(func(r *JobRule) { r.Role = "owner" }), code: api.CodeBadRequest, want: "never minted for a box"},
		{name: "admin role", rule: with(func(r *JobRule) { r.Role = "admin" }), code: api.CodeBadRequest, want: "guest or member"},
		{name: "no repo", rule: with(func(r *JobRule) { r.Repo = "" }), code: api.CodeBadRequest, want: "repo and at least one workflow"},
		{name: "no workflows", rule: with(func(r *JobRule) { r.Workflows = nil }), code: api.CodeBadRequest, want: "repo and at least one workflow"},
		{name: "a bad workflow", rule: with(func(r *JobRule) { r.Workflows = []string{"ci.yml"} }), code: api.CodeBadRequest, want: "a file under .github/workflows/"},
		{name: "a bad repo", rule: with(func(r *JobRule) { r.Repo = "acme" }), code: api.CodeBadRequest, want: "owner/name"},
		{name: "an event never served", rule: with(func(r *JobRule) { r.Events = []string{"pull_request"} }), code: api.CodeBadRequest, want: "event pull_request"},
		{name: "no such project", rule: with(func(r *JobRule) { r.Project = "ghost" }), code: api.CodeNotFound, want: "no project"},
		{name: "an area not of the project", rule: with(func(r *JobRule) { r.Area = "nope" }), code: api.CodeBadRequest, want: "not an area of project oncall"},
		{name: "as does not hold the role", rule: with(func(r *JobRule) { r.Project = "orchid" }), code: api.CodeConflict, want: "lander does not hold member on project orchid"},
		{name: "not the project's owner", sub: func(e *editorEnv) *authz.Subject {
			if _, err := e.d.Projects.Grant(context.Background(), e.owner(), api.GrantRequest{Identity: "eve", Role: "member", Project: "oncall"}); err != nil {
				e.t.Fatal(err)
			}
			return e.localAs("eve")
		}, rule: landerJobRule(), code: api.CodeForbidden, want: "its owner's to edit"},
		{name: "a token caller", sub: func(e *editorEnv) *authz.Subject {
			s := e.owner()
			s.Via = authz.ViaToken
			return s
		}, rule: landerJobRule(), code: api.CodeForbidden, want: "on its socket"},
		{name: "a remote caller", sub: func(e *editorEnv) *authz.Subject {
			s := e.owner()
			s.Remote = true
			return s
		}, rule: landerJobRule(), code: api.CodeForbidden, want: "on its socket"},
		{name: "another rule for the workflow", rules: []config.SecretsCeiling{existing}, rule: landerJobRule(), code: api.CodeConflict,
			want: "ceiling[0] of issuer gh (project oncall area ops, role guest, workflows " + landerWorkflow + ", events push) already names " + landerWorkflow + " for acme/app", inTheWay: true},
		{name: "two projects for one job", pool: "orchid", rules: []config.SecretsCeiling{{Project: "orchid", Role: "member"}},
			rule: landerJobRule(), code: api.CodeConflict, want: "also served by ceiling[0] of issuer gh (project orchid)", inTheWay: true},
		{name: "a rule naming one of its workflows in another area", rules: []config.SecretsCeiling{{Project: "oncall", Area: "ops", Role: "member", Repo: "acme/app", Workflows: []string{other}}},
			rule: with(func(r *JobRule) { r.Workflows = []string{other, landerWorkflow} }), code: api.CodeConflict, want: "already names " + other, inTheWay: true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			e := newEditorEnv(t, c.pool, c.rules...)
			sub := e.owner()
			if c.sub != nil {
				sub = c.sub(e)
			}
			before, rules := e.file(), e.ed.Rules()
			st, err := e.ed.Ensure(context.Background(), sub, c.rule)
			if err == nil || codeOf(err) != c.code || !strings.Contains(err.Error(), c.want) {
				t.Fatalf("ensure: %q %v, want %s naming %q", st, err, c.code, c.want)
			}
			if RuleInTheWay(err) != c.inTheWay {
				t.Errorf("ensure: RuleInTheWay %v, want %v", !c.inTheWay, c.inTheWay)
			}
			if c.sub == nil {
				if _, perr := e.ed.Plan(c.rule); codeOf(perr) != c.code || RuleInTheWay(perr) != c.inTheWay {
					t.Errorf("plan: %v (in the way %v), want %s (in the way %v)", perr, RuleInTheWay(perr), c.code, c.inTheWay)
				}
			}
			if !bytes.Equal(before, e.file()) {
				t.Error("config.json changed")
			}
			if got := e.ed.Rules(); len(got) != len(rules) {
				t.Errorf("rules served %+v, want %+v", got, rules)
			}
			if len(e.events(computeapi.EventSecretCeilingAdded)) != 0 {
				t.Error("an added event for a refusal")
			}
		})
	}
}

// Rules that never serve the same job's token are no conflict: a rule of
// another project naming no repo (it serves nothing), and a rule of the same
// repo naming other workflows.
func TestJobRuleNoFalseConflicts(t *testing.T) {
	for name, r := range map[string]config.SecretsCeiling{
		"a repo-less rule": {Project: "oncall", Role: "member", Workflows: []string{landerWorkflow}, Events: []string{"push"}},
		"other workflows":  {Project: "oncall", Area: "ops", Role: "member", Repo: "acme/app", Workflows: []string{".github/workflows/other.yml"}},
		"a person's rule":  {Project: "oncall", Area: "ops", Role: "member"},
	} {
		e := newEditorEnv(t, "orchid", r)
		if st, err := e.ed.Plan(landerJobRule()); err != nil || st != JobRuleWouldAdd {
			t.Errorf("%s: plan %q %v, want would add", name, st, err)
		}
	}
}

// A rule removed ends the token it served at once (the next tick asks its
// check again); removing it again answers absent.
func TestJobRuleRemovedRevokesAtRenewal(t *testing.T) {
	ctx := context.Background()
	e := newEditorEnv(t, "", oncallRule(""))
	req := e.req(trustedBox)
	e.mustIssue(req)
	secret := e.bx.get(req.Box, "POTLUCK_TOKEN")
	if !e.works(secret) {
		t.Fatal("the token does not work")
	}
	if st, err := e.ed.Remove(ctx, e.localAs("lander"), "acme/app", []string{landerWorkflow}); codeOf(err) != api.CodeForbidden {
		t.Fatalf("a member removed it: %q %v", st, err)
	}
	if st, err := e.ed.Remove(ctx, e.owner(), "acme/app", []string{landerWorkflow}); err != nil || st != JobRuleRemoved {
		t.Fatalf("remove: %q %v", st, err)
	}
	if e.woken == 0 {
		t.Error("the issuers' loop was not woken")
	}
	if len(e.ed.Rules()) != 0 {
		t.Fatalf("still served: %+v", e.ed.Rules())
	}
	if evs := e.events(computeapi.EventSecretCeilingRemoved); len(evs) != 1 || evs[0].Rule.Repo != "acme/app" {
		t.Fatalf("secret_ceiling.removed events %+v", evs)
	}
	e.iss.Tick(ctx)
	if e.works(secret) {
		t.Fatal("the token works after its rule was removed and the issuer ticked")
	}
	if st, err := e.ed.Remove(ctx, e.owner(), "acme/app", []string{landerWorkflow}); err != nil || st != JobRuleAbsent {
		t.Fatalf("remove again: %q %v", st, err)
	}
	if _, err := e.issue(req); codeOf(err) != api.CodeForbidden {
		t.Fatalf("issued after removal: %v", err)
	}
}

// Removing one workflow of a rule keeps the rest of it.
func TestJobRuleRemoveNarrows(t *testing.T) {
	r := oncallRule("")
	r.Workflows = append(r.Workflows, ".github/workflows/other.yml")
	e := newEditorEnv(t, "", r, config.SecretsCeiling{Project: "orchid", Role: "member"})
	if st, err := e.ed.Remove(context.Background(), e.owner(), "ACME/app", []string{".github/workflows/other.yml"}); err != nil || st != JobRuleRemoved {
		t.Fatalf("remove: %q %v", st, err)
	}
	got := e.ed.Rules()
	if len(got) != 1 || len(got[0].Workflows) != 1 || got[0].Workflows[0] != landerWorkflow {
		t.Fatalf("rules %+v", got)
	}
	saved, _ := config.LoadFrom(e.d.Config.Home)
	if c := saved.File.Secrets.Issuers["gh"].Ceiling; len(c) != 2 || c[1].Project != "orchid" {
		t.Fatalf("the rule without workflows was touched: %+v", c)
	}
}

// A hand edit of what the editor never changes (as) is not served by an
// edit: the edit is refused until a restart.
func TestJobRuleRefusedAfterHandEdit(t *testing.T) {
	e := newEditorEnv(t, "")
	if _, err := config.Update(e.d.Config.Home, func(f *config.File) error {
		is := f.Secrets.Issuers["gh"]
		is.As = "ci"
		f.Secrets.Issuers["gh"] = is
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ed.Ensure(context.Background(), e.owner(), landerJobRule()); codeOf(err) != api.CodeConflict || !strings.Contains(err.Error(), "restart the daemon") {
		t.Fatalf("ensure after a hand edit of as: %v", err)
	}
	if e.ed.b.rules().As != "lander" {
		t.Fatal("the hand edit is served")
	}
}

// Ensure and Remove racing mints: each check sees one whole spec (-race).
func TestJobRuleConcurrentEnsureAndMint(t *testing.T) {
	ctx := context.Background()
	e := newEditorEnv(t, "", oncallRule(""))
	other := JobRule{Project: "oncall", Role: "member", Repo: "acme/app", Workflows: []string{".github/workflows/other.yml"}, Events: []string{"push"}}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for range 10 {
			req := e.req(trustedBox)
			if _, err := e.iss.Issue(ctx, req); err != nil {
				t.Errorf("issue: %v", err)
				return
			}
			e.iss.End(ctx, req.Box, EndReleased)
		}
	}()
	go func() {
		defer wg.Done()
		for range 10 {
			if _, err := e.ed.Ensure(ctx, e.owner(), other); err != nil {
				t.Errorf("ensure: %v", err)
				return
			}
			if _, err := e.ed.Remove(ctx, e.owner(), "acme/app", other.Workflows); err != nil {
				t.Errorf("remove: %v", err)
				return
			}
		}
	}()
	wg.Wait()
}

// The routes: local only; GET lists, POST adds (or plans with dry_run),
// DELETE removes.
func TestJobRuleRoutes(t *testing.T) {
	e := newEditorEnv(t, "")
	r := core.NewRouter()
	jobRuleRoutes(e.d, r)
	call := func(sub *authz.Subject, method string, body any) *httptest.ResponseRecorder {
		b, _ := json.Marshal(body)
		req := httptest.NewRequest(method, routeJobRules, bytes.NewReader(b))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req.WithContext(core.WithSubject(req.Context(), sub)))
		return rec
	}
	if rec := call(e.owner(), http.MethodGet, nil); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("with no editor: %d %s", rec.Code, rec.Body)
	}
	e.d.Provide(jobRulesService, e.ed)
	tok := e.owner()
	tok.Via, tok.Remote = authz.ViaToken, true
	if rec := call(tok, http.MethodPost, computeapi.AddSecretJobRuleRequest{Rule: landerJobRule()}); rec.Code != http.StatusForbidden {
		t.Fatalf("a remote token caller: %d %s", rec.Code, rec.Body)
	}
	var ans computeapi.SecretJobRuleAnswer
	rec := call(e.owner(), http.MethodPost, computeapi.AddSecretJobRuleRequest{Rule: landerJobRule(), DryRun: true})
	if json.Unmarshal(rec.Body.Bytes(), &ans); rec.Code != http.StatusOK || ans.State != JobRuleWouldAdd || len(e.ed.Rules()) != 0 {
		t.Fatalf("dry run: %d %s", rec.Code, rec.Body)
	}
	rec = call(e.owner(), http.MethodPost, computeapi.AddSecretJobRuleRequest{Rule: landerJobRule()})
	if json.Unmarshal(rec.Body.Bytes(), &ans); rec.Code != http.StatusOK || ans.State != JobRuleAdded || ans.Rule == nil || ans.Rule.Repo != "acme/app" {
		t.Fatalf("add: %d %s", rec.Code, rec.Body)
	}
	var list computeapi.SecretJobRules
	rec = call(e.owner(), http.MethodGet, nil)
	if json.Unmarshal(rec.Body.Bytes(), &list); rec.Code != http.StatusOK || list.Issuer != "gh" || len(list.Rules) != 1 {
		t.Fatalf("list: %d %s", rec.Code, rec.Body)
	}
	rec = call(e.owner(), http.MethodDelete, computeapi.RemoveSecretJobRuleRequest{Repo: "acme/app", Workflows: []string{landerWorkflow}})
	if json.Unmarshal(rec.Body.Bytes(), &ans); rec.Code != http.StatusOK || ans.State != JobRuleRemoved {
		t.Fatalf("remove: %d %s", rec.Code, rec.Body)
	}
}

// A token minted on a rule removed while it was being checked is checked
// again at the next tick, and ended (its check may have read the old rules).
func TestJobRuleRemovedDuringMintIsCheckedAgain(t *testing.T) {
	ctx := context.Background()
	e := newEditorEnv(t, "", oncallRule(""))
	var once sync.Once
	e.opt.JobBox = func(ctx context.Context, req Request) (bool, error) {
		once.Do(func() {
			if st, err := e.ed.Remove(ctx, e.owner(), "acme/app", []string{landerWorkflow}); err != nil || st != JobRuleRemoved {
				t.Errorf("remove: %q %v", st, err)
			}
		})
		return true, nil
	}
	e.iss = e.load()
	e.ed = newJobRuleEditor(e.d.Config.Home, e.iss, nil)
	req := e.req(trustedBox)
	e.mustIssue(req) // its check read the rule before the removal
	secret := e.bx.get(req.Box, "POTLUCK_TOKEN")
	if len(e.ed.Rules()) != 0 {
		t.Fatal("the rule is still served")
	}
	e.iss.Tick(ctx)
	if e.works(secret) {
		t.Fatal("a token minted on the removed rule works after the next tick")
	}
}

// A job rule added to config.json by hand is not served by an edit: the
// edit is refused until a restart, and what is served stays as it was.
func TestJobRuleHandAddedNotServedByAnEdit(t *testing.T) {
	ctx := context.Background()
	e := newEditorEnv(t, "", oncallRule(""))
	hand := config.SecretsCeiling{Project: "oncall", Area: "ops", Role: "member", Repo: "acme/hand", Workflows: []string{".github/workflows/h.yml"}}
	if _, err := config.Update(e.d.Config.Home, func(f *config.File) error {
		is := f.Secrets.Issuers["gh"]
		is.Ceiling = append(is.Ceiling, hand)
		f.Secrets.Issuers["gh"] = is
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for name, edit := range map[string]func() (string, error){
		"an absent removal": func() (string, error) {
			return e.ed.Remove(ctx, e.owner(), "acme/nothing", []string{landerWorkflow})
		},
		"an already add": func() (string, error) { return e.ed.Ensure(ctx, e.owner(), landerJobRule()) },
		"another add": func() (string, error) {
			r := landerJobRule()
			r.Workflows = []string{".github/workflows/other.yml"}
			return e.ed.Ensure(ctx, e.owner(), r)
		},
	} {
		if st, err := edit(); codeOf(err) != api.CodeConflict || !strings.Contains(err.Error(), "restart the daemon") {
			t.Errorf("%s: %q %v, want a conflict asking for a restart", name, st, err)
		}
		if n := len(e.ed.Rules()); n != 1 {
			t.Errorf("%s: %d rules served, want the one that ran", name, n)
		}
	}
}
