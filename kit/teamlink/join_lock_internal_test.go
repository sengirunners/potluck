package teamlink

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/ids"
	"github.com/sengirunners/potluck/kit/project"
	"github.com/sengirunners/potluck/kit/store"
)

// joinRace is a Service and a fake home for two finishJoins of one project
// id: the first join's first call (or, before any, the leave that gives
// back holdLeave) waits until release is closed; every token a leave gives
// back is recorded, and a token in dead is refused.
type joinRace struct {
	s           *Service
	id          string
	srv         *httptest.Server
	firstCalled chan struct{}
	release     chan struct{}
	holdLeave   string

	mu   sync.Mutex
	left []string
	dead map[string]bool
}

func newJoinRace(t *testing.T) *joinRace {
	t.Helper()
	ctx := context.Background()
	home := t.TempDir()
	st, err := store.Open(ctx, home)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddMigrations(ctx, Migrations...); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	cfg := &config.Config{Home: home, Human: "ana", Machine: "laptop"}
	reg, err := project.Open(ctx, st, cfg)
	if err != nil {
		t.Fatal(err)
	}
	r := &joinRace{s: &Service{d: &core.Deps{Config: cfg, Store: st, Projects: reg, Log: slog.New(slog.NewTextHandler(io.Discard, nil))},
		remotes: map[string]*Remote{}}, id: ids.New(), firstCalled: make(chan struct{}), release: make(chan struct{})}
	var once sync.Once
	hold := func(req *http.Request) {
		first := false
		once.Do(func() { first = true })
		if first {
			close(r.firstCalled)
			select {
			case <-r.release:
			case <-req.Context().Done():
			}
		}
	}
	r.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		tok := strings.TrimPrefix(req.Header.Get(api.HeaderAuthorization), "Bearer ")
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/v0/team/leave":
			r.mu.Lock()
			r.left = append(r.left, tok)
			r.mu.Unlock()
			if r.holdLeave != "" && tok == r.holdLeave {
				hold(req)
			}
		case req.Method == http.MethodGet && req.URL.Path == "/v0/projects/"+r.id:
			r.mu.Lock()
			dead := r.dead[tok]
			r.mu.Unlock()
			if dead {
				api.WriteError(w, api.Errorf(api.CodeUnauthenticated, "unknown token"))
				return
			}
			hold(req)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	t.Cleanup(r.srv.Close)
	return r
}

// join is one code join's finish with token at the home's key fingerprint.
func (r *joinRace) join(ctx context.Context, token, fingerprint string) error {
	red := api.RedeemResponse{Token: token, Cap: api.TeamCap{Project: r.id, Slug: "orchid", Role: api.RoleMember},
		Machine: "laptop", Identity: "ana", Authority: "mini"}
	_, err := r.s.finishJoin(ctx, api.JoinRequest{Code: "code"}, red, r.srv.Client(), r.srv.URL, fingerprint, "", api.ViaTailnet, nil)
	return err
}

// race runs first, waits for its first call, starts second, gives second
// time to run to its end if nothing holds it back, then lets first go on.
func (r *joinRace) race(first, second func() error) (errFirst, errSecond error) {
	a, b := make(chan error, 1), make(chan error, 1)
	go func() { a <- first() }()
	<-r.firstCalled
	go func() { b <- second() }()
	select {
	case err := <-b:
		b <- err
	case <-time.After(300 * time.Millisecond):
	}
	close(r.release)
	return <-a, <-b
}

// tokenFile is the id's token file, "" when there is none.
func (r *joinRace) tokenFile() string {
	b, _ := os.ReadFile(r.s.TokenPath(r.id))
	return strings.TrimSpace(string(b))
}

func (r *joinRace) gaveBack(token string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.left, token)
}

// Two joins of one project id at two authority keys finish at once: one is
// saved, the other refused, and the token file is the saved join's. A
// second join that is not held back writes the id's token file, binds the
// id and saves, and the first join's refusal then removes the file the
// saved join owns.
func TestConcurrentJoinsOfOneIDKeepTheSavedToken(t *testing.T) {
	ctx := context.Background()
	r := newJoinRace(t)
	a, b := r.race(func() error { return r.join(ctx, "tokA", "sha256:a") }, func() error { return r.join(ctx, "tokB", "sha256:b") })
	x := r.s.ByName(r.id)
	if x == nil || (a == nil) == (b == nil) {
		t.Fatalf("joins: first %v, second %v, saved %v; want exactly one saved", a, b, x != nil)
	}
	want := x.Snapshot().Fingerprint
	tok := map[string]string{"sha256:a": "tokA", "sha256:b": "tokB"}[want]
	if got := r.tokenFile(); got != tok {
		t.Fatalf("token file after the joins: %q; want the saved join's %s (first %v, second %v)", got, tok, a, b)
	}
	if k, err := r.s.ProjectKey(ctx, r.id); err != nil || k.Fingerprint != want {
		t.Fatalf("binding %+v %v; want the saved join's key %s", k, err, want)
	}
	if r.gaveBack(tok) {
		t.Fatalf("the saved join's token %s was given back", tok)
	}
}

