package agenttasks

// Exact placement for an agent task (docs/agent-tasks.md, Exact placement;
// zm-eakh.12.7.16.11): a task may require a sandbox that boots one exact
// image digest and is a VM with a kernel of its own. The daemon checks both
// before it records or makes anything (computeapi.BoxPlacement); the client
// checks the receipt it answers before anything of the task enters the box.

import (
	"fmt"
	"regexp"

	"github.com/sengirunners/potluck/computeapi"
)

var digestRe = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// PlacementError is a placement a task cannot take, or a receipt that does
// not prove the one it asked for. Nothing of the task entered a box.
type PlacementError struct{ Why string }

func (e *PlacementError) Error() string { return e.Why }

// CheckPlacement reports what is wrong with a placement's shape, before
// anything is read or placed. The zero placement asks for nothing.
func CheckPlacement(p computeapi.BoxPlacement) error {
	if p.ImageDigest != "" && !digestRe.MatchString(p.ImageDigest) {
		return &PlacementError{Why: "--image-digest must be sha256:<64 lowercase hex>; nothing was placed"}
	}
	return nil
}

// VerifyReceipt checks an acquire's placement receipt against what was
// asked: a receipt must be there (a daemon older than placement answers
// none, having checked nothing), its digest must be the one asked for, and
// a VM asked for must be one the binding's driver reported. It never
// passes a receipt it cannot read as the one asked for.
func VerifyReceipt(want computeapi.BoxPlacement, got *computeapi.BoxPlacementReceipt) error {
	switch {
	case got == nil:
		return &PlacementError{Why: "the sandbox came back with no placement receipt (a daemon that does not check placement); it was not used"}
	case want.ImageDigest != "" && got.ImageDigest != want.ImageDigest:
		booted := got.ImageDigest
		if booted == "" {
			booted = "no digest"
		}
		return &PlacementError{Why: fmt.Sprintf("the sandbox booted %s, not the required image %s; it was not used", booted, want.ImageDigest)}
	case want.VM && !got.VM:
		return &PlacementError{Why: "the sandbox's receipt does not report a VM of its own; it was not used"}
	}
	return nil
}
