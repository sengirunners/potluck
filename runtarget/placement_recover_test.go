package runtarget_test

import (
	"context"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/protocol"
	"github.com/sengirunners/potluck/runtarget"
)

// cutAcquire makes the host make the box but lose the acquire's answer;
// listFails also loses the list cutOff reconciles with.
func (r *placementRig) cutAcquire(listFails bool) {
	r.cut = func(verb string) (bool, error) {
		switch {
		case verb == "acquire":
			return true, errDropped
		case verb == "list" && listFails:
			return false, errDropped
		}
		return false, nil
	}
}

// noneReady fails if any handle is ready: an unchecked box handed out.
func noneReady(t *testing.T, hs []computeapi.RunTargetHandle) {
	t.Helper()
	for _, x := range hs {
		if x.State == "ready" {
			t.Fatalf("handed out unchecked: %+v", x)
		}
	}
}

// A box a driver's list finds after its acquire was cut off is held
// acquiring, never ready, until a retry gets the driver's answer and
// checks it: a match is answered with a first receipt (replayed false), a
// drift is released, and a drift whose release fails stays held for
// cleanup and is never handed out (zm-eakh.12.7.16.12).
func TestPlacementRecoveredHeldUntilChecked(t *testing.T) {
	drift := "sha256:" + strings.Repeat("d", 64)
	for _, tc := range []struct {
		name, pin, digest string
		releaseFails      bool
	}{
		{"match", refPin, refDigest, false},
		{"drift", "ref-image@" + drift, drift, false},
		{"drift-release-fails", "ref-image@" + drift, drift, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newPlacementRig(t, true)
			r.pins(t, tc.pin)
			r.cutAcquire(false)
			place := &computeapi.BoxPlacement{ImageDigest: tc.digest, VM: true}
			if h, err := r.acquire("pl", "", place); err == nil || computeclient.MadeNothing(err) || h.Handle != "" {
				t.Fatalf("the cut-off acquire: %+v %v, want an unmarked failure", h, err)
			}
			hs := r.handles(t)
			if len(hs) != 1 || hs[0].Handle == "" || hs[0].State != "acquiring" {
				t.Fatalf("after the cut-off: %+v, want the found box held acquiring", hs)
			}
			found := hs[0].Handle
			// Status asks the driver, which says ready: still unchecked.
			if st, err := computeclient.RunTargetStatus(context.Background(), r.rp.owner, lent, idOf(found)); err != nil || st.State != "acquiring" {
				t.Fatalf("status of the found box: %+v %v, want acquiring", st, err)
			}
			if _, err := computeclient.ExecRunTarget(context.Background(), r.rp.owner, lent, idOf(found), computeapi.ExecRunTargetRequest{Argv: []string{"true"}}); !api.IsCode(err, api.CodeConflict) {
				t.Fatalf("exec in the found box: %v, want conflict", err)
			}
			r.cut = nil
			if tc.releaseFails {
				r.cut = func(verb string) (bool, error) {
					if verb == "release" {
						return false, errDropped
					}
					return false, nil
				}
			}
			h, err := r.acquire("pl", "", place)
			if tc.name == "match" {
				if err != nil || h.Handle != found {
					t.Fatalf("retry: %+v %v, want %s", h, err, found)
				}
				if want := (computeapi.BoxPlacementReceipt{ImageDigest: refDigest, VM: true, Host: "lender"}); h.Placement == nil || *h.Placement != want {
					t.Fatalf("retry receipt %+v, want %+v (first check, not replayed)", h.Placement, want)
				}
				if hs := r.handles(t); len(hs) != 1 || hs[0].State != "ready" {
					t.Fatalf("after the retry: %+v, want ready", hs)
				}
				r.cutAcquire(false)
				if _, err := r.acquire("pl", "", place); err == nil {
					t.Fatal("expected lost reconnect answer")
				}
				if hs := r.handles(t); len(hs) != 1 || hs[0].State != "ready" || hs[0].Handle != found {
					t.Fatalf("lost reconnect changed checked box: %+v", hs)
				}
				r.cut = nil
				again, err := r.acquire("pl", "", place)
				if err != nil || again.Handle != found || again.Placement == nil || !again.Placement.Replayed {
					t.Fatalf("reconnect: %+v %v", again, err)
				}
				if r.releases != 0 {
					t.Fatalf("released %d times", r.releases)
				}
				if _, err := computeclient.ReleaseRunTarget(context.Background(), r.rp.owner, lent, idOf(found)); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || h.Handle != "" {
				t.Fatalf("retry of a drifted box: %+v, want an error", h)
			}
			noneReady(t, r.handles(t))
			if !tc.releaseFails {
				if !strings.Contains(err.Error(), "released") || r.releases != 1 {
					t.Fatalf("retry: %v, released %d, want released once", err, r.releases)
				}
				return
			}
			if !strings.Contains(err.Error(), "did not release") {
				t.Fatalf("retry: %v, want not released", err)
			}
			hs = r.handles(t)
			if len(hs) != 1 || hs[0].Handle != found || hs[0].State != "acquiring" {
				t.Fatalf("after a failed release: %+v, want it held for cleanup", hs)
			}
			// A further repeat never hands it out.
			if again, err := r.acquire("pl", "", place); !api.IsCode(err, api.CodeConflict) || again.Handle != "" {
				t.Fatalf("repeat of a box being released: %+v %v", again, err)
			}
			noneReady(t, r.handles(t))
		})
	}
}

