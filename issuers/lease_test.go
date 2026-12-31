package issuers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/grants"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/secrets"
)

// leaseSecret is the value every lease the fake backend makes carries.
const leaseSecret = "sk-lease-CANARY-9d41"

const leaseName = "CLAUDE_CODE_OAUTH_TOKEN"

// fakeLeases is a LeaseBackend that leases leaseSecret and records what it
// was asked and what it was told to release.
type fakeLeases struct {
	mu        sync.Mutex
	asked     []LeaseRequest
	released  []string
	live      map[string]bool
	n         int
	name      string // the file name it answers ("": the one asked for)
	err       error
	idWithErr bool   // answers a lease id together with err
	panicIn   string // "lease" or "release": panics with leaseSecret
}

func (f *fakeLeases) Lease(_ context.Context, req LeaseRequest) (LeaseCredential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, req)
	if f.panicIn == "lease" {
		panic("backend broke holding " + leaseSecret)
	}
	if f.err != nil && !f.idWithErr {
		return LeaseCredential{}, f.err
	}
	f.n++
	id := fmt.Sprintf("lease-%d", f.n)
	if f.live == nil {
		f.live = map[string]bool{}
	}
	f.live[id] = true
	if f.err != nil {
		return LeaseCredential{LeaseID: id}, f.err
	}
	name := f.name
	if name == "" {
		name = leaseName
	}
	return LeaseCredential{Name: name, Value: secrets.NewValue(leaseSecret), LeaseID: id}, nil
}

func (f *fakeLeases) Release(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.panicIn == "release" {
		panic("release broke holding " + leaseSecret)
	}
	f.released = append(f.released, id)
	delete(f.live, id)
	return nil
}

func (f *fakeLeases) snapshot() (asked []LeaseRequest, released []string, live int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]LeaseRequest(nil), f.asked...), append([]string(nil), f.released...), len(f.live)
}

// leaseEnv is a started module over a registered fake backend (or none), an
// identity ctl holding box:small/1, and the grants routes.
type leaseEnv struct {
	*doorEnv
	be   *fakeLeases
	logs *bytes.Buffer
}

func newLeaseEnv(t *testing.T, withBackend bool) *leaseEnv {
	t.Helper()
	ctx := context.Background()
	d, rts, proj := moduleDeps(t, nil)
	logs := &bytes.Buffer{}
	d.Log = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	le := &leaseEnv{be: &fakeLeases{}, logs: logs}
	if withBackend {
		ProvideLeaseBackend(d, le.be)
	}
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
	de := &doorEnv{t: t, d: d, rts: rts, proj: proj, ctl: member("ctl"), other: member("eve")}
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
	le.doorEnv = de
	return le
}

// addGrant adds a provider-lease grant to ctl as the pool's owner.
func (le *leaseEnv) addGrant(req computeapi.AddSecretGrantRequest) *httptest.ResponseRecorder {
	req.Kind = computeapi.SecretKindProviderLease
	if req.To.Identity == "" && req.To.Role == "" && req.To.Job == nil {
		req.To = computeapi.GrantTo{Identity: "ctl"}
	}
	if req.Name == "" {
		req.Name = leaseName
	}
	return le.serve(le.grants, le.d.Projects.Local(""), http.MethodPost, "/v0/secret_grants", req)
}

func leaseAsk(model string) computeapi.IssueSecretRequest {
	return computeapi.IssueSecretRequest{Box: doorBox, Kind: computeapi.SecretKindProviderLease, Name: leaseName, Provider: "claude", Model: model}
}

var okGrant = computeapi.AddSecretGrantRequest{Scopes: []string{"box"}, Ceiling: json.RawMessage(`{"providers":["claude"]}`)}

