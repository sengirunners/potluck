package runtarget_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/protocol"
	"github.com/sengirunners/potluck/runtarget"
)

// refDigest is the digest the reference driver's boxes boot (refPin's).
var refDigest = strings.TrimPrefix(refPin, "ref-image@")

type placementRig struct {
	rp       *relayPair
	project  api.Project
	ads      []computeapi.RunTargetAdvert
	acquires []string // the image each relayed acquire named
	releases int
	// cut, when set, fails a relayed op as a dropped link would; forward
	// says whether the host got it first (what it made stays made).
	cut func(verb string) (forward bool, err error)
}

// newPlacementRig is a team authority whose box binding sandbox@lender is
// served by another machine (relayed), with vm "on" making the reference
// driver list the vm capability.
func newPlacementRig(t *testing.T, vm bool) *placementRig {
	t.Helper()
	extra := map[string]string{}
	if vm {
		extra["vm"] = "on"
	}
	ctx := context.Background()
	r := &placementRig{rp: newRelayPairConfigured(t, nil, extra)}
	p, err := r.rp.owner.GetProject(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	r.project = p
	r.ads = r.rp.svc.HostAdverts(ctx, r.rp.project)
	r.rp.svc.FakeHost(r.rp.project, "lender", r.ads, func(ctx context.Context, op computeapi.RunTargetOp) (json.RawMessage, error) {
		if r.cut != nil {
			if forward, err := r.cut(op.Verb); err != nil {
				if forward {
					r.count(t, op)
					_, _ = r.rp.svc.HostCall(ctx, r.rp.project, op.Binding, op.Verb, op.ID, op.Args)
				}
				return nil, err
			}
		}
		r.count(t, op)
		res, err := r.rp.svc.HostCall(ctx, r.rp.project, op.Binding, op.Verb, op.ID, op.Args)
		return runtarget.AsRelayed(op.Verb, res, err)
	})
	return r
}

// count notes a relayed acquire's image and each release.
func (r *placementRig) count(t *testing.T, op computeapi.RunTargetOp) {
	switch op.Verb {
	case "acquire":
		var a struct{ Image string }
		if err := json.Unmarshal(op.Args, &a); err != nil {
			t.Error(err)
		}
		r.acquires = append(r.acquires, a.Image)
	case "release":
		r.releases++
	}
}

// vm makes the host's advert list the vm capability, or not.
func (r *placementRig) vm(t *testing.T, on bool) {
	t.Helper()
	caps := slices.DeleteFunc(slices.Clone(r.ads[0].Describe.Capabilities), func(c string) bool { return c == protocol.CapVM })
	if on {
		caps = append(caps, protocol.CapVM)
	}
	r.ads[0].Describe.Capabilities = caps
	if err := r.rp.svc.Beat(context.Background(), r.project, "lender", r.ads); err != nil {
		t.Fatal(err)
	}
}

// pins makes the host advertise these pins.
func (r *placementRig) pins(t *testing.T, pins ...string) {
	t.Helper()
	r.ads[0].Describe.Images = pins
	if err := r.rp.svc.Beat(context.Background(), r.project, "lender", r.ads); err != nil {
		t.Fatal(err)
	}
}

func (r *placementRig) acquire(rid, image string, p *computeapi.BoxPlacement) (computeapi.RunTargetHandle, error) {
	return computeclient.AcquireRunTarget(context.Background(), r.rp.owner, lent,
		computeapi.AcquireRunTargetRequest{RequestID: rid, Image: image, TTLS: 60, Placement: p})
}

func (r *placementRig) handles(t *testing.T) []computeapi.RunTargetHandle {
	t.Helper()
	hs, err := computeclient.RunTargetHandles(context.Background(), r.rp.owner, lent, true)
	if err != nil {
		t.Fatal(err)
	}
	return hs
}

// A placement the binding cannot meet is refused before the request is
// recorded or any driver asked: no relayed acquire, no handle, and the
// request_id is free for a binding that can (zm-eakh.12.7.16.9).
func TestPlacementRefusedWithoutAllocation(t *testing.T) {
	other := "sha256:" + strings.Repeat("a", 64)
	shadow := "ref-image@sha256:" + strings.Repeat("b", 64)
	for _, tc := range []struct {
		name  string
		vm    bool
		pins  []string
		image string
		place computeapi.BoxPlacement
	}{
		{"wrong-digest", true, []string{refPin}, "", computeapi.BoxPlacement{ImageDigest: other, VM: true}},
		{"wrong-digest-named", true, []string{refPin}, "ref-image", computeapi.BoxPlacement{ImageDigest: other}},
		// The driver boots the first pin of a name: a later one is not had.
		{"not-first-of-name", true, []string{shadow, refPin}, "", computeapi.BoxPlacement{ImageDigest: refDigest}},
		{"not-first-of-name-named", true, []string{shadow, refPin}, "ref-image", computeapi.BoxPlacement{ImageDigest: refDigest}},
		{"no-pins", true, nil, "", computeapi.BoxPlacement{ImageDigest: refDigest}},
		{"absent-vm", false, []string{refPin}, "", computeapi.BoxPlacement{ImageDigest: refDigest, VM: true}},
		{"absent-vm-only", false, []string{refPin}, "", computeapi.BoxPlacement{VM: true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newPlacementRig(t, tc.vm)
			r.pins(t, tc.pins...)
			place := tc.place
			h, err := r.acquire("pl", tc.image, &place)
			if reason, ok := computeapi.RefusedBeforeRecord(err); !ok || reason != computeapi.RefusedPlacement || h.Handle != "" {
				t.Fatalf("want a placement refusal, got %+v %v", h, err)
			}
			if len(r.acquires) != 0 || len(r.handles(t)) != 0 {
				t.Fatalf("allocated: relayed %q, handles %+v", r.acquires, r.handles(t))
			}
			t.Logf("refused: %v", err)
			// The key is free: the same request_id without the placement gets a box.
			r.pins(t, refPin)
			if h, err := r.acquire("pl", "", nil); err != nil || h.Placement != nil {
				t.Fatalf("free key: %+v %v", h, err)
			}
		})
	}
}

// A placement the binding meets boots that exact digest and answers a
// receipt. A repeat of the request_id (a reconnect) returns the same box,
// though the host's pins moved since, and makes no second; a repeat with
// another placement is refused.
func TestPlacementReceiptAndReconnect(t *testing.T) {
	r := newPlacementRig(t, true)
	other := "other@sha256:" + strings.Repeat("a", 64)
	r.pins(t, other, refPin) // not the default: the digest picks the pin
	place := &computeapi.BoxPlacement{ImageDigest: refDigest, VM: true}
	h, err := r.acquire("pl", "", place)
	if err != nil {
		t.Fatal(err)
	}
	want := computeapi.BoxPlacementReceipt{ImageDigest: refDigest, VM: true, Host: "lender"}
	if h.Placement == nil || *h.Placement != want || h.ImageDigest != refDigest {
		t.Fatalf("receipt %+v, handle %+v", h.Placement, h)
	}
	if len(r.acquires) != 1 || r.acquires[0] != "ref-image" {
		t.Fatalf("relayed %q", r.acquires)
	}

	// The host now lends another digest first under that name: a new
	// acquire is refused, a reconnect recovers the original box.
	r.pins(t, "ref-image@sha256:"+strings.Repeat("c", 64), refPin)
	if _, err := r.acquire("new", "", place); err == nil {
		t.Fatal("a new acquire after the pins moved was not refused")
	}
	again, err := r.acquire("pl", "", place)
	if err != nil {
		t.Fatal(err)
	}
	if again.Handle != h.Handle || again.Placement == nil || !again.Placement.Replayed || again.Placement.ImageDigest != refDigest {
		t.Fatalf("reconnect %+v %+v, first %s", again, again.Placement, h.Handle)
	}
	if hs := r.handles(t); len(hs) != 1 || hs[0].Handle != h.Handle {
		t.Fatalf("handles after reconnect: %+v", hs)
	}
	if r.releases != 0 {
		t.Fatalf("reconnect released the box %d times", r.releases)
	}
	if _, err := r.acquire("pl", "", &computeapi.BoxPlacement{ImageDigest: refDigest}); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("repeat with another placement: %v", err)
	}
	if _, err := computeclient.ReleaseRunTarget(context.Background(), r.rp.owner, lent, idOf(h.Handle)); err != nil {
		t.Fatal(err)
	}
}

