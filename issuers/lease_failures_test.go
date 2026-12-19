package issuers

// Review tests for PR #631. Compiles against both the merge base and the head.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sengirunners/potluck/grants"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/secrets"
)

type atk struct {
	mu           sync.Mutex
	n            int
	panicLease   bool
	panicRelease bool
	idWithErr    error
	releaseFails int // the next N Release calls fail
	live         map[string]bool
	attempts     map[string]int
	ended        map[string]int // successful releases per id
}

func (f *atk) Lease(_ context.Context, req LeaseRequest) (LeaseCredential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.panicLease {
		panic("lease panic holding " + leaseSecret)
	}
	f.n++
	id := fmt.Sprintf("lease-%d", f.n)
	if f.live == nil {
		f.live, f.attempts, f.ended = map[string]bool{}, map[string]int{}, map[string]int{}
	}
	f.live[id] = true
	if f.idWithErr != nil {
		return LeaseCredential{LeaseID: id, Value: secrets.NewValue(leaseSecret)}, f.idWithErr
	}
	return LeaseCredential{Name: leaseName, Value: secrets.NewValue(leaseSecret + id), LeaseID: id}, nil
}

func (f *atk) Release(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.attempts == nil {
		f.live, f.attempts, f.ended = map[string]bool{}, map[string]int{}, map[string]int{}
	}
	f.attempts[id]++
	if f.panicRelease {
		panic("release panic holding " + leaseSecret)
	}
	if f.releaseFails > 0 {
		f.releaseFails--
		return errors.New("release outage")
	}
	if f.live[id] {
		f.ended[id]++
	}
	delete(f.live, id)
	return nil
}

func (f *atk) state() (live int, attempts, ended map[string]int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	a, e := map[string]int{}, map[string]int{}
	for k, v := range f.attempts {
		a[k] = v
	}
	for k, v := range f.ended {
		e[k] = v
	}
	return len(f.live), a, e
}

func newAtkEnv(t *testing.T, b LeaseBackend) *leaseEnv {
	t.Helper()
	ctx := context.Background()
	d, rts, proj := moduleDeps(t, nil)
	logs := &bytes.Buffer{}
	var mu sync.Mutex
	d.Log = slog.New(slog.NewTextHandler(lockedWriter{&mu, logs}, &slog.HandlerOptions{Level: slog.LevelDebug}))
	le := &leaseEnv{logs: logs}
	ProvideLeaseBackend(d, b)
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

func leaseIssuer(t *testing.T, le *leaseEnv) *Minted {
	for _, m := range le.m.iss {
		if m.Kind() == KindProviderLease {
			m.mu.Lock()
			m.o.Events = nil // the test daemon's event log is not running: it would refuse every renewal
			m.mu.Unlock()
			return m
		}
	}
	t.Fatal("no provider-lease issuer")
	return nil
}

// forceRenew makes every held credential due for renewal now.
func forceRenew(m *Minted) {
	m.mu.Lock()
	for _, h := range m.held {
		h.recheck, h.nextTry = true, time.Time{}
	}
	m.mu.Unlock()
}

func dueOld(m *Minted) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, r := range m.old {
		r.at = time.Time{}
	}
	return len(m.old)
}

func logsHold(le *leaseEnv) bool {
	return strings.Contains(le.logs.String(), "panic holding")
}

// R1: a panic in Lease during a RENEWAL leaves the old credential in the box,
// the renewal is retried, and once the backend answers again it renews.
func TestReview631RenewalPanicRetried(t *testing.T) {
	ctx := context.Background()
	b := &atk{}
	le := newAtkEnv(t, b)
	le.addGrant(okGrant)
	if rec := le.ask(le.ctl, leaseAsk("")); rec.Code != http.StatusOK {
		t.Fatalf("ask %d %s", rec.Code, rec.Body)
	}
	m := leaseIssuer(t, le)
	b.mu.Lock()
	b.panicLease = true
	b.mu.Unlock()
	forceRenew(m)
	m.Tick(ctx) // old code: the panic kills the test binary here
	m.mu.Lock()
	var h *held
	for _, x := range m.held {
		h = x
	}
	m.mu.Unlock()
	if h == nil || h.renewing || h.nextTry.IsZero() {
		t.Fatalf("after a panicking renewal: held %+v", h)
	}
	if v := le.rts.value(doorBox, leaseName); v != leaseSecret+"lease-1" {
		t.Fatalf("box lost its credential: %q", v)
	}
	if logsHold(le) || strings.Contains(le.everywhere(t), leaseSecret) {
		t.Fatalf("the panic value reached the log or ledger:\n%s", le.everywhere(t))
	}
	b.mu.Lock()
	b.panicLease = false
	b.mu.Unlock()
	forceRenew(m)
	m.Tick(ctx)
	if v := le.rts.value(doorBox, leaseName); v != leaseSecret+"lease-2" {
		t.Fatalf("renewal did not resume: box has %q", v)
	}
	t.Logf("renewal resumed after a recovered panic; box holds lease-2")
}

