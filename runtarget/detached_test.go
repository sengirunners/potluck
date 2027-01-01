package runtarget_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/ids"
)

// A detached acquire (detached.go). Every case counts the acquires its driver
// was sent, the daemon's own retries among them.

var detachedReq = computeapi.AcquireRunTargetRequest{RequestID: "k", TTLS: 600}

func detachedRig(t *testing.T, files ...string) *cancelRig {
	r := newCancelRig(t, map[string]rigDriver{"a": {wrap: counting}, "b": {wrap: counting}})
	r.svc.SetAcquireLimit(20 * time.Second)
	r.svc.SetDetachedWaits(500*time.Millisecond, 3*time.Second)
	for _, f := range files {
		name, v, _ := strings.Cut(f, "=")
		r.set("a", name, v)
	}
	return r
}

func (r *cancelRig) read(c *client.Client, target string) computeapi.RunTargetAcquireProgress {
	r.t.Helper()
	p, err := computeclient.RunTargetAcquireProgress(r.ctx, c, target, "k", "")
	if err != nil {
		r.t.Fatalf("read on %s: %v", target, err)
	}
	return p
}

// settles reads until the acquire is no longer pending.
func (r *cancelRig) settles(c *client.Client) computeapi.RunTargetAcquireProgress {
	r.t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
		if p := r.read(c, "a"); p.Outcome != computeapi.AcquireOutcomePending {
			return p
		}
	}
	r.t.Fatal("still pending")
	return computeapi.RunTargetAcquireProgress{}
}

func (r *cancelRig) made(a, b int) {
	r.t.Helper()
	if x, y := r.creates("a"), r.creates("b"); x != a || y != b {
		r.t.Errorf("drivers were sent %d and %d acquires, want %d and %d", x, y, a, b)
	}
}

func outcome(t *testing.T, p computeapi.RunTargetAcquireProgress, err error, want string) {
	t.Helper()
	if err != nil || p.Outcome != want {
		t.Fatalf("%+v %v, want %s", p, err, want)
	}
}

// unresolved checks err is one no caller can take for "nothing was made".
func unresolved(t *testing.T, err error) *computeclient.Unresolved {
	t.Helper()
	var u *computeclient.Unresolved
	var e *api.Error
	if !errors.As(err, &u) || errors.As(err, &e) || computeclient.MadeNothing(err) || computeapi.NotBegun(err) {
		t.Fatalf("want unresolved: %v", err)
	}
	return u
}

func TestDetachedSlowGrant(t *testing.T) {
	r := detachedRig(t, "slow=4")
	c := r.through("ana", 2*time.Second)
	start := time.Now()
	p, err := computeclient.StartDetachedAcquire(r.ctx, c, "a", ids.New(), detachedReq)
	outcome(t, p, err, computeapi.AcquireOutcomePending)
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("acknowledged after %s", d)
	}
	// Delayed copies, while it runs and after: answered from the record.
	p, err = computeclient.StartDetachedAcquire(r.ctx, c, "a", ids.New(), detachedReq)
	outcome(t, p, err, computeapi.AcquireOutcomePending)
	p = r.settles(c)
	if p.Outcome != computeapi.AcquireOutcomeReady || p.Result == nil || p.Result.State != "ready" || !strings.HasPrefix(p.Result.Handle, "box:a/") {
		t.Fatalf("%+v", p)
	}
	again, err := computeclient.AcquireDetached(r.ctx, c, "a", detachedReq)
	if err != nil || again.Handle != p.Result.Handle {
		t.Errorf("%+v %v", again, err)
	}
	other := detachedReq
	other.TTLS = 700
	if _, err := computeclient.StartDetachedAcquire(r.ctx, c, "a", ids.New(), other); !api.IsCode(err, api.CodeConflict) {
		t.Errorf("another request under the id: %v", err)
	}
	if _, err := computeclient.AcquireRunTarget(r.ctx, c, "a", detachedReq); !api.IsCode(err, api.CodeConflict) {
		t.Errorf("the plain acquire under the id: %v", err)
	}
	r.made(1, 0)
}

