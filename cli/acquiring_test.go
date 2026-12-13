package cli

import (
	"github.com/sengirunners/potluck/computeapi"
	"strings"
	"testing"
)

func TestPrintAcquiring(t *testing.T) {
	for _, unconfirmed := range []bool{true, false} {
		var out strings.Builder
		a := &app{host: Host{Prefix: "potluck", Stdout: &out}}
		h := computeapi.RunTargetHandle{Actor: "alice", Target: "small", State: "acquiring", AcquireUnconfirmed: unconfirmed, Created: "2026-01-01T00:00:00Z"}
		if err := a.printHandle(h, true); err != nil {
			t.Fatal(err)
		}
		s := out.String()
		if !strings.Contains(s, "small acquiring by=alice requested="+h.Created) || strings.Contains(s, "expires=") || strings.Contains(s, "unconfirmed") != unconfirmed {
			t.Errorf("unconfirmed=%v: %q", unconfirmed, s)
		}
	}
}