// R2: a panic in Release (renewed-away lease) is retried, and the lease ends
// exactly once.
func TestReview631ReleasePanicRetriedOnce(t *testing.T) {
	ctx := context.Background()
	b := &atk{}
	le := newAtkEnv(t, b)
	le.addGrant(okGrant)
	if rec := le.ask(le.ctl, leaseAsk("")); rec.Code != http.StatusOK {
		t.Fatalf("ask %d %s", rec.Code, rec.Body)
	}
	m := leaseIssuer(t, le)
	forceRenew(m)
	m.Tick(ctx)
	b.mu.Lock()
	b.panicRelease = true
	b.mu.Unlock()
	if dueOld(m) != 1 {
		t.Fatal("no renewed-away lease queued")
	}
	m.Tick(ctx) // old code: panic in a parallel goroutine kills the binary
	b.mu.Lock()
	b.panicRelease = false
	b.mu.Unlock()
	for i := 0; i < 3; i++ {
		dueOld(m)
		m.Tick(ctx)
	}
	live, attempts, ended := b.state()
	if ended["lease-1"] != 1 || live != 1 || logsHold(le) {
		t.Fatalf("live %d attempts %v ended %v", live, attempts, ended)
	}
	t.Logf("attempts %v ended %v live %d", attempts, ended, live)
}

// R3: a Lease answering an id with an error, whose release then fails, is
// retried until released, once, and the box gets nothing.
func TestReview631ErrWithIDReleaseFails(t *testing.T) {
	ctx := context.Background()
	b := &atk{idWithErr: errors.New("half leased"), releaseFails: 1}
	le := newAtkEnv(t, b)
	le.addGrant(okGrant)
	rec := le.ask(le.ctl, leaseAsk(""))
	if rec.Code == http.StatusOK || strings.Contains(rec.Body.String(), leaseSecret) {
		t.Fatalf("ask %d %s", rec.Code, rec.Body)
	}
	m := leaseIssuer(t, le)
	for i := 0; i < 3; i++ {
		dueOld(m)
		m.Tick(ctx)
	}
	live, attempts, ended := b.state()
	t.Logf("answer %d %s; live %d attempts %v ended %v", rec.Code, strings.TrimSpace(rec.Body.String()), live, attempts, ended)
	if live != 0 || ended["lease-1"] != 1 {
		t.Fatalf("lease left held: live %d ended %v", live, ended)
	}
	if strings.Contains(le.everywhere(t, rec.Body.String()), leaseSecret) {
		t.Fatalf("value leaked:\n%s", le.everywhere(t))
	}
}

// R4: a Lease answering an id with an error (release fine) leaves nothing held.
func TestReview631ErrWithIDReleased(t *testing.T) {
	b := &atk{idWithErr: errors.New("half leased")}
	le := newAtkEnv(t, b)
	le.addGrant(okGrant)
	rec := le.ask(le.ctl, leaseAsk(""))
	live, attempts, ended := b.state()
	t.Logf("answer %d; live %d attempts %v ended %v", rec.Code, live, attempts, ended)
	if live != 0 {
		t.Fatalf("old behaviour: lease-1 stays held by the backend until the box ends (live %d)", live)
	}
}

// R5: a panic in Lease at issue answers an error, not a crash.
func TestReview631IssuePanic(t *testing.T) {
	b := &atk{panicLease: true}
	le := newAtkEnv(t, b)
	le.addGrant(okGrant)
	var rec interface{ String() string }
	func() {
		defer func() {
			if r := recover(); r != nil {
				t.Fatalf("panic reached the HTTP handler's caller: %v", r)
			}
		}()
		r := le.ask(le.ctl, leaseAsk(""))
		rec = r.Body
		if r.Code == http.StatusOK {
			t.Fatalf("ok on a panic")
		}
	}()
	if logsHold(le) || strings.Contains(rec.String(), leaseSecret) {
		t.Fatalf("leak: %s\n%s", rec, le.logs)
	}
}

// Typed-nil check against valid backend shapes.
type structLeases struct{ s *atk }

func (b structLeases) Lease(ctx context.Context, r LeaseRequest) (LeaseCredential, error) {
	return b.s.Lease(ctx, r)
}
func (b structLeases) Release(ctx context.Context, id string) error { return b.s.Release(ctx, id) }

type nilSafePtr struct{}

func (*nilSafePtr) Lease(context.Context, LeaseRequest) (LeaseCredential, error) {
	return LeaseCredential{}, errors.New("none")
}
func (*nilSafePtr) Release(context.Context, string) error { return nil }

func TestReview631TypedNilShapes(t *testing.T) {
	bx := Options{BoxExpires: func(context.Context, Box) (time.Time, error) { return time.Time{}, nil }}
	if _, err := newLeaseBackend(structLeases{&atk{}}, bx); err != nil {
		t.Fatalf("zm's shape (struct value) refused: %v", err)
	}
	if _, err := newLeaseBackend(structLeases{nil}, bx); err != nil {
		t.Fatalf("struct holding nil refused: %v", err)
	}
	_, err := newLeaseBackend((*nilSafePtr)(nil), bx)
	t.Logf("nil pointer whose methods never dereference: refused=%v", err != nil)
}

// L1: a backend error text that echoes the value it answered with an id.
func TestReview631ErrTextScrub(t *testing.T) {
	b := &atk{idWithErr: errors.New("half leased " + leaseSecret)}
	le := newAtkEnv(t, b)
	le.addGrant(okGrant)
	rec := le.ask(le.ctl, leaseAsk(""))
	all := le.everywhere(t, rec.Body.String())
	if strings.Contains(rec.Body.String(), leaseSecret) || strings.Contains(all, leaseSecret) {
		t.Fatalf("answer %d: the backend's error text carried the value out", rec.Code)
	}
}

type panicCheck struct{ backend }

func (panicCheck) check(context.Context, Request) (plan, string, error) { panic(leaseSecret) }

func TestReview631SafeCheck(t *testing.T) {
	_, _, err := safeBackend{panicCheck{}}.check(context.Background(), Request{})
	if err == nil || strings.Contains(err.Error(), leaseSecret) {
		t.Fatal(err)
	}
}