// The list a cut-off acquire reconciles with fails too: the row is kept
// with no handle, and a retry the binding still meets gets the box with a
// first receipt. A digest-only placement whose host lost vm in between
// answers vm false; a box the list did find keeps the vm its first ask
// was checked for (zm-eakh.12.7.16.12).
func TestPlacementInterruptedRetry(t *testing.T) {
	for _, tc := range []struct {
		name            string
		listFails, lose bool
		wantVM          bool
	}{
		{"list-unavailable", true, false, true},
		{"list-unavailable-vm-lost", true, true, false},
		{"found-vm-lost", false, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newPlacementRig(t, true)
			r.pins(t, refPin)
			r.cutAcquire(tc.listFails)
			place := &computeapi.BoxPlacement{ImageDigest: refDigest}
			if h, err := r.acquire("pl", "", place); err == nil || computeclient.MadeNothing(err) {
				t.Fatalf("the cut-off acquire: %+v %v", h, err)
			}
			hs := r.handles(t)
			if len(hs) != 1 || (hs[0].Handle == "") != tc.listFails || hs[0].State != "acquiring" {
				t.Fatalf("after the cut-off: %+v", hs)
			}
			r.cut = nil
			if tc.lose {
				r.vm(t, false)
			}
			h, err := r.acquire("pl", "", place)
			if err != nil {
				t.Fatal(err)
			}
			if want := (computeapi.BoxPlacementReceipt{ImageDigest: refDigest, VM: tc.wantVM, Host: "lender"}); h.Placement == nil || *h.Placement != want {
				t.Fatalf("receipt %+v, want %+v", h.Placement, want)
			}
			if hs := r.handles(t); len(hs) != 1 || hs[0].Handle != h.Handle || hs[0].State != "ready" {
				t.Fatalf("after the retry: %+v", hs)
			}
			if r.releases != 0 || len(r.acquires) != 2 {
				t.Fatalf("relayed %q, released %d: want the one box", r.acquires, r.releases)
			}
			if _, err := computeclient.ReleaseRunTarget(context.Background(), r.rp.owner, lent, idOf(h.Handle)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// The box a cut-off acquire is still making holds the binding's last slot:
// the retry reaches the driver, which answers that box. A binding that is
// unavailable for another reason, or another request, is refused as before
// (zm-c5y6c.6.15).
func TestRetryOfABoxThatHoldsTheLastSlot(t *testing.T) {
	r := newPlacementRig(t, true)
	r.pins(t, refPin)
	r.cutAcquire(true)
	if h, err := r.acquire("slow", "", nil); err == nil || computeclient.MadeNothing(err) {
		t.Fatalf("the cut-off acquire: %+v %v", h, err)
	}
	r.cut = nil
	say := func(why string, host *protocol.HostStatus) {
		t.Helper()
		d := &r.ads[0].Describe
		d.Available, d.Why, d.Slots, d.Host = false, why, &computeapi.RunTargetSlots{OS: "linux", Total: 1}, host
		if err := r.rp.svc.Beat(context.Background(), r.project, "lender", r.ads); err != nil {
			t.Fatal(err)
		}
	}
	full := protocol.NoFreeSlot("linux") + " (1 in use)"
	for _, x := range []struct {
		why  string
		host *protocol.HostStatus
	}{{"cannot read its image", nil}, {full, &protocol.HostStatus{Mode: protocol.HostAuto, State: protocol.HostHolding}}} {
		say(x.why, x.host)
		if h, err := r.acquire("slow", "", nil); err == nil || !strings.Contains(err.Error(), "not available") {
			t.Fatalf("retry on a binding that says %q: %+v %v", x.why, h, err)
		}
	}
	say(full, nil)
	if _, err := r.acquire("other", "", nil); err == nil {
		t.Fatal("another request got a box on a full binding")
	} else if _, ok := computeapi.NoRoom(err); !ok {
		t.Fatalf("another request: %v, want no room", err)
	}
	h, err := r.acquire("slow", "", nil)
	if err != nil {
		t.Fatalf("the retry: %v", err)
	}
	if hs := r.handles(t); len(hs) != 1 || hs[0].Handle != h.Handle || hs[0].State != "ready" {
		t.Fatalf("after the retry: %+v, want the one box", hs)
	}
	if _, err := computeclient.ReleaseRunTarget(context.Background(), r.rp.owner, lent, idOf(h.Handle)); err != nil {
		t.Fatal(err)
	}
}

// A local binding whose driver makes the box and then fails: the box list
// finds is held acquiring (and still counts against handles_max), never
// ready, and a retry answers it with a first receipt (zm-eakh.12.7.16.12).
func TestPlacementLocalRecovered(t *testing.T) {
	ctx := context.Background()
	fail := filepath.Join(t.TempDir(), "fail-next-acquire")
	owner := boxDaemon(t, func(driver, ref string) string {
		return inFront(t, ref, fmt.Sprintf(`case "$in" in *'"verb":"acquire"'*) if [ -e %q ]; then rm -f %q; echo 'not an answer'; exit 1; fi ;; esac`, fail, fail))
	}, computeapi.RunTarget{Name: "vm", Driver: "refvm", Kind: "box", Isolation: "ephemeral", Images: []string{refPin}, Config: map[string]string{"vm": "on"}, HandlesMax: 1})
	touch(t, fail)
	req := computeapi.AcquireRunTargetRequest{RequestID: "k", TTLS: 120, Placement: &computeapi.BoxPlacement{ImageDigest: refDigest, VM: true}}
	if h, err := computeclient.AcquireRunTarget(ctx, owner, "vm", req); err == nil || computeclient.MadeNothing(err) {
		t.Fatalf("the failed acquire: %+v %v, want an unmarked failure", h, err)
	}
	hs := liveOn(ctx, t, owner, "vm")
	if len(hs) != 1 || hs[0].Handle == "" || hs[0].State != "acquiring" {
		t.Fatalf("after the failure: %+v, want the found box held acquiring", hs)
	}
	if _, err := computeclient.AcquireRunTarget(ctx, owner, "vm", computeapi.AcquireRunTargetRequest{RequestID: "other", TTLS: 120}); err == nil {
		t.Error("a second box past handles_max")
	} else if why, ok := computeapi.RefusedBeforeRecord(err); !ok || why != computeapi.RefusedHandlesMax {
		t.Errorf("a second box: %v, want handles_max", err)
	}
	h, err := computeclient.AcquireRunTarget(ctx, owner, "vm", req)
	if err != nil || h.Handle != hs[0].Handle {
		t.Fatalf("retry: %+v %v, want %s", h, err, hs[0].Handle)
	}
	t.Cleanup(func() { _, _ = computeclient.ReleaseRunTarget(ctx, owner, "vm", idOf(h.Handle)) })
	if want := (computeapi.BoxPlacementReceipt{ImageDigest: refDigest, VM: true}); h.Placement == nil || *h.Placement != want {
		t.Fatalf("receipt %+v, want %+v", h.Placement, want)
	}
	if hs := liveOn(ctx, t, owner, "vm"); len(hs) != 1 || hs[0].State != "ready" {
		t.Fatalf("after the retry: %+v", hs)
	}
}

// A vm-only placement names no digest, so a template the binding does not
// lend is no placement refusal: on this machine's binding it is the plain
// template refusal; on a remote binding the host's own refusal of an image
// it does not lend. Both are unmarked bad_request with nothing kept, so
// AcquireBox stops at that binding. A digest placement is refused as placement on
// both (TestPlacementRemoteMissingTemplateRefused, TestPlacementLocal)
// (zm-eakh.12.7.16.12, docs/daemon.md).
func TestPlacementVMOnlyMissingTemplate(t *testing.T) {
	vmOnly := computeapi.AcquireRunTargetRequest{RequestID: "vt", TTLS: 60, Template: "agent", Placement: &computeapi.BoxPlacement{VM: true}}
	t.Run("local", func(t *testing.T) {
		owner := placementLocal(t)
		_, err := computeclient.AcquireRunTarget(context.Background(), owner, "vm", vmOnly)
		if _, marked := computeapi.RefusedBeforeRecord(err); !api.IsCode(err, api.CodeBadRequest) || marked || !strings.Contains(err.Error(), "template") {
			t.Fatalf("got %v, want the unmarked template refusal", err)
		}
		if hs := liveOn(context.Background(), t, owner, "vm"); len(hs) != 0 {
			t.Fatalf("handles %+v", hs)
		}
	})
	t.Run("remote", func(t *testing.T) {
		r := newPlacementRig(t, true)
		r.pins(t, refPin)
		_, err := computeclient.AcquireRunTarget(context.Background(), r.rp.owner, lent, vmOnly)
		if _, marked := computeapi.RefusedBeforeRecord(err); !api.IsCode(err, api.CodeBadRequest) || marked || len(r.acquires) != 1 {
			t.Fatalf("got %v, relayed %q: want the host's unmarked refusal", err, r.acquires)
		}
		if len(r.handles(t)) != 0 {
			t.Fatalf("handles %+v", r.handles(t))
		}
	})
}

// An ordinary pinned box has no explicit placement. A lost release answer
// must not promote its rejected recovery to ready even briefly.
func TestPlacementRecoveredDefaultPinReleaseLost(t *testing.T) {
	ctx := context.Background()
	fail := filepath.Join(t.TempDir(), "lose-acquire")
	owner := boxDaemon(t, func(driver, ref string) string {
		return inFront(t, ref, fmt.Sprintf(`case "$in" in
 *'"verb":"acquire"'*) if [ -e %q ]; then rm -f %q; exit 1; fi ;;
 *'"verb":"release"'*) exit 1 ;;
 esac`, fail, fail))
	}, computeapi.RunTarget{Name: "vm", Driver: "refvm", Kind: "box", Isolation: "ephemeral", HandlesMax: 1, Images: []string{"ref-image@sha256:" + strings.Repeat("d", 64)}, Config: map[string]string{"vm": "on"}})
	touch(t, fail)
	req := computeapi.AcquireRunTargetRequest{RequestID: "k", TTLS: 120}
	if _, err := computeclient.AcquireRunTarget(ctx, owner, "vm", req); err == nil {
		t.Fatal("expected lost answer")
	}
	if hs := liveOn(ctx, t, owner, "vm"); len(hs) != 1 || hs[0].State != "acquiring" {
		t.Fatalf("lost answer: %+v", hs)
	}
	if _, err := computeclient.AcquireRunTarget(ctx, owner, "vm", req); err == nil || !strings.Contains(err.Error(), "did not release") {
		t.Fatalf("expected failed release after pin mismatch: %v", err)
	}
	noneReady(t, liveOn(ctx, t, owner, "vm"))
	req.RequestID = "another"
	if _, err := computeclient.AcquireRunTarget(ctx, owner, "vm", req); err == nil {
		t.Fatal("pending release did not count against handles_max")
	} else if why, ok := computeapi.RefusedBeforeRecord(err); !ok || why != computeapi.RefusedHandlesMax {
		t.Fatalf("expected handles_max refusal: %v", err)
	}
}

func TestPlacementRecoveredHolderRelease(t *testing.T) {
	ctx := context.Background()
	r := newPlacementRig(t, true)
	r.pins(t, refPin)
	r.cutAcquire(false)
	var found string
	for i := 0; i < 2; i++ {
		if _, err := r.acquire("lost", "", nil); err == nil {
			t.Fatal("expected lost acquire answer")
		}
		hs := r.handles(t)
		if len(hs) != 1 || hs[0].State != "acquiring" || hs[0].Handle == "" || i > 0 && hs[0].Handle != found {
			t.Fatalf("attempt %d: %+v", i, hs)
		}
		found = hs[0].Handle
	}
	id := idOf(found)
	if _, err := computeclient.RenewRunTarget(ctx, r.rp.owner, lent, id, 60); !api.IsCode(err, api.CodeConflict) {
		t.Errorf("renew: %v, want conflict", err)
	}
	// The driver's release does nothing and its subsequent status says ready.
	refused := true
	r.rp.svc.FakeHost(r.rp.project, "lender", r.ads, func(ctx context.Context, op computeapi.RunTargetOp) (json.RawMessage, error) {
		if op.Verb == "release" && refused {
			return json.RawMessage(`{"released":false}`), nil
		}
		res, err := r.rp.svc.HostCall(ctx, r.rp.project, op.Binding, op.Verb, op.ID, op.Args)
		return runtarget.AsRelayed(op.Verb, res, err)
	})
	if res, err := computeclient.ReleaseRunTarget(ctx, r.rp.owner, lent, id); err != nil || res.Released {
		t.Fatalf("refused release: %+v %v", res, err)
	}
	if hs := r.handles(t); len(hs) != 1 || hs[0].State != "acquiring" {
		t.Errorf("after refused release: %+v", hs)
	}
	refused = false
	if res, err := computeclient.ReleaseRunTarget(ctx, r.rp.owner, lent, id); err != nil || !res.Released {
		t.Fatalf("holder release: %+v %v", res, err)
	}
	if hs := r.handles(t); len(hs) != 0 {
		t.Fatalf("still live: %+v", hs)
	}
}

func TestPlacementRecoveredSweep(t *testing.T) {
	r := newPlacementRig(t, true)
	r.pins(t, refPin)
	r.cutAcquire(false)
	if _, err := r.acquire("lost", "", nil); err == nil {
		t.Fatal("expected lost answer")
	}
	r.cut = nil
	svc := r.rp.svc
	svc.Sweep(context.Background())
	if hs := r.handles(t); len(hs) != 1 || hs[0].State != "acquiring" {
		t.Fatalf("before expiry: %+v", hs)
	}
	// Advancing the daemon clock does not advance the reference driver.
	// Model its own lease expiry on the status call made by the sweep.
	svc.FakeHost(r.rp.project, "lender", r.ads, func(ctx context.Context, op computeapi.RunTargetOp) (json.RawMessage, error) {
		if op.Verb == "status" {
			return json.RawMessage(`{"state":"expired"}`), nil
		}
		res, err := svc.HostCall(ctx, r.rp.project, op.Binding, op.Verb, op.ID, op.Args)
		return runtarget.AsRelayed(op.Verb, res, err)
	})
	svc.SetNow(func() time.Time { return time.Now().Add(10 * time.Minute) })
	defer svc.SetNow(time.Now)
	svc.Sweep(context.Background())
	if hs := r.handles(t); len(hs) != 0 {
		t.Fatalf("after expiry: %+v", hs)
	}
}

// After a restart the driver may already have made the box while the
// authority still has only a request row. Cancellation must find that box
// without another acquire, so a keyless caller can release it.
func TestPlacementLateCancelRecoversHandle(t *testing.T) {
	ctx := context.Background()
	r := newPlacementRig(t, true)
	r.pins(t, refPin)
	r.cutAcquire(true)
	if _, err := r.acquire("lost", "", nil); err == nil {
		t.Fatal("expected lost answer")
	}
	if hs := r.handles(t); len(hs) != 1 || hs[0].Handle != "" || !hs[0].AcquireUnconfirmed {
		t.Fatalf("before cancel: %+v", hs)
	}
	r.cut = nil
	c, err := computeclient.CancelRunTargetAcquire(ctx, r.rp.owner, lent, "lost", "")
	if err != nil || c.Cancelled || c.Handle == "" {
		t.Fatalf("late cancel: %+v %v", c, err)
	}
	if hs := r.handles(t); len(hs) != 1 || hs[0].Handle != c.Handle || hs[0].State != "acquiring" {
		t.Fatalf("after cancel: %+v", hs)
	}
	if _, err := computeclient.ReleaseRunTarget(ctx, r.rp.owner, lent, idOf(c.Handle)); err != nil {
		t.Fatal(err)
	}
	if hs := r.handles(t); len(hs) != 0 || len(r.acquires) != 1 {
		t.Fatalf("live %+v, acquires %v", hs, r.acquires)
	}
}