// TestDetachedLostReply: the POST's answer never comes (a 524 before the
// acknowledgement, or a reply dropped after it); one POST, one box.
func TestDetachedLostReply(t *testing.T) {
	for _, drop := range []bool{false, true} {
		r := detachedRig(t, "slow=7")
		var posts atomic.Int32
		m := r.member("ana")
		h := r.handler()
		if !drop { // cut off while the daemon has recorded it and not acknowledged
			r.svc.SetDetachedWaits(20*time.Second, 30*time.Second)
			h = tunnel{h, 5 * time.Second}
		}
		c := client.WithHandler(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
			if q.Method != http.MethodPost {
				h.ServeHTTP(w, q)
				return
			}
			posts.Add(1)
			if !drop {
				h.ServeHTTP(w, q)
				return
			}
			h.ServeHTTP(httptest.NewRecorder(), q)
			lostReply(w)
		}))
		c.Token, c.Project, c.ProjectFrom = m.Token, m.Project, m.ProjectFrom
		got, err := computeclient.AcquireDetached(r.ctx, c, "a", detachedReq)
		if err != nil || got.State != "ready" || posts.Load() != 1 {
			t.Errorf("drop %t: %+v %v, %d posts", drop, got, err, posts.Load())
		}
		r.made(1, 0)
	}
}

// lostReply answers as a proxy that lost the reply does.
func lostReply(w http.ResponseWriter) {
	w.Header().Set(api.HeaderProtocol, api.WireProtocol)
	w.WriteHeader(http.StatusBadGateway)
}

// TestDetachedUnknown: the driver made a box and its answer was lost, or it
// may have. Whatever list says, the request stays known and is never ready,
// never refused and never sent again: not by the daemon, a repeat, a cancel
// that cannot stand, the sweep, or on another binding.
func TestDetachedUnknown(t *testing.T) {
	for name, files := range map[string][]string{
		"answer lost, found by list": {"lose"},
		"answer lost, blank list":    {"lose", "blank"},
		"answer lost, failed list":   {"lose", "nolist"},
		"timed out, blank list":      {"slow=4", "blank"},
		"timed out, failed list":     {"slow=4", "nolist"},
	} {
		t.Run(name, func(t *testing.T) {
			r := detachedRig(t, files...)
			r.svc.SetAcquireLimit(time.Second)
			c := r.member("ana")
			_, err := computeclient.AcquireDetached(r.ctx, c, "a", detachedReq)
			u := unresolved(t, err)
			if found := name == "answer lost, found by list"; found != (u.Handle != "") {
				t.Errorf("handle %q", u.Handle)
			}
			check := func(when string) {
				t.Helper()
				_, err := computeclient.AcquireDetached(r.ctx, c, "a", detachedReq)
				unresolved(t, err)
				if _, err := computeclient.StartDetachedAcquire(r.ctx, c, "b", ids.New(), detachedReq); !api.IsCode(err, api.CodeConflict) {
					t.Errorf("%s: on another binding: %v", when, err)
				}
				r.made(1, 0)
			}
			check("after")
			r.svc.SetNow(func() time.Time { return time.Now().Add(9 * time.Minute) })
			r.svc.Sweep(r.ctx)
			check("swept")
			r.restart()
			c = r.member("ana")
			check("restarted")
		})
	}
}

// TestDetachedCancel: a cancel does not make the id free to ask again, whether
// the driver says it stood or that the box was made.
func TestDetachedCancel(t *testing.T) {
	for _, files := range [][]string{{"lose", "blank"}, {"lose", "blank", "amnesia"}} {
		r := detachedRig(t, files...)
		c := r.member("ana")
		_, err := computeclient.AcquireDetached(r.ctx, c, "a", detachedReq)
		unresolved(t, err)
		if got, err := computeclient.CancelRunTargetAcquire(r.ctx, c, "a", "k", ""); err != nil || got.Cancelled != (len(files) == 3) {
			t.Errorf("cancel %+v %v", got, err)
		}
		r.svc.SetNow(func() time.Time { return time.Now().Add(10 * time.Minute) })
		r.svc.Sweep(r.ctx)
		r.svc.Sweep(r.ctx)
		_, err = computeclient.AcquireDetached(r.ctx, c, "a", detachedReq)
		unresolved(t, err)
		if _, err := computeclient.StartDetachedAcquire(r.ctx, c, "b", ids.New(), detachedReq); !api.IsCode(err, api.CodeConflict) {
			t.Errorf("elsewhere: %v", err)
		}
		r.made(1, 0)
	}
}

