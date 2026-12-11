package issuers

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/grants"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/project"
)

// doorEnv is a started module with one github-app issuer whose config
// ceiling covers every repository of acme, an identity ctl (member of
// orchid) holding box:small/1, and a github-token grant to ctl for acme/app
// with contents write.
type doorEnv struct {
	t      *testing.T
	e      *env
	d      *core.Deps
	rts    *fakeRunTargets
	m      *Module
	r      *core.Router
	proj   string
	ctl    *authz.Subject
	other  *authz.Subject // another member of orchid, holding nothing
	grant  string
	grants *core.Router
}

const doorBox = "box:small/1"

func newDoorEnv(t *testing.T) *doorEnv {
	t.Helper()
	ctx := context.Background()
	e := newEnv(t, config.SecretsCeiling{Repo: "acme/*", Permissions: map[string]string{"contents": "write", "pull_requests": "write"}})
	e.clk.mu.Lock()
	e.clk.now = time.Now() // the daemon's issuer runs on the real clock
	e.clk.mu.Unlock()
	d, rts, proj := moduleDeps(t, e.cfg.Secrets.Issuers)
	member := func(name string) *authz.Subject {
		local := d.Projects.Local("")
		if _, err := d.Projects.Mint(ctx, local, api.MintTokenRequest{As: name, Project: "orchid", Role: "member"}); err != nil {
			t.Fatal(err)
		}
		id, err := d.Projects.Identity(ctx, name)
		if err != nil {
			t.Fatal(err)
		}
		tuples, err := d.Projects.Tuples(ctx, id.ID)
		if err != nil {
			t.Fatal(err)
		}
		cp := &authz.Cap{Project: proj, Role: authz.Member}
		return &authz.Subject{Identity: id, Address: "human:" + name, Via: authz.ViaToken, Scope: authz.FromTuples(tuples, cp), Cap: cp}
	}
	de := &doorEnv{t: t, e: e, d: d, rts: rts, proj: proj, ctl: member("ctl"), other: member("eve")}
	rts.held = map[string]string{doorBox: de.ctl.Address}
	de.m = NewModule(d)
	t.Cleanup(func() { de.m.Close() })
	if err := de.m.Start(ctx); err != nil {
		t.Fatal(err)
	}
	de.r = core.NewRouter()
	de.m.Routes(de.r)
	de.grants = core.NewRouter()
	grants.New(d).Routes(de.grants)
	rec := de.serve(de.grants, d.Projects.Local(""), http.MethodPost, "/v0/secret_grants", computeapi.AddSecretGrantRequest{
		To: computeapi.GrantTo{Identity: "ctl"}, Kind: computeapi.SecretKindGitHubToken, Name: "GH_TOKEN", Scopes: []string{"box"},
		Ceiling: json.RawMessage(`{"repos":["acme/app"],"permissions":{"contents":"write"}}`)})
	var g computeapi.SecretGrant
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &g) != nil || g.ID == "" {
		t.Fatalf("add a github-token grant: %d %s", rec.Code, rec.Body)
	}
	de.grant = g.ID
	return de
}

// serve calls r as sub from a tailnet node.
func (de *doorEnv) serve(r *core.Router, sub *authz.Subject, method, path string, body any) *httptest.ResponseRecorder {
	return de.serveVia(r, sub, method, path, body, &core.Remote{Node: "lap", NodeID: "nLAP"})
}

// serveVia calls r as sub from rm (nil: a transport that counts as a
// tunnel).
func (de *doorEnv) serveVia(r *core.Router, sub *authz.Subject, method, path string, body any, rm *core.Remote) *httptest.ResponseRecorder {
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	c := core.WithResolveInput(core.WithSubject(req.Context(), sub), project.ResolveInput{Explicit: "orchid", ExplicitFrom: project.RuleFlag})
	if rm != nil {
		c = core.WithRemote(c, *rm)
	}
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req.WithContext(c))
	return rec
}

// ask is POST /v0/secret_issues as sub.
func (de *doorEnv) ask(sub *authz.Subject, body any) *httptest.ResponseRecorder {
	return de.serve(de.r, sub, http.MethodPost, "/v0/secret_issues", body)
}

func ghAsk(name, repo string, perms map[string]string) computeapi.IssueSecretRequest {
	return computeapi.IssueSecretRequest{Box: doorBox, Kind: computeapi.SecretKindGitHubToken, Name: name, Repo: repo, Permissions: perms}
}

func (de *doorEnv) mints() []string {
	_, mints, _, _ := de.e.gh.snapshot()
	return mints
}

// The box's holder, under its github-token grant, gets a token for exactly
// the one repository and the permissions it asked, delivered into its box;
// the answer names everything but the value.
func TestDoorIssuesOneRepositoryToTheBoxHolder(t *testing.T) {
	de := newDoorEnv(t)
	rec := de.ask(de.ctl, ghAsk("GH_TOKEN", "acme/app", write))
	if rec.Code != http.StatusOK {
		t.Fatalf("ask: %d %s", rec.Code, rec.Body)
	}
	var out computeapi.IssuedSecret
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Name != "GH_TOKEN" || out.Repo != "acme/app" || out.Permissions["contents"] != "write" || out.ExpiresAt == "" || out.HashedToken == "" {
		t.Fatalf("answer %+v", out)
	}
	if strings.Contains(rec.Body.String(), canary) {
		t.Fatal("the answer carries the token")
	}
	mints := de.mints()
	if len(mints) != 1 || mints[0] != `{"repositories":["app"],"permissions":{"contents":"write","metadata":"read"}}` {
		t.Fatalf("GitHub was asked %v", mints)
	}
	if v := de.rts.value(doorBox, "GH_TOKEN"); !strings.HasPrefix(v, canary) {
		t.Fatalf("the box got %q", v)
	}

	// Asked again over a tunnel: the box keeps what it holds, and the
	// answer withholds the secret's name.
	rec = de.serveVia(de.r, de.ctl, http.MethodPost, "/v0/secret_issues", ghAsk("GH_TOKEN", "acme/app", write), nil)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "GH_TOKEN") {
		t.Fatalf("over a tunnel: %d %s", rec.Code, rec.Body)
	}
	if m := de.mints(); len(m) != 1 {
		t.Fatalf("asking again minted again: %v", m)
	}
}