// One code redeemed twice: until its first use the home answers the same
// token to both. The join that waited is refused and leaves that token
// alone, whether it found the other saved or stopped waiting.
func TestJoinThatWaitedKeepsTheSameCodesToken(t *testing.T) {
	for _, how := range []string{"refused", "cancelled"} {
		t.Run(how, func(t *testing.T) {
			ctx := context.Background()
			r := newJoinRace(t)
			second := func() error { return r.join(ctx, "tok", "sha256:a") }
			if how == "cancelled" {
				second = func() error {
					wctx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
					defer cancel()
					return r.join(wctx, "tok", "sha256:a")
				}
			}
			a, b := r.race(func() error { return r.join(ctx, "tok", "sha256:a") }, second)
			if a != nil || b == nil {
				t.Fatalf("joins: first %v, second %v; want the first saved and the second refused", a, b)
			}
			if r.gaveBack("tok") {
				t.Fatal("the refused join gave back the saved join's token")
			}
			if x := r.s.ByName(r.id); x == nil || !x.holds("tok") || r.tokenFile() != "tok" {
				t.Fatalf("after the joins: remote %v, token file %q", x != nil, r.tokenFile())
			}
		})
	}
}

// github is a GitHub join's finish with token, admitted as identity.
func (r *joinRace) github(ctx context.Context, token, identity string, paths ...string) error {
	red := api.RedeemResponse{Token: token, Cap: api.TeamCap{Project: r.id, Slug: "orchid", Role: api.RoleMember},
		Machine: "laptop", Identity: identity, Authority: "mini"}
	_, err := r.s.finishJoin(ctx, api.JoinRequest{Project: "orchid", Paths: paths}, red, r.srv.Client(), r.srv.URL, "sha256:a", "ana@example.com", api.ViaTailnet, nil)
	return err
}

func (r *joinRace) leave() error {
	req := httptest.NewRequest(http.MethodDelete, "/v0/team/remotes/"+r.id, nil)
	req.SetPathValue("project", r.id)
	_, err := r.s.handleLeave(req)
	return err
}

// ended records a join of the id whose access the home revoked.
func (r *joinRace) ended(t *testing.T, token string) {
	t.Helper()
	x := &Remote{Token: token, HC: r.srv.Client(), R: api.Remote{Project: api.ProjectRef{ID: r.id, Slug: "orchid"}, Authority: "mini",
		URL: r.srv.URL, Fingerprint: "sha256:a", Via: api.ViaTailnet, Machine: "laptop", Identity: "ana", Joined: time.Now().UTC(), State: api.RemoteRevoked}}
	if err := WriteFileAtomic(r.s.TokenPath(r.id), []byte(token+"\n")); err != nil {
		t.Fatal(err)
	}
	if err := r.s.Save(context.Background(), x); err != nil {
		t.Fatal(err)
	}
	r.s.Add(x)
}