// everywhere is every place the value could show: an answer, the ledger
// rows and kept assignments, and the daemon's log.
func (le *leaseEnv) everywhere(t *testing.T, answers ...string) string {
	t.Helper()
	ctx := context.Background()
	led := SQLLedger{DB: le.d.Store.Registry()}
	es, err := led.Outstanding(ctx, kindLease)
	if err != nil {
		t.Fatal(err)
	}
	as, err := led.Assigned(ctx, kindLease)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(struct {
		E []Entry
		A []Request
	}{es, as})
	return string(b) + le.logs.String() + strings.Join(answers, "\n")
}

// The box's holder, under a provider-lease grant, gets the backend's
// credential written into its box under the name asked, and nothing of the
// value is in the answer, the ledger or the log.
func TestLeaseDeliveredIntoTheBox(t *testing.T) {
	le := newLeaseEnv(t, true)
	if rec := le.addGrant(okGrant); rec.Code != http.StatusOK {
		t.Fatalf("grant: %d %s", rec.Code, rec.Body)
	}
	rec := le.ask(le.ctl, leaseAsk("claude-opus-5-5"))
	if rec.Code != http.StatusOK {
		t.Fatalf("ask: %d %s", rec.Code, rec.Body)
	}
	var out computeapi.IssuedSecret
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Name != leaseName || out.HashedToken != "lease-1" || out.ExpiresAt == "" {
		t.Fatalf("answer %+v", out)
	}
	if v := le.rts.value(doorBox, leaseName); v != leaseSecret {
		t.Fatalf("the box got %q", v)
	}
	asked, _, _ := le.be.snapshot()
	if len(asked) != 1 || asked[0].Provider != "claude" || asked[0].Model != "claude-opus-5-5" || asked[0].HostClass != ClassTrusted ||
		asked[0].Holder != "identity:"+le.ctl.Identity.ID || asked[0].Box.ID != doorBox {
		t.Fatalf("the backend was asked %+v", asked)
	}
	if all := le.everywhere(t, rec.Body.String()); strings.Contains(all, leaseSecret) {
		t.Fatalf("the value leaked:\n%s", all)
	}
	// The same request again answers what the box holds.
	if rec := le.ask(le.ctl, leaseAsk("claude-opus-5-5")); rec.Code != http.StatusOK {
		t.Fatalf("again: %d %s", rec.Code, rec.Body)
	}
	if asked, _, _ := le.be.snapshot(); len(asked) != 1 {
		t.Fatalf("asking again leased again: %+v", asked)
	}
}

// A provider-lease is refused by name on a machine that is not trusted, with
// nothing leased, written or left held.
func TestLeaseRefusedOnAnUntrustedHost(t *testing.T) {
	le := newLeaseEnv(t, true)
	if rec := le.addGrant(okGrant); rec.Code != http.StatusOK {
		t.Fatalf("grant: %d %s", rec.Code, rec.Body)
	}
	le.rts.setClass(api.MachinePublic)
	rec := le.ask(le.ctl, leaseAsk(""))
	if rec.Code != http.StatusForbidden || !strings.Contains(rec.Body.String(), "provider-lease refused") || !strings.Contains(rec.Body.String(), "not trusted") {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	asked, _, live := le.be.snapshot()
	if len(asked) != 0 || live != 0 || len(le.rts.writes) != 0 {
		t.Fatalf("leased %v, live %d, wrote %v", asked, live, le.rts.writes)
	}
}

// A pool whose program registered no backend runs no such issuer: the door,
// the grant add and the module all say so, and nothing else about the pool
// changes (no issuer runs at all).
func TestLeaseRefusedWithNoBackend(t *testing.T) {
	le := newLeaseEnv(t, false)
	if From(le.d) != nil || grants.IssuerOf(le.d, computeapi.SecretKindProviderLease) != nil {
		t.Fatal("an issuer runs with no backend")
	}
	rec := le.ask(le.ctl, leaseAsk(""))
	if rec.Code != http.StatusNotImplemented || !strings.Contains(rec.Body.String(), NoLeaseBackend) {
		t.Fatalf("door: %d %s", rec.Code, rec.Body)
	}
	rec = le.addGrant(okGrant)
	if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), NoLeaseBackend) {
		t.Fatalf("grant: %d %s", rec.Code, rec.Body)
	}
	if len(le.rts.writes) != 0 {
		t.Fatalf("wrote %v", le.rts.writes)
	}
}

