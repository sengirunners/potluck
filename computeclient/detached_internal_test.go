package computeclient

import (
	"testing"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
)

// An answer that does not fit this request, or says more than it shows, is
// never a box and never a refusal.
func TestSettleFalseAnswers(t *testing.T) {
	h := &computeapi.RunTargetHandle{Handle: "box:a/1", State: "ready"}
	for name, c := range map[string]struct {
		p    computeapi.RunTargetAcquireProgress
		done bool
	}{
		"another request":        {computeapi.RunTargetAcquireProgress{RequestID: "x", Target: "a", Outcome: "ready", Handle: h.Handle, Result: h}, false},
		"another target":         {computeapi.RunTargetAcquireProgress{RequestID: "k", Target: "b", Outcome: "ready", Handle: h.Handle, Result: h}, false},
		"no outcome, old ready":  {computeapi.RunTargetAcquireProgress{RequestID: "k", Target: "a", State: "ready", Handle: h.Handle}, false},
		"a word not known":       {computeapi.RunTargetAcquireProgress{RequestID: "k", Target: "a", Outcome: "fine", Handle: h.Handle, Result: h}, false},
		"ready without a result": {computeapi.RunTargetAcquireProgress{RequestID: "k", Target: "a", Outcome: "ready", Handle: h.Handle}, true},
		"ready without a handle": {computeapi.RunTargetAcquireProgress{RequestID: "k", Target: "a", Outcome: "ready", Result: h}, true},
		"another target's box":   {computeapi.RunTargetAcquireProgress{RequestID: "k", Target: "a", Outcome: "ready", Handle: "box:b/1", Result: &computeapi.RunTargetHandle{Handle: "box:b/1"}}, true},
		"refused without why":    {computeapi.RunTargetAcquireProgress{RequestID: "k", Target: "a", Outcome: "refused"}, true},
	} {
		got, done, err := settle(&Unresolved{RequestID: "k", Target: "a"}, c.p)
		if got.Handle != "" || done != c.done || done && err == nil || MadeNothing(err) {
			t.Errorf("%s: %+v %t %v", name, got, done, err)
		}
	}
	for _, outcome := range []string{"ready", "refused", "cancelled", "ended", "unknown"} {
		p := computeapi.RunTargetAcquireProgress{RequestID: "k", Target: "a", Attempt: "1", Outcome: outcome, Handle: h.Handle, Result: h, Refusal: &api.Error{Code: "unavailable"}}
		if _, done, err := settle(&Unresolved{RequestID: "k", Target: "a", Attempt: "2"}, p); done || err != nil {
			t.Errorf("another attempt's %s: %t %v", outcome, done, err)
		}
		if _, done, _ := settle(&Unresolved{RequestID: "k", Target: "a", Attempt: "1"}, p); !done {
			t.Errorf("its own %s is not taken", outcome)
		}
	}
	if settledError(&api.Error{Code: api.CodeInternal, HTTPStatus: 524}) || settledError(&api.Error{Code: api.CodeUnavailable, HTTPStatus: 503}) {
		t.Error("a proxy's answer taken for the daemon's refusal")
	}
}