// recorded is how many joins of the id registry.db holds.
func (r *joinRace) recorded(t *testing.T) (n int) {
	t.Helper()
	if err := r.s.d.Store.Registry().QueryRow(`SELECT count(*) FROM team_remotes WHERE project = ?`, r.id).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// A join of a project this machine is just leaving: the leave takes the old
// join only, and the new one, which reports success, stays.
func TestLeaveKeepsTheJoinAfterIt(t *testing.T) {
	r := newJoinRace(t)
	r.ended(t, "old")
	r.holdLeave = "old"
	left, joined := r.race(r.leave, func() error { return r.join(context.Background(), "new", "sha256:a") })
	if left != nil || joined != nil {
		t.Fatalf("leave %v, join %v; want both done", left, joined)
	}
	if x := r.s.ByName(r.id); x == nil || !x.holds("new") || r.tokenFile() != "new" || r.recorded(t) != 1 {
		t.Fatalf("after the join: remote %v, token file %q, %d rows; want the new join kept", x != nil, r.tokenFile(), r.recorded(t))
	}
}

// A leave asked for while a join is finishing leaves that join: its token
// goes back and nothing of it stays.
func TestLeaveTakesTheJoinBeforeIt(t *testing.T) {
	r := newJoinRace(t)
	r.ended(t, "old")
	joined, left := r.race(func() error { return r.join(context.Background(), "new", "sha256:a") }, r.leave)
	if left != nil || joined != nil {
		t.Fatalf("join %v, leave %v; want both done", joined, left)
	}
	if r.s.ByName(r.id) != nil || r.tokenFile() != "" || r.recorded(t) != 0 || !r.gaveBack("new") {
		t.Fatalf("after the leave: remote %v, token file %q, %d rows, given back %v", r.s.ByName(r.id) != nil, r.tokenFile(), r.recorded(t), r.gaveBack("new"))
	}
}

// Two GitHub sign-ins of one member for one project, both approved: the
// home's later admission ended the earlier token, so this machine holds the
// later one, whichever finished here first.
func TestTwoSignInsKeepTheLiveToken(t *testing.T) {
	for _, c := range []struct {
		name          string
		first, second string
		conflict      bool
	}{{"in order", "tokA", "tokB", false}, {"other order", "tokB", "tokA", true}} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			r := newJoinRace(t)
			close(r.release)
			if err := r.github(ctx, c.first, "ana", "/src/one"); err != nil {
				t.Fatal(err)
			}
			r.mu.Lock()
			r.dead = map[string]bool{"tokA": true} // tokB was admitted after it
			r.mu.Unlock()
			err := r.github(ctx, c.second, "ana", "/src/two")
			if c.conflict != api.IsCode(err, api.CodeConflict) || (!c.conflict && err != nil) {
				t.Fatalf("second sign-in: %v, want a conflict: %v", err, c.conflict)
			}
			x := r.s.ByName(r.id)
			if x == nil || !x.holds("tokB") || r.tokenFile() != "tokB" || r.gaveBack("tokB") {
				t.Fatalf("remote %v, token file %q, live token given back %v; want tokB held", x != nil, r.tokenFile(), r.gaveBack("tokB"))
			}
			if want := []string{"/src/one", "/src/two"}; !c.conflict && !slices.Equal(x.Snapshot().Paths, want) {
				t.Fatalf("checkouts %v, want %v", x.Snapshot().Paths, want)
			}
		})
	}
}

// A sign-in that admits another identity ended nothing of the join here:
// it is refused and gives its own token back.
func TestSignInAsAnotherIdentityKeepsTheJoin(t *testing.T) {
	ctx := context.Background()
	r := newJoinRace(t)
	close(r.release)
	if err := r.github(ctx, "tokA", "ana"); err != nil {
		t.Fatal(err)
	}
	if err := r.github(ctx, "tokB", "bea"); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("another identity's sign-in: %v, want a conflict", err)
	}
	if x := r.s.ByName(r.id); x == nil || !x.holds("tokA") || r.tokenFile() != "tokA" || r.gaveBack("tokA") || !r.gaveBack("tokB") {
		t.Fatalf("token file %q, given back %v; want tokA kept and tokB given back", r.tokenFile(), r.left)
	}
}

// A join whose home stops answering holds its id for joinLimit at most:
// it fails, and the id is free for the next one.
func TestJoinHoldsItsIDForTheLimitAtMost(t *testing.T) {
	old := joinLimit
	joinLimit = 200 * time.Millisecond
	t.Cleanup(func() { joinLimit = old })
	ctx := context.Background()
	r := newJoinRace(t) // release stays open: the first call is never answered
	first := make(chan error, 1)
	go func() { first <- r.join(ctx, "tokA", "sha256:a") }()
	<-r.firstCalled
	wctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	unlock, err := r.s.lockJoin(wctx, r.id)
	if err != nil {
		close(r.release)
		<-first
		t.Fatalf("the id is still held after the limit: %v", err)
	}
	unlock()
	if err := <-first; err == nil {
		t.Fatal("the join nobody answered reported success")
	}
	if r.s.ByName(r.id) != nil || r.tokenFile() != "" {
		t.Fatalf("the failed join left a record or its token file %q", r.tokenFile())
	}
}

// Hooks.Joined (the layer above starts its copy) runs with the id free and
// without the join's limit on its context.
func TestJoinedHookRunsWithTheIDFree(t *testing.T) {
	r := newJoinRace(t)
	close(r.release)
	ran := false
	r.s.Hooks.Joined = func(ctx context.Context, x *Remote, _ *api.JoinResponse) {
		ran = true
		if d, ok := ctx.Deadline(); ok {
			t.Errorf("the hook's context ends at %v; want the caller's own, with no limit", d)
		}
		wctx, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		unlock, err := r.s.lockJoin(wctx, r.id)
		if err != nil {
			t.Errorf("the id is still held in Hooks.Joined: %v", err)
			return
		}
		unlock()
	}
	if err := r.join(context.Background(), "tok", "sha256:a"); err != nil || !ran {
		t.Fatalf("join %v, hook ran %v", err, ran)
	}
}

