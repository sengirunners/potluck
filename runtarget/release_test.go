package runtarget_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/runtarget"
	"github.com/sengirunners/potluck/usage"
)

// slowDelete makes rp's host one whose boxes are not gone when a release or
// stop asks: it answers unavailable, and status says ready with the end as
// expires_at, until gone is called. calls counts the verbs asked of a box so
// ended.
func slowDelete(t *testing.T, rp *relayPair, ads []computeapi.RunTargetAdvert) (gone func(), calls map[string]int) {
	t.Helper()
	calls = map[string]int{}
	stuck, ended := true, map[string]time.Time{}
	asked := map[string]computeapi.RunTargetOp{}
	host := func(ctx context.Context, op computeapi.RunTargetOp) (json.RawMessage, error) {
		res, err := rp.svc.HostCall(ctx, rp.project, op.Binding, op.Verb, op.ID, op.Args)
		return runtarget.AsRelayed(op.Verb, res, err)
	}
	rp.svc.FakeHost(rp.project, "lender", ads, func(ctx context.Context, op computeapi.RunTargetOp) (json.RawMessage, error) {
		at, over := ended[op.ID]
		if over {
			calls[op.Verb]++
		}
		switch {
		case stuck && (op.Verb == "release" || op.Verb == "stop"):
			if !over {
				ended[op.ID], asked[op.ID] = time.Now().UTC(), op
			}
			return nil, api.Errorf(api.CodeUnavailable, "%s has ended, but its VM is not deleted yet", op.ID)
		case over && op.Verb == "renew":
			return nil, api.Errorf(api.CodeConflict, "%s has ended", op.ID)
		case over && op.Verb == "status":
			if !stuck {
				return host(ctx, op)
			}
			res, err := host(ctx, op)
			var st map[string]any
			if err != nil || json.Unmarshal(res, &st) != nil {
				return res, err
			}
			st["expires_at"] = at.Format(time.RFC3339Nano)
			return json.Marshal(st)
		}
		return host(ctx, op)
	})
	return func() {
		stuck = false
		for _, op := range asked { // the host's own retry
			if _, err := host(context.Background(), op); err != nil {
				t.Fatal(err)
			}
		}
	}, calls
}

