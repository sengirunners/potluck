package runtarget_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/ids"
	"github.com/sengirunners/potluck/protocol"
	"github.com/sengirunners/potluck/roomwait"
	"github.com/sengirunners/potluck/runtarget"
)

// The queue of one target, longer than a detached ask may wait in it.

// order is the request_ids a's driver was asked for, in order.
func (r *cancelRig) order() []string {
	b, _ := os.ReadFile(filepath.Join(r.fix, "a", "ids"))
	return strings.Fields(string(b))
}

func times(ids []string, id string) (n int) {
	for _, x := range ids {
		if x == id {
			n++
		}
	}
	return n
}

// keepBusy keeps n other callers' acquires on a at all times, until stop.
func (r *cancelRig) keepBusy(ctx context.Context, n int) {
	for i := range n {
		o := r.member(fmt.Sprintf("o%d", i))
		go func() {
			for k := 0; ctx.Err() == nil; k++ {
				if _, err := computeclient.AcquireRunTarget(ctx, o, "a", computeapi.AcquireRunTargetRequest{RequestID: fmt.Sprintf("o%d-%d", i, k), TTLS: 600}); err != nil {
					time.Sleep(50 * time.Millisecond)
				}
			}
		}()
	}
	r.waitFor("a busy queue", func() bool { return r.creates("a") >= 2 })
}

// TestDetachedBusyQueue: three callers keep the target starting boxes, so its
// queue is always longer than an ask may wait. --wait gets its box in the
// queue's order, as the plain acquire would: one driver acquire, over many
// asks. (1/30 scale: the 60 s limit is 2 s, a 30 s start 1 s.)
func TestDetachedBusyQueue(t *testing.T) {
	r := detachedRig(t, "slow=1")
	r.svc.SetDetachedWaits(300*time.Millisecond, 2*time.Second)
	c := r.member("ana")
	ctx, stop := context.WithTimeout(r.ctx, time.Minute)
	defer stop()
	r.keepBusy(ctx, 3)
	before, asks := len(r.order()), 0
	w := roomwait.Wait{For: 40 * time.Second, Sleep: func(ctx context.Context, d time.Duration) error { return roomwait.Sleep(ctx, d/30) }}
	err := w.Do(ctx, func(ctx context.Context) error {
		asks++
		_, err := computeclient.AcquireDetached(ctx, c, "a", detachedReq)
		return err
	})
	ids := r.order()
	at := slices.Index(ids, "k")
	if err != nil || asks < 2 || times(ids, "k") != 1 || at-before > 5 {
		t.Errorf("%v after %d asks; %d driver acquires of it, %d others first", err, asks, times(ids, "k"), at-before)
	}
	t.Logf("%d asks, %d others first", asks, at-before)
}

// queuedRig is a rig with "first" at a's driver for some seconds, and the
// ask k given up behind it: attempt one, unrecorded.
func queuedRig(t *testing.T) (r *cancelRig, c *client.Client, one string) {
	t.Helper()
	r = detachedRig(t, "slow=8")
	c = r.member("ana")
	r.start(r.ctx, r.member("bo"), "a", "first")
	r.waitFor("first at the driver", func() bool { return len(r.order()) == 1 })
	r.svc.SetDetachedWaits(200*time.Millisecond, time.Second)
	one = ids.New()
	_, err := computeclient.StartDetachedAcquire(r.ctx, c, "a", one, detachedReq)
	if _, ok := computeapi.NotRecorded(err); !ok {
		t.Fatalf("%v", err)
	}
	r.set("a", "slow", "0")
	r.svc.SetDetachedWaits(200*time.Millisecond, 30*time.Second)
	return r, c, one
}

// behind starts another caller's acquire rid and waits until it is queued.
func (r *cancelRig) behind(rid string) <-chan error {
	cy := r.member("cy")
	ch := r.start(r.ctx, cy, "a", rid)
	r.waitFor(rid+" queued", func() bool {
		p, err := computeclient.RunTargetAcquireProgress(r.ctx, cy, "a", rid, "")
		return err == nil && p.Phase == protocol.AcquirePhaseQueued
	})
	time.Sleep(100 * time.Millisecond) // from that to the lock
	if n := len(r.order()); n != 1 {
		r.t.Fatalf("too slow a machine: %d starts already", n)
	}
	return ch
}