// githubAt is github at a given home key and transport.
func (r *joinRace) githubAt(ctx context.Context, token, identity, fingerprint, via string) error {
	red := api.RedeemResponse{Token: token, Cap: api.TeamCap{Project: r.id, Slug: "orchid", Role: api.RoleMember},
		Machine: "laptop", Identity: identity, Authority: "mini"}
	_, err := r.s.finishJoin(ctx, api.JoinRequest{Project: "orchid"}, red, r.srv.Client(), r.srv.URL, fingerprint, "ana@example.com", via, nil)
	return err
}

// A sign-in of the same identity through another home's key, or another
// transport, is not the member's later admission at this home: it is refused,
// the join keeps its token and the new one goes back.
func TestSignInAtAnotherHomeKeepsTheJoin(t *testing.T) {
	for _, c := range []struct{ name, fingerprint, via string }{
		{"another key", "sha256:b", api.ViaTailnet},
		{"another transport", "sha256:a", api.ViaTunnel},
	} {
		t.Run(c.name, func(t *testing.T) {
			ctx := context.Background()
			r := newJoinRace(t)
			close(r.release)
			if err := r.github(ctx, "tokA", "ana"); err != nil {
				t.Fatal(err)
			}
			if err := r.githubAt(ctx, "tokB", "ana", c.fingerprint, c.via); !api.IsCode(err, api.CodeConflict) {
				t.Fatalf("sign-in at another home: %v, want a conflict", err)
			}
			if x := r.s.ByName(r.id); x == nil || !x.holds("tokA") || r.tokenFile() != "tokA" || r.gaveBack("tokA") || !r.gaveBack("tokB") {
				t.Fatalf("token file %q, given back %v; want tokA kept and tokB given back", r.tokenFile(), r.left)
			}
		})
	}
}

// An invite's sign-in whose token the home already ended (a later sign-in of
// the member was admitted, and the answers came here in the other order)
// leaves the invite's token in place and gives its own back.
func TestInviteSignInWithADeadTokenKeepsTheInvitesToken(t *testing.T) {
	ctx := context.Background()
	r := newJoinRace(t)
	close(r.release)
	if err := r.github(ctx, "invite", "ana"); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	r.dead = map[string]bool{"signin": true}
	r.mu.Unlock()
	if _, err := r.takeSignIn(ctx, "signin"); err != nil {
		t.Fatal(err)
	}
	if x := r.s.ByName(r.id); x == nil || !x.holds("invite") || r.tokenFile() != "invite" || r.gaveBack("invite") || !r.gaveBack("signin") {
		t.Fatalf("token file %q, given back %v; want the invite's token kept and the sign-in's given back", r.tokenFile(), r.left)
	}
}

// An invite's sign-in waits for another join or leave of the project that
// holds its id, so its try and its swap are not interleaved with theirs.
func TestInviteSignInWaitsForTheProjectsID(t *testing.T) {
	ctx := context.Background()
	r := newJoinRace(t)
	close(r.release)
	if err := r.github(ctx, "invite", "ana"); err != nil {
		t.Fatal(err)
	}
	unlock, err := r.s.lockJoin(ctx, r.id)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := r.takeSignIn(ctx, "signin"); done <- err }()
	select {
	case err := <-done:
		unlock()
		t.Fatalf("the sign-in finished while the id was held: %v", err)
	case <-time.After(200 * time.Millisecond):
	}
	if x := r.s.ByName(r.id); !x.holds("invite") {
		t.Fatal("the sign-in swapped the token while the id was held")
	}
	unlock()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if x := r.s.ByName(r.id); !x.holds("signin") || r.tokenFile() != "signin" || !r.gaveBack("invite") {
		t.Fatalf("token file %q, given back %v; want the sign-in's token held", r.tokenFile(), r.left)
	}
}

// takeSignIn is an invite's sign-in finishing with token for the joined
// project.
func (r *joinRace) takeSignIn(ctx context.Context, token string) (any, error) {
	red := api.RedeemResponse{Token: token, Cap: api.TeamCap{Project: r.id, Slug: "orchid", Role: api.RoleMember},
		Machine: "laptop", Identity: "ana", Authority: "mini"}
	j := &ghJoin{hc: r.srv.Client(), base: r.srv.URL, fp: "sha256:a", via: api.ViaTailnet, project: "orchid", remote: r.s.ByName(r.id)}
	return r.s.takeSignIn(ctx, j, red, nil)
}