func handleRow(t *testing.T, rp *relayPair, handle string) computeapi.RunTargetHandle {
	t.Helper()
	hs, err := computeclient.RunTargetHandles(context.Background(), rp.owner, lent, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, h := range hs {
		if h.Handle == handle {
			return h
		}
	}
	t.Fatalf("no row %s", handle)
	return computeapi.RunTargetHandle{}
}

// A release or stop answered unavailable leaves the row with the box's end
// as its deadline: the sweep asks after it at once, never renews it, still
// serves the binding's other boxes, and records the end once the host says
// so. However late that is, the bill is counted to the end.
func TestReleaseOfABoxNotGoneYet(t *testing.T) {
	for _, verb := range []string{"release", "stop"} {
		t.Run(verb, func(t *testing.T) {
			ctx := context.Background()
			rp := newRelayPair(t)
			rp.svc.SetHostClass(api.MachineTrusted)
			rp.svc.AddHolderCheck(func(context.Context, api.Address) (bool, bool) { return true, true })
			t.Cleanup(func() { rp.svc.SetNow(time.Now) })
			gone, calls := slowDelete(t, rp, rp.svc.HostAdverts(ctx, rp.project))
			h, err := computeclient.AcquireRunTarget(ctx, rp.owner, lent, computeapi.AcquireRunTargetRequest{RequestID: "a", TTLS: 3600, Persist: verb == "stop"})
			if err != nil {
				t.Fatal(err)
			}
			end := func() error {
				if verb == "stop" {
					_, err := computeclient.StopRunTarget(ctx, rp.owner, lent, idOf(h.Handle))
					return err
				}
				_, err := computeclient.ReleaseRunTarget(ctx, rp.owner, lent, idOf(h.Handle))
				return err
			}
			if err := end(); !api.IsCode(err, api.CodeUnavailable) {
				t.Fatalf("%s: %v, want unavailable", verb, err)
			}
			row := handleRow(t, rp, h.Handle)
			if exp, err := time.Parse(time.RFC3339Nano, row.ExpiresAt); err != nil || exp.After(time.Now()) || row.State != "ready" {
				t.Fatalf("after it: %s until %s, want ready until its end", row.State, row.ExpiresAt)
			}
			other, err := computeclient.AcquireRunTarget(ctx, rp.owner, lent, computeapi.AcquireRunTargetRequest{RequestID: "b", TTLS: 60})
			if err != nil {
				t.Fatal(err)
			}
			rp.svc.SetNow(func() time.Time { return time.Now().Add(2 * time.Second) }) // inside the sweep's grace
			rp.svc.Sweep(ctx)
			rp.svc.SetNow(func() time.Time { return time.Now().Add(45 * time.Second) })
			asked := calls["status"]
			rp.svc.Sweep(ctx)
			if calls["status"] == asked || calls["renew"] != 0 {
				t.Errorf("the sweeps asked %v of the ended box, want status and no renew", calls)
			}
			if now := handleRow(t, rp, other.Handle); !later(t, now.ExpiresAt, other.ExpiresAt) {
				t.Errorf("the binding's other box was not renewed: %s, was %s", now.ExpiresAt, other.ExpiresAt)
			}
			gone()
			rp.svc.SetNow(func() time.Time { return time.Now().Add(20 * time.Minute) })
			rp.svc.Sweep(ctx)
			want := map[string]string{"release": "released", "stop": "stopped"}[verb]
			row = handleRow(t, rp, h.Handle)
			if row.State != want {
				t.Fatalf("after the host's retry: %s, want %s", row.State, want)
			}
			if u := usage.Compute(row); verb == "release" && u.BillableMinutes != 1 {
				t.Errorf("a box ended in its first minute bills %d minutes after a delete of 20", u.BillableMinutes)
			}
		})
	}
}

// A box that is only to be cleaned up and is not gone yet does not keep the
// sweep from the binding's other boxes.
func TestSweepGoesOnPastABoxNotGoneYet(t *testing.T) {
	ctx := context.Background()
	rp := newRelayPair(t)
	t.Cleanup(func() { rp.svc.SetNow(time.Now) })
	ads := rp.svc.HostAdverts(ctx, rp.project)
	pins := ads[0].Describe.Images
	ads[0].Describe.Images = []string{"ref-image@sha256:" + "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"}
	slowDelete(t, rp, ads)
	if _, err := computeclient.AcquireRunTarget(ctx, rp.owner, lent, computeapi.AcquireRunTargetRequest{RequestID: "drift", Image: "ref-image", TTLS: 3600}); err == nil {
		t.Fatal("a box off its pin was handed out")
	}
	ads[0].Describe.Images = pins
	_, calls := slowDelete(t, rp, ads)
	h, err := computeclient.AcquireRunTarget(ctx, rp.owner, lent, computeapi.AcquireRunTargetRequest{RequestID: "short", TTLS: 2})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(3 * time.Second)
	rp.svc.SetNow(func() time.Time { return time.Now().Add(10 * time.Second) })
	rp.svc.Sweep(ctx)
	if row := handleRow(t, rp, h.Handle); row.State != "expired" {
		t.Errorf("the other box is %s after a sweep, want expired (asked of the first: %v)", row.State, calls)
	}
}

// A builder that is not gone at the first ask is asked again, with the same
// seal, so the layer it built is kept.
func TestDepsBuilderNotGoneYetIsAskedAgain(t *testing.T) {
	ctx := context.Background()
	rp, p := newDepsRelay(t, nil)
	var seals []string
	rp.svc.FakeHost(p.ID, "lender", rp.svc.HostAdverts(ctx, p.ID), func(ctx context.Context, op computeapi.RunTargetOp) (json.RawMessage, error) {
		if op.Verb == "release" {
			seals = append(seals, string(op.Args))
			if len(seals) < 3 {
				return nil, api.Errorf(api.CodeUnavailable, "its VM is not deleted yet")
			}
		}
		res, err := rp.svc.HostCall(ctx, p.ID, op.Binding, op.Verb, op.ID, op.Args)
		return runtarget.AsRelayed(op.Verb, res, err)
	})
	h, err := computeclient.AcquireRunTarget(ctx, rp.owner, lent, computeapi.AcquireRunTargetRequest{RequestID: "r1", Deps: []computeapi.BoxDeps{npmDeps("app")}})
	if err != nil || len(h.Deps) != 1 || !h.Deps[0].Built {
		t.Fatalf("an acquire whose builder was slow to go: %+v %v", h.Deps, err)
	}
	if len(seals) != 3 || seals[0] != seals[2] {
		t.Errorf("the builder's releases: %q, want three alike", seals)
	}
}

// A caller that hangs up once its release is asked does not take the ask
// back: the host is left to answer it, and the row ends.
func TestReleaseOutlivesItsCaller(t *testing.T) {
	ctx := context.Background()
	rp := newRelayPair(t)
	callCtx, hangUp := context.WithCancel(ctx)
	defer hangUp()
	rp.svc.FakeHost(rp.project, "lender", rp.svc.HostAdverts(ctx, rp.project), func(ctx context.Context, op computeapi.RunTargetOp) (json.RawMessage, error) {
		if op.Verb == "release" {
			hangUp()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(300 * time.Millisecond): // the hang-up has reached it by now, or never does
			}
		}
		res, err := rp.svc.HostCall(ctx, rp.project, op.Binding, op.Verb, op.ID, op.Args)
		return runtarget.AsRelayed(op.Verb, res, err)
	})
	h, err := computeclient.AcquireRunTarget(ctx, rp.owner, lent, computeapi.AcquireRunTargetRequest{RequestID: "a", TTLS: 3600})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = computeclient.ReleaseRunTarget(callCtx, rp.owner, lent, idOf(h.Handle))
	for by := time.Now().Add(10 * time.Second); handleRow(t, rp, h.Handle).State != "released"; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(by) {
			t.Fatalf("the box is %s: its release went with its caller", handleRow(t, rp, h.Handle).State)
		}
	}
}
