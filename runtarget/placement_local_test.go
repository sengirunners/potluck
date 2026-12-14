package runtarget_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/client"
)

// placementLocal is a daemon whose box bindings are its own (Host ""):
// a (no vm, no template image), drift (pins a digest its driver does not
// boot, and its driver cannot release), tmpl (a template image pinned at
// the digest its driver boots) and vm (its driver lists vm).
func placementLocal(t *testing.T) *client.Client {
	t.Helper()
	agent, _ := computeapi.BoxTemplateImage("agent")
	return boxDaemon(t, func(driver, ref string) string {
		switch driver {
		case "refd": // release fails: the box stays
			return before(t, ref, `case "$in" in *'"verb":"release"'*) echo 'not an answer'; exit 1 ;; esac`)
		case "reft": // the reference driver boots only its own image name
			return before(t, ref, fmt.Sprintf(`in=$(printf '%%s' "$in" | sed 's#%s#ref-image#g')`, agent))
		}
		return ref
	},
		computeapi.RunTarget{Name: "a", Driver: "ref", Kind: "box", Isolation: "ephemeral", Images: []string{refPin}},
		computeapi.RunTarget{Name: "drift", Driver: "refd", Kind: "box", Isolation: "ephemeral", Images: []string{"ref-image@" + driftDigest}},
		computeapi.RunTarget{Name: "tmpl", Driver: "reft", Kind: "box", Isolation: "ephemeral",
			Images: []string{"ref-image@sha256:" + strings.Repeat("a", 64), agent + "@" + refDigest}},
		computeapi.RunTarget{Name: "vm", Driver: "refvm", Kind: "box", Isolation: "ephemeral", Images: []string{refPin}, Config: map[string]string{"vm": "on"}})
}

var driftDigest = "sha256:" + strings.Repeat("d", 64)

// Local bindings (zm-eakh.12.7.16.9): vm alone, a digest with a template,
// AcquireBox passing over bindings without the template, and a drifted box
// whose release fails is held for cleanup, never handed out.
func TestPlacementLocal(t *testing.T) {
	ctx := context.Background()
	owner := placementLocal(t)
	acq := func(target, rid string, req computeapi.AcquireRunTargetRequest) (computeapi.RunTargetHandle, error) {
		req.RequestID, req.TTLS = rid, 120
		return computeclient.AcquireRunTarget(ctx, owner, target, req)
	}
	release := func(target string, h computeapi.RunTargetHandle) {
		t.Cleanup(func() { _, _ = computeclient.ReleaseRunTarget(ctx, owner, target, idOf(h.Handle)) })
	}

	t.Run("vm-only", func(t *testing.T) {
		vmOnly := computeapi.AcquireRunTargetRequest{Placement: &computeapi.BoxPlacement{VM: true}}
		h, err := acq("vm", "vm-only", vmOnly)
		if err != nil {
			t.Fatal(err)
		}
		release("vm", h)
		if want := (computeapi.BoxPlacementReceipt{ImageDigest: refDigest, VM: true}); h.Placement == nil || *h.Placement != want {
			t.Fatalf("receipt %+v", h.Placement)
		}
		if _, err := acq("a", "vm-only-a", vmOnly); !refusedPlacement(err) {
			t.Fatalf("vm on a: %v, want a placement refusal", err)
		}
	})

	t.Run("digest-template", func(t *testing.T) {
		h, err := acq("tmpl", "tmpl", computeapi.AcquireRunTargetRequest{Template: "agent", Placement: &computeapi.BoxPlacement{ImageDigest: refDigest}})
		if err != nil {
			t.Fatal(err)
		}
		release("tmpl", h)
		if want := (computeapi.BoxPlacementReceipt{ImageDigest: refDigest}); h.Placement == nil || *h.Placement != want || h.ImageDigest != refDigest {
			t.Fatalf("receipt %+v, handle %+v", h.Placement, h)
		}
	})

	t.Run("fallback", func(t *testing.T) {
		req := computeapi.AcquireRunTargetRequest{RequestID: "fall", TTLS: 120, Template: "agent", Placement: &computeapi.BoxPlacement{ImageDigest: refDigest}}
		target, h, err := computeclient.AcquireBox(ctx, owner, computeclient.BoxWant{}, req, nil)
		if err != nil || target != "tmpl" {
			t.Fatalf("AcquireBox: %q %+v %v, want tmpl", target, h, err)
		}
		release(target, h)
		for _, b := range []string{"a", "drift"} {
			if hs := liveOn(ctx, t, owner, b); len(hs) != 0 {
				t.Errorf("%s holds %+v, want nothing", b, hs)
			}
		}
	})

	t.Run("drift-release-fails", func(t *testing.T) {
		h, err := acq("drift", "drift", computeapi.AcquireRunTargetRequest{Placement: &computeapi.BoxPlacement{ImageDigest: driftDigest}})
		if err == nil || !strings.Contains(err.Error(), "did not release") || h.Handle != "" {
			t.Fatalf("want a drifted box not released, got %+v %v", h, err)
		}
		hs, err := computeclient.RunTargetHandles(ctx, owner, "drift", true)
		if err != nil {
			t.Fatal(err)
		}
		if len(hs) != 1 || hs[0].Handle == "" || hs[0].State != "acquiring" {
			t.Fatalf("drift's handles: %+v, want the box held acquiring for cleanup", hs)
		}
		// A repeat never hands it out.
		if again, err := acq("drift", "drift", computeapi.AcquireRunTargetRequest{Placement: &computeapi.BoxPlacement{ImageDigest: driftDigest}}); err == nil {
			t.Fatalf("a repeat handed out the drifted box: %+v", again)
		}
	})
}
