package vmhost

import (
	"strings"
	"testing"
	"time"
)

// A command that outlives its wait was stopped by us: the error says it timed
// out, not "signal: killed", which reads as a crash (zm-aumm).
func TestBoundedHostCommandSaysTimedOut(t *testing.T) {
	_, err := boundedHostCommand(100*time.Millisecond, "sleep", "30")
	if err == nil || !strings.Contains(err.Error(), "timed out") || strings.Contains(err.Error(), "killed") {
		t.Fatalf("err = %v", err)
	}
}