// TestDetachedKeepsPlace: asked again in time, a given-up ask is served where
// it stood: after those before it, before those that came since. Another
// token of the same person, or another request, is not.
func TestDetachedKeepsPlace(t *testing.T) {
	for name, x := range map[string]struct {
		change func(r *cancelRig, c *client.Client, req *computeapi.AcquireRunTargetRequest) *client.Client
		want   string
	}{
		"the same": {func(_ *cancelRig, c *client.Client, _ *computeapi.AcquireRunTargetRequest) *client.Client { return c }, "first k second"},
		"another token": {func(r *cancelRig, _ *client.Client, _ *computeapi.AcquireRunTargetRequest) *client.Client {
			return r.member("ana")
		}, "first second k"},
		"another request": {func(_ *cancelRig, c *client.Client, q *computeapi.AcquireRunTargetRequest) *client.Client {
			q.TTLS = 700
			return c
		}, "first second k"},
	} {
		t.Run(name, func(t *testing.T) {
			r, c, _ := queuedRig(t)
			second := r.behind("second")
			req := detachedReq
			h, err := computeclient.AcquireDetached(r.ctx, x.change(r, c, &req), "a", req)
			if err != nil || h.State != "ready" {
				t.Errorf("%+v %v", h, err)
			}
			if err := <-second; err != nil {
				t.Error(err)
			}
			// A new worker asks for the target's lock as the old one leaves it, and
			// a sync.Mutex may give it that before the next waiter: either order.
			// TestDetachedPlaceIsTheCallersOwn checks that it is a new worker.
			if got := strings.Join(r.order(), " "); got != x.want && (name == "the same" || got != "first k second") {
				t.Errorf("the driver was asked %q, want %q", got, x.want)
			}
		})
	}
}

// TestDetachedPlaceLapses: nobody asks again (--wait 0, or a wait that
// ended), or only a second delivery of the attempt given up arrives: when its
// turn comes no driver is asked. So too after a cancel, whoever asks.
func TestDetachedPlaceLapses(t *testing.T) {
	for _, how := range []string{"--wait 0", "deadline", "cancelled caller", "delivered again", "cancel"} {
		t.Run(how, func(t *testing.T) {
			r, c, one := queuedRig(t)
			second := r.behind("second")
			switch how {
			case "deadline", "cancelled caller": // it takes its place again, and then goes away
				ctx, cancel := context.WithTimeout(r.ctx, 500*time.Millisecond)
				if how != "deadline" {
					ctx, cancel = context.WithCancel(r.ctx)
					time.AfterFunc(500*time.Millisecond, cancel)
				}
				_, err := computeclient.AcquireDetached(ctx, c, "a", detachedReq)
				cancel()
				unresolved(t, err)
			case "delivered again":
				_, err := computeclient.StartDetachedAcquire(r.ctx, c, "a", one, detachedReq)
				if _, ok := computeapi.NotRecorded(err); !ok {
					t.Errorf("%v", err)
				}
			case "cancel":
				if got, err := computeclient.CancelRunTargetAcquire(r.ctx, c, "a", "k", ""); err != nil || !got.Cancelled {
					t.Fatalf("%+v %v", got, err)
				}
				p, err := computeclient.StartDetachedAcquire(r.ctx, c, "a", ids.New(), detachedReq)
				for err == nil && p.Outcome == computeapi.AcquireOutcomePending {
					p = r.settles(c)
				}
				outcome(t, p, err, computeapi.AcquireOutcomeCancelled)
			}
			if err := <-second; err != nil {
				t.Error(err)
			}
			if got := strings.Join(r.order(), " "); got != "first second" {
				t.Errorf("the driver was asked %q", got)
			}
		})
	}
}

// TestDetachedPlaceLostReply: the ask that took the place loses its reply, or
// is delayed until after that place lapsed: one POST, one driver acquire, and
// the caller learns of its box by reading.
func TestDetachedPlaceLostReply(t *testing.T) {
	for _, late := range []bool{false, true} {
		r, c, _ := queuedRig(t)
		second := r.behind("second")
		var posts, reads atomic.Int32
		m := lossy(r, c, &posts, &reads, func(post func()) {
			go func() {
				if late {
					r.waitFor("second at the driver", func() bool { return len(r.order()) == 2 })
				}
				post()
			}()
			time.Sleep(300 * time.Millisecond)
		})
		h, err := computeclient.AcquireDetached(r.ctx, m, "a", detachedReq)
		if err != nil || h.State != "ready" || posts.Load() != 1 || reads.Load() == 0 {
			t.Errorf("late %t: %+v %v, %d posts, %d reads", late, h, err, posts.Load(), reads.Load())
		}
		if err := <-second; err != nil {
			t.Error(err)
		}
		want := "first k second"
		if late {
			want = "first second k"
		}
		if got := strings.Join(r.order(), " "); got != want {
			t.Errorf("late %t: the driver was asked %q", late, got)
		}
	}
}