// Everything outside the grant is refused before the backend is asked: no
// grant, another provider, a model outside the ceiling, a caller who holds
// no such box; and a grant that could never be served is not added (exec
// scope, a job).
func TestLeaseRefusals(t *testing.T) {
	modelGrant := computeapi.AddSecretGrantRequest{Scopes: []string{"box"}, Ceiling: json.RawMessage(`{"providers":["claude"],"models":["claude-opus-5-5"]}`)}
	for name, c := range map[string]struct {
		grant *computeapi.AddSecretGrantRequest
		sub   func(*leaseEnv) *authz.Subject
		body  computeapi.IssueSecretRequest
		code  int
	}{
		"no grant":         {body: leaseAsk(""), code: http.StatusForbidden},
		"another provider": {grant: &okGrant, body: computeapi.IssueSecretRequest{Box: doorBox, Kind: computeapi.SecretKindProviderLease, Name: leaseName, Provider: "codex"}, code: http.StatusForbidden},
		"a model outside":  {grant: &modelGrant, body: leaseAsk("claude-haiku-5-5"), code: http.StatusForbidden},
		"no model asked":   {grant: &modelGrant, body: leaseAsk(""), code: http.StatusForbidden},
		"another holder":   {grant: &okGrant, sub: func(le *leaseEnv) *authz.Subject { return le.other }, body: leaseAsk(""), code: http.StatusForbidden},
		"a repository too": {grant: &okGrant, body: computeapi.IssueSecretRequest{Box: doorBox, Kind: computeapi.SecretKindProviderLease, Name: leaseName, Provider: "claude", Repo: "acme/app"}, code: http.StatusForbidden},
		"a bad provider":   {grant: &okGrant, body: computeapi.IssueSecretRequest{Box: doorBox, Kind: computeapi.SecretKindProviderLease, Name: leaseName, Provider: "Claude!"}, code: http.StatusForbidden},
	} {
		t.Run(name, func(t *testing.T) {
			le := newLeaseEnv(t, true)
			if c.grant != nil {
				if rec := le.addGrant(*c.grant); rec.Code != http.StatusOK {
					t.Fatalf("grant: %d %s", rec.Code, rec.Body)
				}
			}
			sub := le.ctl
			if c.sub != nil {
				sub = c.sub(le)
			}
			if rec := le.ask(sub, c.body); rec.Code != c.code {
				t.Fatalf("%d %s, want %d", rec.Code, rec.Body, c.code)
			}
			if asked, _, _ := le.be.snapshot(); len(asked) != 0 || len(le.rts.writes) != 0 {
				t.Fatalf("leased %v, wrote %v", asked, le.rts.writes)
			}
		})
	}
	le := newLeaseEnv(t, true)
	for name, g := range map[string]computeapi.AddSecretGrantRequest{
		"exec scope": {Scopes: []string{"exec"}, Ceiling: okGrant.Ceiling},
		"a job": {To: computeapi.GrantTo{Job: &computeapi.GrantJob{Repo: "acme/app", Workflow: ".github/workflows/a.yml", Ref: "refs/heads/main"}},
			Scopes: []string{"box"}, Ceiling: okGrant.Ceiling},
		"no providers": {Scopes: []string{"box"}, Ceiling: json.RawMessage(`{}`)},
	} {
		if rec := le.addGrant(g); rec.Code != http.StatusBadRequest {
			t.Errorf("%s: %d %s", name, rec.Code, rec.Body)
		}
	}
	// With no scope named, the grant is a box grant: it serves the door.
	if rec := le.addGrant(computeapi.AddSecretGrantRequest{Ceiling: okGrant.Ceiling}); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"box"`) {
		t.Fatalf("default scope: %d %s", rec.Code, rec.Body)
	}
}

// A lease is released at every way it ends: its box ends, its grant is
// removed. A backend that answers another file than the one asked for has
// its lease released and the box gets nothing.
func TestLeaseReleased(t *testing.T) {
	ctx := context.Background()
	waitReleased := func(t *testing.T, le *leaseEnv, n int) {
		t.Helper()
		for end := time.Now().Add(5 * time.Second); ; time.Sleep(10 * time.Millisecond) {
			if _, released, live := le.be.snapshot(); len(released) == n && live == 0 {
				return
			}
			if time.Now().After(end) {
				_, released, live := le.be.snapshot()
				t.Fatalf("released %v, %d live", released, live)
			}
		}
	}
	t.Run("box end", func(t *testing.T) {
		le := newLeaseEnv(t, true)
		le.addGrant(okGrant)
		if rec := le.ask(le.ctl, leaseAsk("")); rec.Code != http.StatusOK {
			t.Fatalf("ask: %d %s", rec.Code, rec.Body)
		}
		le.rts.onEnd[0](ctx, le.proj, computeapi.RunTargetHandle{Handle: doorBox, State: "released"})
		waitReleased(t, le, 1)
	})
	t.Run("grant removed", func(t *testing.T) {
		le := newLeaseEnv(t, true)
		rec := le.addGrant(okGrant)
		var g computeapi.SecretGrant
		if err := json.Unmarshal(rec.Body.Bytes(), &g); err != nil || g.ID == "" {
			t.Fatalf("grant: %d %s", rec.Code, rec.Body)
		}
		if rec := le.ask(le.ctl, leaseAsk("")); rec.Code != http.StatusOK {
			t.Fatalf("ask: %d %s", rec.Code, rec.Body)
		}
		if rec := le.serve(le.grants, le.d.Projects.Local(""), http.MethodDelete, "/v0/secret_grants/"+g.ID, nil); rec.Code != http.StatusOK {
			t.Fatalf("rm: %d %s", rec.Code, rec.Body)
		}
		waitReleased(t, le, 1)
		if rec := le.ask(le.ctl, leaseAsk("")); rec.Code != http.StatusForbidden {
			t.Fatalf("asked again with no grant: %d %s", rec.Code, rec.Body)
		}
	})
	t.Run("another file", func(t *testing.T) {
		le := newLeaseEnv(t, true)
		le.addGrant(okGrant)
		le.be.name = "ANTHROPIC_API_KEY"
		rec := le.ask(le.ctl, leaseAsk(""))
		if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), leaseSecret) {
			t.Fatalf("%d %s", rec.Code, rec.Body)
		}
		waitReleased(t, le, 1)
		if len(le.rts.writes) != 0 {
			t.Fatalf("wrote %v", le.rts.writes)
		}
	})
	t.Run("backend error", func(t *testing.T) {
		le := newLeaseEnv(t, true)
		le.addGrant(okGrant)
		le.be.err = errors.New("no account has room")
		rec := le.ask(le.ctl, leaseAsk(""))
		if rec.Code != http.StatusServiceUnavailable || len(le.rts.writes) != 0 {
			t.Fatalf("%d %s, wrote %v", rec.Code, rec.Body, le.rts.writes)
		}
	})
}

// A backend's refusal (forbidden, not_found, bad_request) is answered with its
// own code, so a caller ends at once; any other error is an outage,
// unavailable, which a caller asks again.
func TestLeaseRefusalKeepsItsCode(t *testing.T) {
	for _, tc := range []struct {
		err    error
		status int
	}{
		{api.Errorf(api.CodeForbidden, "no seat for this holder"), http.StatusForbidden},
		{fmt.Errorf("lease: %w", api.Errorf(api.CodeNotFound, "no such provider")), http.StatusNotFound},
		{api.Errorf(api.CodeUnavailable, "the lease service is down"), http.StatusServiceUnavailable},
		{api.Errorf(api.CodeInternal, "the lease service broke"), http.StatusServiceUnavailable},
		{api.Errorf(api.CodeConflict, "busy"), http.StatusServiceUnavailable},
		{errors.New("connection refused"), http.StatusServiceUnavailable},
	} {
		le := newLeaseEnv(t, true)
		le.addGrant(okGrant)
		le.be.err = tc.err
		if rec := le.ask(le.ctl, leaseAsk("")); rec.Code != tc.status || len(le.rts.writes) != 0 || !strings.Contains(rec.Body.String(), "the lease backend did not lease") {
			t.Errorf("%v: %d %s, wrote %v", tc.err, rec.Code, rec.Body, le.rts.writes)
		}
	}
}

// A lease id answered together with an error is released, not left until the
// box ends; the request carries the file name asked for.
func TestLeaseErrorWithIDReleased(t *testing.T) {
	le := newLeaseEnv(t, true)
	le.addGrant(okGrant)
	le.be.err, le.be.idWithErr = errors.New("half leased"), true
	if rec := le.ask(le.ctl, leaseAsk("")); rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("%d %s", rec.Code, rec.Body)
	}
	asked, released, live := le.be.snapshot()
	if len(asked) != 1 || asked[0].Name != leaseName {
		t.Fatalf("asked %+v", asked)
	}
	if len(released) != 1 || live != 0 {
		t.Fatalf("released %v, %d live", released, live)
	}
}

// A panic in the backend is an error with nothing the panic carried: it is
// not re-raised into the HTTP server.
func TestLeaseBackendPanicRecovered(t *testing.T) {
	for _, in := range []string{"lease", "release"} {
		t.Run(in, func(t *testing.T) {
			le := newLeaseEnv(t, true)
			le.addGrant(okGrant)
			le.be.panicIn = in
			if in == "release" {
				le.be.name = "ANTHROPIC_API_KEY" // forces a release of the wrong-named lease
			}
			rec := le.ask(le.ctl, leaseAsk(""))
			if rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), leaseSecret) || strings.Contains(le.logs.String(), leaseSecret) {
				t.Fatalf("%d %s\n%s", rec.Code, rec.Body, le.logs)
			}
		})
	}
}

type panickingBackend struct{ backend }

func (panickingBackend) mint(context.Context, *Request, plan) (Credential, error) {
	panic("github broke holding " + leaseSecret)
}
func (panickingBackend) revoke(context.Context, Credential) error { panic(leaseSecret) }
func (panickingBackend) settle(context.Context, Entry) bool       { panic(leaseSecret) }

func TestSafeBackendRecovers(t *testing.T) {
	b := safeBackend{panickingBackend{}}
	if _, err := b.mint(context.Background(), &Request{}, plan{}); err == nil || strings.Contains(err.Error(), leaseSecret) {
		t.Fatalf("mint: %v", err)
	}
	if err := b.revoke(context.Background(), leaseCred{}); err == nil || strings.Contains(err.Error(), leaseSecret) {
		t.Fatalf("revoke: %v", err)
	}
	if b.settle(context.Background(), Entry{}) {
		t.Fatal("settle true")
	}
}

// A typed nil backend is no backend: no issuer is built, and a door answers
// that there is none, rather than panicking at first use.
func TestLeaseTypedNilBackend(t *testing.T) {
	var nilFake *fakeLeases
	if _, err := newLeaseBackend(nilFake, Options{BoxExpires: func(context.Context, Box) (time.Time, error) { return time.Time{}, nil }}); err == nil {
		t.Fatal("typed nil accepted")
	}
	d := &core.Deps{}
	ProvideLeaseBackend(d, nilFake)
	if leaseBackendOf(d) != nil {
		t.Fatal("typed nil seen as a backend")
	}
}