// The host's advert said the digest, but its box booted another: the box
// is released and never handed out.
func TestPlacementDriftReleased(t *testing.T) {
	r := newPlacementRig(t, true)
	drift := "sha256:" + strings.Repeat("d", 64)
	r.pins(t, "ref-image@"+drift)
	h, err := r.acquire("pl", "", &computeapi.BoxPlacement{ImageDigest: drift})
	if err == nil || !strings.Contains(err.Error(), "released") || h.Handle != "" {
		t.Fatalf("want released, got %+v %v", h, err)
	}
	if r.releases != 1 {
		t.Fatalf("released %d times", r.releases)
	}
	for _, x := range r.handles(t) {
		if x.State == "ready" {
			t.Fatalf("handed out: %+v", x)
		}
	}
}

func TestPlacementShape(t *testing.T) {
	r := newPlacementRig(t, true)
	r.pins(t, refPin)
	for _, tc := range []struct {
		name string
		req  computeapi.AcquireRunTargetRequest
	}{
		{"empty", computeapi.AcquireRunTargetRequest{Placement: &computeapi.BoxPlacement{}}},
		{"short", computeapi.AcquireRunTargetRequest{Placement: &computeapi.BoxPlacement{ImageDigest: "sha256:abc"}}},
		{"upper", computeapi.AcquireRunTargetRequest{Placement: &computeapi.BoxPlacement{ImageDigest: strings.ToUpper(refDigest)}}},
		{"pin", computeapi.AcquireRunTargetRequest{Placement: &computeapi.BoxPlacement{ImageDigest: refPin}}},
		{"deps", computeapi.AcquireRunTargetRequest{Placement: &computeapi.BoxPlacement{VM: true},
			Deps: []computeapi.BoxDeps{{Path: "/opt/deps"}}}},
		{"base-fill", computeapi.AcquireRunTargetRequest{Placement: &computeapi.BoxPlacement{VM: true},
			Base: &computeapi.BoxBase{Repo: strings.Repeat("e", 64), Fill: true}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.req.RequestID, tc.req.TTLS = "shape-"+tc.name, 60
			if _, err := computeclient.AcquireRunTarget(context.Background(), r.rp.owner, lent, tc.req); !api.IsCode(err, api.CodeBadRequest) || !strings.Contains(err.Error(), "placement") {
				t.Fatalf("want bad_request: %v", err)
			}
		})
	}
	if len(r.acquires) != 0 || len(r.handles(t)) != 0 {
		t.Fatalf("allocated: %q", r.acquires)
	}
}