// TestDetachedCancelInFlight: cancelled while its driver works: cancelled,
// kept, and not asked again.
func TestDetachedCancelInFlight(t *testing.T) {
	r := detachedRig(t)
	r.closeGate(true)
	c := r.member("ana")
	p, err := computeclient.StartDetachedAcquire(r.ctx, c, "a", ids.New(), detachedReq)
	outcome(t, p, err, computeapi.AcquireOutcomePending)
	got, err := computeclient.CancelRunTargetAcquire(r.ctx, c, "a", "k", "")
	if err != nil || !got.Cancelled {
		t.Fatalf("cancel %+v %v", got, err)
	}
	r.closeGate(false)
	if p := r.settles(c); p.Outcome != computeapi.AcquireOutcomeCancelled {
		t.Errorf("%+v", p)
	}
	_, err = computeclient.AcquireDetached(r.ctx, c, "a", detachedReq)
	unresolved(t, err)
	r.made(1, 0)
}

// TestDetachedOtherCaller: another caller, another target and no token learn
// nothing of a request.
func TestDetachedOtherCaller(t *testing.T) {
	r := detachedRig(t, "slow=2")
	ana, bo := r.member("ana"), r.member("bo")
	p, err := computeclient.StartDetachedAcquire(r.ctx, ana, "a", ids.New(), detachedReq)
	outcome(t, p, err, computeapi.AcquireOutcomePending)
	check := func() {
		t.Helper()
		if p, err := computeclient.RunTargetAcquireProgress(r.ctx, bo, "a", "k", ""); !api.IsCode(err, api.CodeNotFound) {
			t.Errorf("bo reads %+v %v", p, err)
		}
		if p, err := computeclient.RunTargetAcquireProgress(r.ctx, bo, "a", "k", "ana"); err == nil {
			t.Errorf("bo reads as ana %+v", p)
		}
		if p, err := computeclient.RunTargetAcquireProgress(r.ctx, ana, "b", "k", ""); !api.IsCode(err, api.CodeNotFound) {
			t.Errorf("on the other target %+v %v", p, err)
		}
		tok, err := r.owner.MintToken(r.ctx, api.MintTokenRequest{As: "ana", Project: "acme", Role: "guest"})
		if err != nil {
			t.Fatal(err)
		}
		ro := r.network()
		ro.Token, ro.Project, ro.ProjectFrom = tok.Secret, "acme", "flag"
		if p, err := computeclient.RunTargetAcquireProgress(r.ctx, ro, "a", "k", ""); err != nil || p.Outcome == "" {
			t.Errorf("ana's own read-only token: %+v %v", p, err)
		}
		if _, err := computeclient.StartDetachedAcquire(r.ctx, ro, "a", ids.New(), detachedReq); !api.IsCode(err, api.CodeForbidden) {
			t.Errorf("a read-only token acquires: %v", err)
		}
		none := r.network()
		none.Project, none.ProjectFrom = "acme", "flag"
		if p, err := computeclient.RunTargetAcquireProgress(r.ctx, none, "a", "k", ""); err == nil {
			t.Errorf("no token reads %+v", p)
		}
	}
	check()
	if p := r.settles(ana); p.Outcome != computeapi.AcquireOutcomeReady {
		t.Fatalf("%+v", p)
	}
	check()
	r.made(1, 0)
}

// TestDetachedRestart: the daemon restarts while the driver works, and after
// the box was made.
func TestDetachedRestart(t *testing.T) {
	t.Run("while it works", func(t *testing.T) {
		r := detachedRig(t, "slow=3")
		p, err := computeclient.StartDetachedAcquire(r.ctx, r.member("ana"), "a", ids.New(), detachedReq)
		outcome(t, p, err, computeapi.AcquireOutcomePending)
		r.restart()
		c := r.member("ana")
		for range 2 { // while the old call's driver still runs, and after it
			if p := r.read(c, "a"); p.Outcome != computeapi.AcquireOutcomeUnknown {
				t.Errorf("%+v", p)
			}
			_, err = computeclient.AcquireDetached(r.ctx, c, "a", detachedReq)
			unresolved(t, err)
			time.Sleep(4 * time.Second)
		}
		r.made(1, 0)
	})
	t.Run("once made", func(t *testing.T) {
		r := detachedRig(t)
		req := detachedReq
		req.Placement = &computeapi.BoxPlacement{ImageDigest: refPin[strings.Index(refPin, "@")+1:]}
		h, err := computeclient.AcquireDetached(r.ctx, r.member("ana"), "a", req)
		if err != nil {
			t.Fatal(err)
		}
		r.restart()
		c := r.member("ana") // another worker, that only has the id
		p := r.read(c, "a")
		if p.Outcome != computeapi.AcquireOutcomeReady || p.Result == nil || p.Result.Handle != h.Handle ||
			p.Result.Placement == nil || *p.Result.Placement != *h.Placement {
			t.Errorf("%+v, want %+v", p.Result, h)
		}
		if _, err := computeclient.ReleaseRunTarget(r.ctx, c, "a", h.Handle[len("box:a/"):]); err != nil {
			t.Fatal(err)
		}
		if p := r.read(c, "a"); p.Outcome != computeapi.AcquireOutcomeEnded {
			t.Errorf("%+v", p)
		}
		r.made(1, 0)
	})
}

