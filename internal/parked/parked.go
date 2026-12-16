// Package parked is a test helper: it waits until a goroutine is blocked
// where a test expects it, read from the running goroutines' stacks.
package parked

import (
	"runtime"
	"strings"
	"testing"
	"time"
)

// Wait waits up to 10 s until some goroutine's stack has every one of
// frames (substrings of its trace, e.g. "events.(*Bus).Publish" and
// "sync.(*Mutex).Lock"), and fails t if none does.
func Wait(t testing.TB, frames ...string) {
	t.Helper()
	buf := make([]byte, 1<<20)
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
		for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
			all := true
			for _, f := range frames {
				all = all && strings.Contains(g, f)
			}
			if all {
				return
			}
		}
	}
	t.Fatalf("no goroutine parked in %v", frames)
}