// errDropped is a link that went down mid-op.
var errDropped = errors.New("link dropped")

// An acquire cut off before its driver answered is no reconnect: its
// retry rechecks the placement before the driver is asked again, since
// the driver may make its box only now. The host lost the vm capability
// in between: if the first try made nothing, the retry is refused with
// the key free; if it made a box, that box is released, never handed out
// (zm-eakh.12.7.16.9).
func TestPlacementCutOffRetryRechecks(t *testing.T) {
	for _, made := range []bool{false, true} {
		t.Run(map[bool]string{false: "nothing-made", true: "made"}[made], func(t *testing.T) {
			r := newPlacementRig(t, true)
			r.pins(t, refPin)
			r.cut = func(verb string) (bool, error) {
				switch verb {
				case "acquire":
					return made, errDropped
				case "list": // whether it made one stays unknown: the row is kept
					return false, errDropped
				}
				return false, nil
			}
			place := &computeapi.BoxPlacement{VM: true}
			if h, err := r.acquire("pl", "", place); err == nil || computeclient.MadeNothing(err) {
				t.Fatalf("the cut-off acquire: %+v %v, want an unmarked failure", h, err)
			}
			if hs := r.handles(t); len(hs) != 1 || hs[0].Handle != "" {
				t.Fatalf("after the cut-off: %+v, want its row with no handle", hs)
			}
			r.cut = nil
			r.vm(t, false)
			relayed := len(r.acquires)
			h, err := r.acquire("pl", "", place)
			if len(r.acquires) != relayed {
				t.Fatalf("the retry asked the driver: %q", r.acquires)
			}
			if !made {
				if reason, ok := computeapi.RefusedBeforeRecord(err); !ok || reason != computeapi.RefusedPlacement || h.Handle != "" {
					t.Fatalf("retry, nothing made: %+v %v, want a placement refusal", h, err)
				}
				if hs := r.handles(t); len(hs) != 0 {
					t.Fatalf("handles: %+v, want none", hs)
				}
				if h, err := r.acquire("pl", "", nil); err != nil || h.Placement != nil {
					t.Fatalf("free key: %+v %v", h, err)
				}
				return
			}
			if !api.IsCode(err, api.CodeConflict) || !strings.Contains(err.Error(), "released") || h.Handle != "" {
				t.Fatalf("retry, box made: %+v %v, want it released", h, err)
			}
			if r.releases != 1 {
				t.Fatalf("released %d times", r.releases)
			}
			for _, x := range r.handles(t) {
				if x.State == "ready" {
					t.Fatalf("handed out: %+v", x)
				}
			}
		})
	}
}