// TestDetachedFull: a driver with no room refuses as it does the plain
// acquire, quickly or after the acknowledgement; the refusal is kept over a
// restart, and the walk goes on to the next binding with the same id.
func TestDetachedFull(t *testing.T) {
	for _, files := range [][]string{{"full"}, {"full", "slow=2"}} {
		r := detachedRig(t, files...)
		c := r.member("ana")
		_, err := computeclient.AcquireDetached(r.ctx, c, "a", detachedReq)
		no, ok := computeapi.NoRoom(err)
		if !ok || no.RetryS != 30 || no.On != "a" || !computeclient.MadeNothing(err) {
			t.Fatalf("%v", err)
		}
		r.made(1, 0)
		r.restart()
		c = r.member("ana")
		p := r.read(c, "a")
		if _, ok := computeapi.NoRoom(p.Refusal); p.Outcome != computeapi.AcquireOutcomeRefused || !ok {
			t.Errorf("%+v", p)
		}
		h, err := computeclient.AcquireDetached(r.ctx, c, "b", detachedReq)
		if err != nil || !strings.HasPrefix(h.Handle, "box:b/") {
			t.Errorf("%+v %v", h, err)
		}
		if _, err := computeclient.StartDetachedAcquire(r.ctx, c, "a", ids.New(), detachedReq); !api.IsCode(err, api.CodeConflict) {
			t.Errorf("a late copy once b holds it: %v", err)
		}
		r.made(1, 1)
	}
}

// TestDetachedWalk: AcquireBox with Detached passes a full binding and takes
// the next, one acquire each.
func TestDetachedWalk(t *testing.T) {
	r := detachedRig(t, "full", "slow=1")
	target, h, err := computeclient.AcquireBox(r.ctx, r.member("ana"), computeclient.BoxWant{Detached: true}, detachedReq, nil)
	if err != nil || target != "b" || !strings.HasPrefix(h.Handle, "box:b/") {
		t.Errorf("%s %+v %v", target, h, err)
	}
	if r.creates("a") > 1 || r.creates("b") != 1 {
		r.made(1, 1)
	}
}

// TestDetachedHandlesMax: the binding's cap holds, and what it refuses asks
// no driver.
func TestDetachedHandlesMax(t *testing.T) {
	r := detachedRig(t)
	if _, err := computeclient.BindRunTarget(r.ctx, r.owner, computeapi.BindRunTargetRequest{Target: computeapi.RunTarget{Name: "one", Driver: "a", Kind: "box",
		Isolation: "ephemeral", Images: []string{refPin}, HandlesMax: 1}}); err != nil {
		t.Fatal(err)
	}
	c := r.member("ana")
	if _, err := computeclient.AcquireDetached(r.ctx, c, "one", detachedReq); err != nil {
		t.Fatal(err)
	}
	second := detachedReq
	second.RequestID = "k2"
	_, err := computeclient.AcquireDetached(r.ctx, c, "one", second)
	if why, _ := computeapi.RefusedBeforeRecord(err); why != computeapi.RefusedHandlesMax {
		t.Errorf("%v", err)
	}
	r.made(1, 0)
}

// TestDetachedQueued: one still behind another acquire is never acknowledged:
// it is given up, unrecorded, and its turn then asks no driver.
func TestDetachedQueued(t *testing.T) {
	r := detachedRig(t, "slow=5")
	c := r.member("ana")
	first := r.start(r.ctx, c, "a", "first")
	for r.creates("a") == 0 {
		time.Sleep(20 * time.Millisecond)
	}
	r.svc.SetDetachedWaits(200*time.Millisecond, time.Second)
	_, err := computeclient.StartDetachedAcquire(r.ctx, c, "a", ids.New(), detachedReq)
	if !computeapi.NotBegun(err) || computeclient.MadeNothing(err) {
		t.Fatalf("%v", err)
	}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	for end := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) { // its turn comes, and it leaves
		p, err := computeclient.RunTargetAcquireProgress(r.ctx, c, "a", "k", "")
		if api.IsCode(err, api.CodeNotFound) {
			break
		}
		if p.Outcome != "" || time.Now().After(end) {
			t.Fatalf("%+v %v", p, err)
		}
	}
	r.made(1, 0)
	r.svc.SetDetachedWaits(time.Second, 30*time.Second)
	r.set("a", "slow", "0")
	if _, err := computeclient.AcquireDetached(r.ctx, c, "a", detachedReq); err != nil { // the same id, asked anew
		t.Error(err)
	}
	r.made(2, 0)
}

