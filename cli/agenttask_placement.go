package cli

import (
	"github.com/spf13/cobra"

	"github.com/sengirunners/potluck/agenttasks"
	"github.com/sengirunners/potluck/computeapi"
)

// checkPlacement takes --image-digest and --vm, before a prompt or a
// credential is read or anything placed. The zero placement leaves the
// acquire as it was (o.placement nil).
func (o *agentTaskOptions) checkPlacement(cmd *cobra.Command, p computeapi.BoxPlacement) error {
	// An empty shell expansion must not silently disable an explicit pin.
	if cmd.Flags().Changed("image-digest") && p.ImageDigest == "" {
		return &agenttasks.PlacementError{Why: "--image-digest must be sha256:<64 lowercase hex>; nothing was placed"}
	}
	if p == (computeapi.BoxPlacement{}) {
		return nil
	}
	if err := agenttasks.CheckPlacement(p); err != nil {
		return err
	}
	// The daemon takes no placement with a database recipe's image or
	// dependency layers (their boxes are made before this one).
	for _, flag := range []string{"database", "deps"} {
		if cmd.Flags().Changed(flag) {
			return &agenttasks.PlacementError{Why: "--image-digest and --vm are not taken with --" + flag + "; nothing was placed"}
		}
	}
	o.placement = &p
	return nil
}