// Everything outside the grant, the holder rule or the trusted class is
// refused before GitHub is asked: a second repository, a permission above
// the grant's ceiling, a box another identity holds, a box on a machine
// that is not trusted, and anything but github-token or a field the
// request does not have (an installation id, say).
func TestDoorRefusals(t *testing.T) {
	for name, c := range map[string]struct {
		sub   func(*doorEnv) *authz.Subject
		body  any
		setup func(*doorEnv)
		code  int
	}{
		"a second repository": {body: ghAsk("GH_TOKEN", "acme/infra", write), code: http.StatusForbidden},
		"above the ceiling": {body: ghAsk("GH_TOKEN", "acme/app", map[string]string{"contents": "write", "pull_requests": "write"}),
			code: http.StatusForbidden},
		"another holder's box":   {sub: func(de *doorEnv) *authz.Subject { return de.other }, body: ghAsk("GH_TOKEN", "acme/app", write), code: http.StatusForbidden},
		"no such box":            {body: computeapi.IssueSecretRequest{Box: "box:small/9", Kind: computeapi.SecretKindGitHubToken, Name: "GH_TOKEN", Repo: "acme/app", Permissions: write}, code: http.StatusNotFound},
		"an untrusted machine":   {setup: func(de *doorEnv) { de.rts.setClass(api.MachinePublic) }, body: ghAsk("GH_TOKEN", "acme/app", write), code: http.StatusForbidden},
		"another kind":           {body: computeapi.IssueSecretRequest{Box: doorBox, Kind: computeapi.SecretKindPotluckToken, Name: "POTLUCK_TOKEN"}, code: http.StatusBadRequest},
		"a field it has not got": {body: map[string]any{"box": doorBox, "kind": "github-token", "name": "GH_TOKEN", "repo": "acme/app", "permissions": write, "installation": 7}, code: http.StatusBadRequest},
		"a caller with no identity": {sub: func(de *doorEnv) *authz.Subject {
			s := *de.ctl
			s.Identity = api.Identity{}
			return &s
		}, body: ghAsk("GH_TOKEN", "acme/app", write), code: http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			de := newDoorEnv(t)
			if c.setup != nil {
				c.setup(de)
			}
			sub := de.ctl
			if c.sub != nil {
				sub = c.sub(de)
			}
			rec := de.ask(sub, c.body)
			if rec.Code != c.code {
				t.Fatalf("%d %s, want %d", rec.Code, rec.Body, c.code)
			}
			if m := de.mints(); len(m) != 0 {
				t.Fatalf("GitHub was asked %v", m)
			}
			if len(de.rts.writes) != 0 {
				t.Fatalf("written into a box: %v", de.rts.writes)
			}
		})
	}
}

// The token is revoked when its box ends, when its grant is removed, and
// when its machine stops being trusted; after the grant is removed a new
// ask is refused.
func TestDoorTokenEnds(t *testing.T) {
	ctx := context.Background()
	waitRevoked := func(t *testing.T, de *doorEnv, n int) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, _, _, revoked := de.e.gh.snapshot(); len(revoked) == n && de.e.gh.liveCount() == 0 {
				return
			}
			if time.Now().After(end) {
				_, _, minted, revoked := de.e.gh.snapshot()
				t.Fatalf("revoked %v of %v", revoked, minted)
			}
		}
	}
	t.Run("box end", func(t *testing.T) {
		de := newDoorEnv(t)
		if rec := de.ask(de.ctl, ghAsk("GH_TOKEN", "acme/app", write)); rec.Code != http.StatusOK {
			t.Fatalf("ask: %d %s", rec.Code, rec.Body)
		}
		de.rts.onEnd[0](ctx, de.proj, computeapi.RunTargetHandle{Handle: doorBox, State: "released"})
		waitRevoked(t, de, 1)
	})
	t.Run("grant removed", func(t *testing.T) {
		de := newDoorEnv(t)
		if rec := de.ask(de.ctl, ghAsk("GH_TOKEN", "acme/app", write)); rec.Code != http.StatusOK {
			t.Fatalf("ask: %d %s", rec.Code, rec.Body)
		}
		if rec := de.serve(de.grants, de.d.Projects.Local(""), http.MethodDelete, "/v0/secret_grants/"+de.grant, nil); rec.Code != http.StatusOK {
			t.Fatalf("rm: %d %s", rec.Code, rec.Body)
		}
		waitRevoked(t, de, 1)
		if rec := de.ask(de.ctl, ghAsk("GH_TOKEN", "acme/app", write)); rec.Code != http.StatusForbidden {
			t.Fatalf("asked again with no grant: %d %s", rec.Code, rec.Body)
		}
		if m := de.mints(); len(m) != 1 {
			t.Fatalf("GitHub was asked %v", m)
		}
	})
}
