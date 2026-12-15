package runtarget_test

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/protocol"
)

func (r *placementRig) withoutCancel() {
	d := &r.ads[0].Describe
	d.Capabilities = slices.DeleteFunc(slices.Clone(d.Capabilities), func(c string) bool { return c == protocol.CapAcquireProgress })
}

// Even without cancel, a driver can list the box it made before the
// connection broke. An unrelated acquire may keep the binding busy until
// long after that first failure. Do not wait behind it or acquire again.
func TestRecoverAfterBusyBinding(t *testing.T) {
	for _, name := range []string{"unsupported", "old-host", "supported"} {
		t.Run(name, func(t *testing.T) {
			r := newPlacementRig(t, true)
			if name == "unsupported" {
				r.withoutCancel()
			}
			r.pins(t, refPin)
			r.cutAcquire(true)
			if _, err := r.acquire("lost", "", nil); err == nil {
				t.Fatal("expected lost answer")
			}

			busy, resume := make(chan struct{}), make(chan struct{})
			r.cut = func(verb string) (bool, error) {
				switch verb {
				case "acquire":
					close(busy)
					<-resume
				case "cancel":
					switch name {
					case "unsupported":
						t.Error("sent cancel to an unsupported driver")
					case "old-host":
						return false, api.Errorf(api.CodeBadRequest, "run target verb %q is not relayed", verb)
					}
				}
				return false, nil
			}
			done := make(chan error, 1)
			go func() {
				h, err := r.acquire("other", "", nil)
				if err == nil {
					_, err = computeclient.ReleaseRunTarget(context.Background(), r.rp.owner, lent, idOf(h.Handle))
				}
				done <- err
			}()
			select {
			case <-busy:
			case err := <-done:
				t.Fatalf("unrelated acquire did not block: %v", err)
			case <-time.After(5 * time.Second):
				close(resume)
				t.Fatal("waiting for unrelated acquire")
			}
			ctx, stop := context.WithTimeout(context.Background(), 3*time.Second)
			busyCancel, err := computeclient.CancelRunTargetAcquire(ctx, r.rp.owner, lent, "lost", "")
			stop()
			close(resume)
			if name == "supported" {
				if err != nil || busyCancel.State != protocol.AcquireReady || busyCancel.Handle != "" || busyCancel.Cancelled {
					t.Errorf("busy binding: %+v %v, want ready without a handle", busyCancel, err)
				}
			} else if !api.IsCode(err, api.CodeNotImplemented) {
				t.Errorf("busy binding: %v, want not_implemented without waiting", err)
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}

			ctx = context.Background()
			c, err := computeclient.CancelRunTargetAcquire(ctx, r.rp.owner, lent, "lost", "")
			if err != nil || c.Cancelled || c.State != protocol.AcquireReady || c.Handle == "" {
				t.Fatalf("recover: %+v %v", c, err)
			}
			if hs := r.handles(t); len(hs) != 1 || hs[0].Handle != c.Handle || hs[0].State != "acquiring" {
				t.Fatalf("after recovery: %+v", hs)
			}
			if _, err := computeclient.ReleaseRunTarget(ctx, r.rp.owner, lent, idOf(c.Handle)); err != nil {
				t.Fatal(err)
			}
			if hs := r.handles(t); len(hs) != 0 || len(r.acquires) != 2 || r.releases != 2 {
				t.Fatalf("live %+v, acquires %v, releases %d", hs, r.acquires, r.releases)
			}
		})
	}
}

// A failed list proves nothing. A later empty list frees the place only
// once even an acquire started before a restart must have finished.
func TestRecoverWithoutCancelEmpty(t *testing.T) {
	r := newPlacementRig(t, true)
	// An old row may have been retried immediately before a restart.
	// Its creation time alone cannot rule out a driver still at work.
	r.rp.svc.SetNow(func() time.Time { return time.Now().Add(-time.Hour) })
	defer r.rp.svc.SetNow(time.Now)
	r.withoutCancel()
	r.pins(t, refPin)
	r.cut = func(verb string) (bool, error) {
		if verb == "acquire" || verb == "list" {
			return false, errDropped
		}
		return false, nil
	}
	if _, err := r.acquire("lost", "", nil); err == nil {
		t.Fatal("expected lost answer")
	}
	ctx := context.Background()
	cancel := func() error {
		_, err := computeclient.CancelRunTargetAcquire(ctx, r.rp.owner, lent, "lost", "")
		return err
	}
	lost := r.cut
	r.cut = nil
	r.rp.svc.SetNow(time.Now)
	r.pins(t, refPin)
	if err := cancel(); !api.IsCode(err, api.CodeNotImplemented) || len(r.handles(t)) != 1 {
		t.Fatalf("early cancel: %v, live %+v", err, r.handles(t))
	}
	r.rp.svc.SetNow(func() time.Time { return time.Now().Add(10 * time.Minute) })
	r.pins(t, refPin)
	r.cut = lost
	if err := cancel(); err == nil || len(r.handles(t)) != 1 {
		t.Fatalf("during outage: %v, live %+v", err, r.handles(t))
	}
	r.cut = nil
	if err := cancel(); !api.IsCode(err, api.CodeNotImplemented) || len(r.handles(t)) != 0 {
		t.Fatalf("after outage: %v, live %+v", err, r.handles(t))
	}
}
