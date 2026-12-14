package cli

import (
	"strings"
	"testing"

	"github.com/sengirunners/potluck/computeapi"
)

// sandbox create's --image-digest and --vm send the acquire's placement;
// without them it sends none (zm-eakh.12.7.16.9).
func TestSandboxCreatePlacementFlags(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	digest := "sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name string
		args []string
		want *computeapi.BoxPlacement
	}{
		{"none", nil, nil},
		{"both", []string{"--image-digest", digest, "--vm"}, &computeapi.BoxPlacement{ImageDigest: digest, VM: true}},
		{"vm", []string{"--vm"}, &computeapi.BoxPlacement{VM: true}},
		{"digest", []string{"--image-digest", digest}, &computeapi.BoxPlacement{ImageDigest: digest}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var asks []databaseCLIAsk
			calls := 0
			_ = databaseCLI(t, &asks, &calls, append([]string{"sandbox", "create"}, tc.args...)...)
			if len(asks) == 0 {
				t.Fatal("no acquire was sent")
			}
			for _, a := range asks {
				got := a.request.Placement
				if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
					t.Fatalf("%s: placement %+v, want %+v", a.target, got, tc.want)
				}
			}
		})
	}
}

func TestSandboxPlacementEmptyDigest(t *testing.T) {
	for _, args := range [][]string{{"--image-digest="}, {"--vm", "--image-digest", ""}} {
		var asks []databaseCLIAsk
		calls := 0
		err := databaseCLI(t, &asks, &calls, append([]string{"sandbox", "create"}, args...)...)
		if err == nil || !strings.Contains(err.Error(), "--image-digest") || len(asks) != 0 {
			t.Fatalf("args %q: err %v, acquires %d", args, err, len(asks))
		}
	}
}
