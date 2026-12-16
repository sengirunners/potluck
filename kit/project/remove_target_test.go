package project

import (
	"strings"
	"testing"
)

// RemoveTarget.Names answers as Registry.Lookup does for every spelling of a
// project's reference, and for others'.
func TestRemoveTargetNamesAgreesWithLookup(t *testing.T) {
	f := newFixture(t)
	f.reg.mu.RLock()
	target := RemoveTarget{ProjectRef: f.orchid.Ref(), file: f.reg.byID[f.orchid.ID].file}
	f.reg.mu.RUnlock()
	for _, ref := range []string{"orchid", "ORCHID", f.orchid.ID, strings.ToLower(f.orchid.ID), "side", f.side.ID, "", "nope"} {
		p, ok := f.reg.Lookup(ref)
		if want := ok && p.ID == target.ID; target.Names(ref) != want {
			t.Errorf("Names(%q) = %v, Lookup says %v", ref, !want, want)
		}
	}
}
