package computeclient

import (
	"context"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/protocol"
)

// An acquire asking a dependency layer is placed only on a binding whose
// driver builds layers: a smaller or nearer one that cannot is passed over
// with its reason, as a database request is, never asked and refused.
func TestAcquireDepsPlacesOnABindingThatBuildsLayers(t *testing.T) {
	layers := []string{protocol.CapVolumes, protocol.CapVolumesSeal, protocol.CapVolumesKeep, computeapi.EncodingBase64}
	volumesOnly := boxView("tart", true, "", "small", "linux", 1, 512)
	volumesOnly.Describe.Capabilities = []string{protocol.CapVolumes, computeapi.EncodingBase64}
	builds := boxView("oci@trusted", true, "", "large", "linux", 4, 8192)
	builds.Host, builds.HostClass = "trusted", api.MachineTrusted
	builds.Describe.Capabilities = layers
	req := computeapi.AcquireRunTargetRequest{RequestID: "deps", Deps: []computeapi.BoxDeps{{Kind: "npm"}}}

	var asked []string
	c := client.WithHandler(acquireHandler(&asked, nil, volumesOnly, builds))
	target, _, err := AcquireBox(context.Background(), c, BoxWant{Volumes: true}, req, nil)
	if err != nil || target != builds.Name || len(asked) != 1 || !strings.HasPrefix(asked[0], builds.Name+" ") {
		t.Fatalf("target=%s asked=%v err=%v; want only %s asked", target, asked, err, builds.Name)
	}

	// None that builds layers: placement refuses before any acquire, naming
	// the capability the binding lacks.
	asked = nil
	c = client.WithHandler(acquireHandler(&asked, nil, volumesOnly))
	if _, _, err := AcquireBox(context.Background(), c, BoxWant{Volumes: true}, req, nil); err == nil ||
		!strings.Contains(err.Error(), "builds no dependency layers (capability "+protocol.CapVolumesSeal+")") || len(asked) != 0 {
		t.Fatalf("asked=%v err=%v; want a placement refusal naming %s", asked, err, protocol.CapVolumesSeal)
	}

	// A pool's only binding, asked nothing else: the fast path that takes it
	// without describing it does not apply to an acquire with deps.
	asked = nil
	c = client.WithHandler(acquireHandler(&asked, nil, volumesOnly))
	if _, _, err := AcquireBox(context.Background(), c, BoxWant{}, req, nil); err == nil ||
		!strings.Contains(err.Error(), "builds no dependency layers") || len(asked) != 0 {
		t.Fatalf("only binding: asked=%v err=%v; want a placement refusal before any acquire", asked, err)
	}

	// Without deps the same binding is fine.
	asked = nil
	c = client.WithHandler(acquireHandler(&asked, nil, volumesOnly, builds))
	if target, _, err := AcquireBox(context.Background(), c, BoxWant{}, computeapi.AcquireRunTargetRequest{RequestID: "plain"}, nil); err != nil || target != volumesOnly.Name {
		t.Fatalf("no deps: target=%s err=%v; want %s", target, err, volumesOnly.Name)
	}
}

// A sandbox that needs root is placed only on a binding that gives its boxes
// root. One that does not is passed over with its reason and never asked:
// beside another, alone in the pool, and named.
func TestAcquireRootPlacesOnABindingWithRoot(t *testing.T) {
	ctx := context.Background()
	plain := boxView("tart", true, "", "small", "linux", 1, 512)
	root := boxView("vm", true, "", "large", "linux", 4, 8192)
	root.Describe.Capabilities = []string{computeapi.CapRoot}
	req := computeapi.AcquireRunTargetRequest{RequestID: "root"}

	for _, w := range []BoxWant{{Root: true}, {Root: true, On: root.Name}} {
		var asked []string
		c := client.WithHandler(acquireHandler(&asked, nil, plain, root))
		target, _, err := AcquireBox(ctx, c, w, req, nil)
		if err != nil || target != root.Name || len(asked) != 1 || !strings.HasPrefix(asked[0], root.Name+" ") {
			t.Fatalf("%+v: target=%s asked=%v err=%v; want only %s asked", w, target, asked, err, root.Name)
		}
	}
	for _, w := range []BoxWant{{Root: true}, {Root: true, On: plain.Name}} {
		var asked []string
		c := client.WithHandler(acquireHandler(&asked, nil, plain))
		if _, _, err := AcquireBox(ctx, c, w, req, nil); err == nil || !strings.Contains(err.Error(), "gives its boxes no root") || len(asked) != 0 {
			t.Fatalf("%+v: asked=%v err=%v; want a placement refusal before any acquire", w, asked, err)
		}
	}

	// A named binding that did not describe itself has not said it gives
	// root. One on a host that is not trusted is as good as any: root is the
	// box's own, not a secret sent to its host.
	silent := view("quiet", "box")
	silent.Error = "the driver did not answer"
	lent := root
	lent.Name, lent.Host, lent.HostClass = "vm@lender", "lender", api.MachinePublic
	var asked []string
	c := client.WithHandler(acquireHandler(&asked, nil, silent, lent))
	if _, _, err := AcquireBox(ctx, c, BoxWant{Root: true, On: silent.Name}, req, nil); err == nil || !strings.Contains(err.Error(), "did not describe itself") || len(asked) != 0 {
		t.Fatalf("a named binding that did not describe itself: asked=%v err=%v", asked, err)
	}
	if target, _, err := AcquireBox(ctx, c, BoxWant{Root: true, On: lent.Name}, req, nil); err != nil || target != lent.Name {
		t.Fatalf("a named binding with root on a public host: target=%s err=%v", target, err)
	}

	// Without Root the same binding is fine.
	asked = nil
	c = client.WithHandler(acquireHandler(&asked, nil, plain, root))
	if target, _, err := AcquireBox(ctx, c, BoxWant{}, req, nil); err != nil || target != plain.Name {
		t.Fatalf("no root asked: target=%s err=%v; want %s", target, err, plain.Name)
	}
	// So is one named and asked for box secrets, which it has, and not root.
	kept := withBoxSecrets(plain)
	asked = nil
	c = client.WithHandler(acquireHandler(&asked, nil, kept))
	if target, _, err := AcquireBox(ctx, c, BoxWant{BoxSecrets: true, On: kept.Name}, req, nil); err != nil || target != kept.Name {
		t.Fatalf("box secrets and no root asked of a named binding without root: target=%s err=%v", target, err)
	}
}