// TestDetachedScope: what it does not take is refused with nothing asked.
func TestDetachedScope(t *testing.T) {
	r := detachedRig(t)
	for name, f := range map[string]func(*computeapi.AcquireRunTargetRequest){
		"deps": func(q *computeapi.AcquireRunTargetRequest) { q.DepsWaitS = new(int) },
		"base": func(q *computeapi.AcquireRunTargetRequest) { q.Base = &computeapi.BoxBase{Repo: "x"} },
		"db":   func(q *computeapi.AcquireRunTargetRequest) { q.Database = "x" },
		"jit":  func(q *computeapi.AcquireRunTargetRequest) { q.JITConfig = "x" },
	} {
		q := detachedReq
		f(&q)
		if _, err := computeclient.AcquireDetached(r.ctx, r.member("ana"), "a", q); !api.IsCode(err, api.CodeBadRequest) {
			t.Errorf("%s: %v", name, err)
		}
	}
	r.made(0, 0)
}

// TestDetachedOldDaemon: a daemon without the route makes nothing and says so;
// the plain acquire is not sent in its place.
func TestDetachedOldDaemon(t *testing.T) {
	r := detachedRig(t)
	m, h := r.member("ana"), r.handler()
	var posts atomic.Int32
	c := client.WithHandler(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Method == http.MethodPost {
			posts.Add(1)
			q = q.Clone(q.Context())
			q.URL.Path = strings.Replace(q.URL.Path, "/acquires", "/nosuch", 1)
		}
		h.ServeHTTP(w, q)
	}))
	c.Token, c.Project, c.ProjectFrom = m.Token, m.Project, m.ProjectFrom
	_, err := computeclient.AcquireDetached(r.ctx, c, "a", detachedReq)
	if !api.IsCode(err, api.CodeNotImplemented) || posts.Load() != 1 {
		t.Errorf("%v, %d posts", err, posts.Load())
	}
	r.made(0, 0)
}

// TestDetachedNeverArrived: the POST and every read fail: unresolved, sent once.
func TestDetachedNeverArrived(t *testing.T) {
	var posts atomic.Int32
	c := client.WithHandler(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Method == http.MethodPost {
			posts.Add(1)
		}
		lostReply(w)
	}))
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err := computeclient.AcquireDetached(ctx, c, "a", detachedReq)
	unresolved(t, err)
	if posts.Load() != 1 {
		t.Errorf("%d posts", posts.Load())
	}
}

// TestDetachedLent: a box another machine lends, through the same route: one
// acquire reaches the host's driver, answered late or lost.
func TestDetachedLent(t *testing.T) {
	for _, lose := range []bool{false, true} {
		dir := t.TempDir()
		calls := filepath.Join(dir, "calls")
		rp := newRelayPairWrapped(t, func(drv string) string {
			step := fmt.Sprintf(`case "$in" in *'"verb":"acquire"'*) echo acquire >>%q; sleep 2; if %t; then echo garbage; exit 1; fi ;; esac`, calls, lose)
			return inFront(t, drv, step)
		})
		rp.svc.SetDetachedWaits(300*time.Millisecond, 3*time.Second)
		p, err := computeclient.StartDetachedAcquire(context.Background(), rp.owner, lent, ids.New(), detachedReq)
		outcome(t, p, err, computeapi.AcquireOutcomePending)
		h, err := computeclient.AcquireDetached(context.Background(), rp.owner, lent, detachedReq)
		if lose {
			unresolved(t, err)
			_, err = computeclient.AcquireDetached(context.Background(), rp.owner, lent, detachedReq)
			unresolved(t, err)
		} else if err != nil || !strings.HasPrefix(h.Handle, "box:"+lent+"/") {
			t.Errorf("%+v %v", h, err)
		}
		if b, _ := os.ReadFile(calls); strings.Count(string(b), "acquire") != 1 {
			t.Errorf("lose %t: the host's driver was sent %q", lose, b)
		}
	}
}
