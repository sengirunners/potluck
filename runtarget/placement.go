package runtarget

// Exact placement (docs/daemon.md, Exact placement; zm-eakh.12.7.16.9): an
// acquire may name the exact image digest its box must boot and require a
// VM of its own. Both are checked before the request is recorded or any driver
// is asked, so a binding that cannot meet them refuses with nothing made,
// and the answer carries a receipt of what was checked and booted.

import (
	"context"
	"database/sql"
	"regexp"
	"slices"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/protocol"
	"github.com/sengirunners/potluck/runtarget/rt"
)

var placementDigestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// checkPlacementRequest checks a placement's shape, before anything else
// reads it.
func checkPlacementRequest(b computeapi.RunTarget, req computeapi.AcquireRunTargetRequest) error {
	p := req.Placement
	if p == nil {
		return nil
	}
	switch {
	case b.Kind != computeapi.RunTargetKindBox:
		return api.Errorf(api.CodeBadRequest, "placement is for a box target")
	case p.ImageDigest == "" && !p.VM:
		return api.Errorf(api.CodeBadRequest, "placement names neither image_digest nor vm")
	case p.ImageDigest != "" && !placementDigestRe.MatchString(p.ImageDigest):
		return api.Errorf(api.CodeBadRequest, "placement image_digest is not sha256:<64 lowercase hex>")
	case req.Database != "":
		return api.Errorf(api.CodeBadRequest, "a database box boots its recipe's image: placement is not for it")
	case len(req.Deps) > 0 || req.DepsWaitS != nil:
		// Layer builders are boxes of their own, made before this one.
		return api.Errorf(api.CodeBadRequest, "placement is not yet taken with dependency layers")
	case req.Base != nil && req.Base.Fill:
		return api.Errorf(api.CodeBadRequest, "placement is not taken by a push base fill")
	}
	return nil
}

func placementDigest(req computeapi.AcquireRunTargetRequest) string {
	if req.Placement == nil {
		return ""
	}
	return req.Placement.ImageDigest
}

// placementPin is the pin of images a placement's digest selects: with a
// name, that name's first pin (the one a driver boots); without, the first
// pin of that digest. Either way pin is the one a driver boots for that
// name, so ok is false (and pin lacks the digest) when the digest's pin is
// not the first of its name.
func placementPin(images []string, named, digest string) (pin string, ok bool) {
	for _, im := range images {
		if named != "" && rt.ImageName(im) != named {
			continue
		}
		if named != "" {
			return im, pinDigest(im) == digest
		}
		if pinDigest(im) == digest {
			first := firstOfName(images, rt.ImageName(im))
			return first, first == im // the pin the driver would boot
		}
	}
	return "", false
}

func firstOfName(images []string, name string) string {
	for _, im := range images {
		if rt.ImageName(im) == name {
			return im
		}
	}
	return ""
}

// whole reports a driver whose boxes are VMs of their own (protocol.CapVM).
func whole(d *computeapi.RunTargetDescribe) bool {
	return d != nil && slices.Contains(d.Capabilities, protocol.CapVM)
}

// placementRefused refuses, before the request is recorded, a new acquire
// whose binding cannot meet its placement: pin is the image it would boot.
// Nothing is made and the request_id stays free (RefusedPlacement).
func placementRefused(b computeapi.RunTarget, d *computeapi.RunTargetDescribe, req computeapi.AcquireRunTargetRequest, pin string) error {
	p := req.Placement
	if p == nil {
		return nil
	}
	if p.ImageDigest != "" && pinDigest(pin) != p.ImageDigest {
		where := "its pins"
		if b.Host != "" {
			where = b.Host + "'s advert"
		}
		why := "names it not, or not as the first pin of its name"
		if pin == "" {
			why = "names no pin of the image asked for"
		}
		return markRefused(api.Errorf(api.CodeBadRequest, "run target %s cannot boot image %s: %s %s", b.Name, p.ImageDigest, where, why).
			WithHint("ask a binding that lends that digest, or name the digest it lends"), computeapi.RefusedPlacement)
	}
	if p.VM && !whole(d) {
		return markRefused(api.Errorf(api.CodeBadRequest, "run target %s makes no box that is a VM of its own (its driver lists no %s capability)", b.Name, protocol.CapVM),
			computeapi.RefusedPlacement)
	}
	return nil
}

// placementLapsed answers a retry of an acquire whose row has no handle
// (cut off before its driver answered) when its binding no longer meets the
// placement (refused). Whether the first try made a box is the driver's
// list's to say: nothing found frees the key (the refusal stands, marked);
// a box found is never handed out but released, since its making can no
// longer be checked; an unanswered list keeps the row, as a cut-off does,
// for a later retry.
func (s *Service) placementLapsed(ctx context.Context, project string, db *sql.DB, b computeapi.RunTarget, requestID string, refused error) (any, error) {
	ctx = context.WithoutCancel(ctx)
	h, found, err := s.reconcile(ctx, b, requestID)
	switch {
	case err != nil:
		return nil, api.Errorf(api.CodeUnavailable, "run target %s no longer meets this acquire's placement, and whether its first try made a box is unknown (%s): retry with the same request_id", b.Name, errText(err))
	case !found:
		if err := deleteAcquiring(ctx, db, b.Name, requestID); err != nil {
			return nil, err
		}
		return nil, refused
	}
	// Kept acquiring with its handle: never ready, released by the sweep or its holder should this fail.
	if err := s.record(ctx, project, db, b.Name, requestID, upd{handle: h.Handle, state: stateAcquiring, expiresAt: h.ExpiresAt}); err != nil {
		return nil, err
	}
	if err := s.releaseRow(ctx, project, db, b, h.Handle, requestID, nil); err != nil {
		return nil, api.Errorf(api.CodeInternal, "run target %s no longer meets this acquire's placement; its first try made %s, which was not released (%s)", b.Name, h.Handle, errText(err))
	}
	return nil, api.Errorf(api.CodeConflict, "run target %s no longer meets this acquire's placement; released %s, which its first try made", b.Name, h.Handle).
		WithHint("acquire with a new request_id")
}

// placementReceipt is the answer's receipt for an acquire that named a
// placement, from what its row recorded: the booted digest, and whether
// the check found the vm capability when the request was recorded (and
// on every retry before the driver answered). replayed is a repeat of an
// acquire that already had its handle (a reconnect).
func placementReceipt(b computeapi.RunTarget, rw row, req computeapi.AcquireRunTargetRequest, replayed bool) *computeapi.BoxPlacementReceipt {
	if req.Placement == nil {
		return nil
	}
	return &computeapi.BoxPlacementReceipt{ImageDigest: rw.ImageDigest, VM: rw.placementVM, Host: b.Host, Replayed: replayed}
}
