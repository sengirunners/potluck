package runtarget_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/client"
)

// refusedOnce is a rig whose "a" refused request k for room and now has room,
// taking slow seconds, with another acquire holding its queue when busy.
func refusedOnce(t *testing.T, busy bool) (*cancelRig, *client.Client, <-chan error) {
	t.Helper()
	r := detachedRig(t, "full")
	c := r.member("ana")
	if _, err := computeclient.AcquireDetached(r.ctx, c, "a", detachedReq); !computeclient.MadeNothing(err) {
		t.Fatalf("ask 1: %v", err)
	}
	if err := os.Remove(filepath.Join(r.fix, "a", "full")); err != nil {
		t.Fatal(err)
	}
	r.svc.SetDetachedWaits(500*time.Millisecond, 30*time.Second)
	if !busy {
		return r, c, nil
	}
	r.set("a", "slow", "4")
	other := r.start(r.ctx, c, "a", "other")
	r.waitFor("the other acquire", func() bool { return r.creates("a") == 2 })
	return r, c, other
}

// lossy is c, each of its POSTs handed to deliver and its reply lost.
func lossy(r *cancelRig, c *client.Client, posts, reads *atomic.Int32, deliver func(post func())) *client.Client {
	h := r.handler()
	m := client.WithHandler(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.Method != http.MethodPost {
			h.ServeHTTP(w, q)
			reads.Add(1)
			return
		}
		posts.Add(1)
		q = q.Clone(r.ctx)
		deliver(func() { h.ServeHTTP(httptest.NewRecorder(), q) })
		lostReply(w)
	}))
	m.Token, m.Project, m.ProjectFrom = c.Token, c.Project, c.ProjectFrom
	return m
}

// TestDetachedStaleRefusal: an earlier ask of the request was refused and
// that is on record. The next ask's reply is lost: while it is queued, or
// before it even arrives. The old refusal is no answer to it: the caller
// waits for its own and gets the box that ask made.
func TestDetachedStaleRefusal(t *testing.T) {
	for _, late := range []bool{false, true} {
		r, c, other := refusedOnce(t, !late)
		var posts, reads atomic.Int32
		m := lossy(r, c, &posts, &reads, func(post func()) {
			if !late {
				go post()
				time.Sleep(300 * time.Millisecond)
				return
			}
			go func() {
				r.waitFor("a read before it arrives", func() bool { return reads.Load() > 0 })
				post()
			}()
		})
		h, err := computeclient.AcquireDetached(r.ctx, m, "a", detachedReq)
		if err != nil || h.State != "ready" || posts.Load() != 1 {
			t.Errorf("late %t: %+v %v (made nothing: %t), %d posts", late, h, err, computeclient.MadeNothing(err), posts.Load())
		}
		if other != nil {
			if err := <-other; err != nil {
				t.Error(err)
			}
			r.made(3, 0)
		} else {
			r.made(2, 0)
		}
	}
}

// TestDetachedLastAsk: the caller stops (its deadline, or Ctrl-C) after that
// lost reply, before the ask has its turn or arrives at all: unresolved, never
// the old refusal. The box it then makes is there to be read.
func TestDetachedLastAsk(t *testing.T) {
	for name, stop := range map[string]func(ctx context.Context) (context.Context, context.CancelFunc){
		"deadline": func(ctx context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(ctx, 5*time.Second)
		},
		"cancelled": func(ctx context.Context) (context.Context, context.CancelFunc) {
			ctx, cancel := context.WithCancel(ctx)
			time.AfterFunc(5*time.Second, cancel)
			return ctx, cancel
		},
	} {
		t.Run(name, func(t *testing.T) {
			r, c, _ := refusedOnce(t, false)
			var posts, reads atomic.Int32
			arrive, arrived := make(chan struct{}), make(chan struct{})
			m := lossy(r, c, &posts, &reads, func(post func()) {
				go func() { <-arrive; post(); close(arrived) }()
			})
			ctx, cancel := stop(r.ctx)
			defer cancel()
			_, err := computeclient.AcquireDetached(ctx, m, "a", detachedReq)
			u := unresolved(t, err)
			if u.Outcome == computeapi.AcquireOutcomeRefused || reads.Load() == 0 || ctx.Err() == nil {
				t.Errorf("%+v, %d reads", u, reads.Load())
			}
			close(arrive)
			<-arrived
			if p := r.settles(c); p.Outcome != computeapi.AcquireOutcomeReady || posts.Load() != 1 {
				t.Errorf("%+v, %d posts", p, posts.Load())
			}
			r.made(2, 0)
		})
	}
}