// A reconnect (a repeat whose first acquire has its handle) answers from
// what that acquire checked and recorded, though the host's advert no
// longer lists vm; a new acquire is checked afresh and refused.
func TestPlacementReconnectAfterVMAdvertChanges(t *testing.T) {
	r := newPlacementRig(t, true)
	r.pins(t, refPin)
	place := &computeapi.BoxPlacement{VM: true}
	h, err := r.acquire("pl", "", place)
	if err != nil {
		t.Fatal(err)
	}
	if want := (computeapi.BoxPlacementReceipt{ImageDigest: refDigest, VM: true, Host: "lender"}); h.Placement == nil || *h.Placement != want {
		t.Fatalf("receipt %+v", h.Placement)
	}
	r.vm(t, false)
	again, err := r.acquire("pl", "", place)
	if err != nil {
		t.Fatal(err)
	}
	if want := (computeapi.BoxPlacementReceipt{ImageDigest: refDigest, VM: true, Host: "lender", Replayed: true}); again.Handle != h.Handle || again.Placement == nil || *again.Placement != want {
		t.Fatalf("reconnect %+v %+v, first %s", again, again.Placement, h.Handle)
	}
	if r.releases != 0 {
		t.Fatalf("reconnect released the box %d times", r.releases)
	}
	if _, err := r.acquire("new", "", place); !refusedPlacement(err) {
		t.Fatalf("a new acquire without vm: %v, want a placement refusal", err)
	}
	if _, err := computeclient.ReleaseRunTarget(context.Background(), r.rp.owner, lent, idOf(h.Handle)); err != nil {
		t.Fatal(err)
	}
}

// A remote host that lends no image of the template asked for cannot meet
// a placement's digest: the refusal is marked, so AcquireBox passes on.
func TestPlacementRemoteMissingTemplateRefused(t *testing.T) {
	r := newPlacementRig(t, true)
	r.pins(t, refPin)
	_, err := computeclient.AcquireRunTarget(context.Background(), r.rp.owner, lent,
		computeapi.AcquireRunTargetRequest{RequestID: "pl", Template: "agent", TTLS: 60, Placement: &computeapi.BoxPlacement{ImageDigest: refDigest}})
	if !refusedPlacement(err) {
		t.Fatalf("want a placement refusal: %v", err)
	}
	if len(r.acquires) != 0 || len(r.handles(t)) != 0 {
		t.Fatalf("allocated: relayed %q, handles %+v", r.acquires, r.handles(t))
	}
}

func refusedPlacement(err error) bool {
	reason, ok := computeapi.RefusedBeforeRecord(err)
	return ok && reason == computeapi.RefusedPlacement
}