// TestDetachedPlaceStaleRefusal: with an older refusal of k on record, an ask
// that took a given-up one's place is never answered it, nor has the refused
// attempt, arriving again in that place, the driver asked.
func TestDetachedPlaceStaleRefusal(t *testing.T) {
	for _, again := range []bool{false, true} {
		r, c, other := refusedOnce(t, true)
		refused := r.read(c, "a").Attempt
		r.svc.SetDetachedWaits(200*time.Millisecond, time.Second)
		_, err := computeclient.StartDetachedAcquire(r.ctx, c, "a", ids.New(), detachedReq)
		if _, ok := computeapi.NotRecorded(err); !ok {
			t.Fatalf("%v", err)
		}
		r.set("a", "slow", "0")
		r.svc.SetDetachedWaits(200*time.Millisecond, 30*time.Second)
		if again {
			p, err := computeclient.StartDetachedAcquire(r.ctx, c, "a", refused, detachedReq)
			outcome(t, p, err, computeapi.AcquireOutcomeRefused)
			if p.Attempt != refused {
				t.Errorf("%+v", p)
			}
		} else {
			var posts, reads atomic.Int32
			m := lossy(r, c, &posts, &reads, func(post func()) { go post(); time.Sleep(200 * time.Millisecond) })
			if h, err := computeclient.AcquireDetached(r.ctx, m, "a", detachedReq); err != nil || h.State != "ready" {
				t.Errorf("%+v %v", h, err)
			}
		}
		if err := <-other; err != nil {
			t.Error(err)
		}
		want := "k other k"
		if again {
			want = "k other"
		}
		if got := strings.Join(r.order(), " "); got != want {
			t.Errorf("again %t: the driver was asked %q", again, got)
		}
	}
}

// TestDetachedPlaceTwoAsks: two asks of k at once after the given-up one are
// one turn and one box.
func TestDetachedPlaceTwoAsks(t *testing.T) {
	r, c, _ := queuedRig(t)
	got := make(chan string, 2)
	for range 2 {
		go func() {
			h, err := computeclient.AcquireDetached(r.ctx, c, "a", detachedReq)
			got <- fmt.Sprint(h.Handle, err)
		}()
	}
	a, b := <-got, <-got
	if a != b || !strings.HasPrefix(a, "box:a/") || times(r.order(), "k") != 1 {
		t.Errorf("%s, %s, driver asked %q", a, b, r.order())
	}
}

// TestDetachedLastCallersLeave: two callers of one queued ask go away. At
// the same instant, each still sees the other waiting and neither gives the
// ask up, yet nobody wants its box: when its turn comes no driver is asked.
// So too when they go one after the other; while one stays, it is served.
func TestDetachedLastCallersLeave(t *testing.T) {
	for how, want := range map[string]string{"together": "first", "in turn": "first", "one stays": "first k"} {
		t.Run(how, func(t *testing.T) {
			r := detachedRig(t, "slow=4")
			r.svc.SetDetachedWaits(200*time.Millisecond, 30*time.Second)
			c := r.member("ana")
			first := r.start(r.ctx, r.member("bo"), "a", "first")
			r.waitFor("first at the driver", func() bool { return len(r.order()) == 1 })
			ctx, cancel := context.WithCancel(r.ctx)
			defer cancel()
			gone := make(chan error, 1)
			go func() {
				_, err := computeclient.StartDetachedAcquire(ctx, c, "a", ids.New(), detachedReq)
				gone <- err
			}()
			var other *runtarget.DetachedCaller
			r.waitFor("k queued, and joined", func() (ok bool) { other, ok = r.svc.JoinDetached("k"); return ok })
			if how == "together" && other.GiveUp() {
				t.Fatal("given up with another caller waiting")
			}
			cancel()
			if err := <-gone; err == nil {
				t.Fatal("it was answered")
			}
			r.waitFor("its leaving", func() bool { return other.Callers() == 1 })
			if how == "in turn" && !other.GiveUp() {
				t.Error("not given up by its last caller")
			}
			if how != "one stays" {
				other.Left()
			}
			if n := len(r.order()); n != 1 {
				t.Fatalf("too slow a machine: %d starts already", n)
			}
			r.set("a", "slow", "0")
			if err := <-first; err != nil {
				t.Fatal(err)
			}
			if how == "one stays" {
				if p := r.settles(c); p.Outcome != computeapi.AcquireOutcomeReady {
					t.Errorf("%+v", p)
				}
				other.Left()
			} else if h, err := computeclient.AcquireDetached(r.ctx, c, "b", detachedReq); err != nil || !strings.HasPrefix(h.Handle, "box:b/") {
				t.Errorf("the id, free again, on b: %+v %v", h, err) // behind k's worker: that is done now
			}
			if got := strings.Join(r.order(), " "); got != want {
				t.Errorf("the driver was asked %q, want %q", got, want)
			}
		})
	}
}
