package menubar

import (
	"slices"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/protocol"
)

// The setup window never says all is well when no driver answers for what
// this Mac shares.
func TestSetupViewNoDriverAnswers(t *testing.T) {
	f := viewCases(t)["lending"]
	f.Targets = []computeapi.RunTargetView{{RunTarget: computeapi.RunTarget{Name: "c2", Kind: "box"}, Error: "dead"}}
	const said = "Potluck can't reach what this Mac lends"
	rows := func(v SetupView) (out []string) {
		for _, r := range v.Sections[0].Rows {
			out = append(out, r.Text)
		}
		return out
	}

	s := Build(f).Setup
	if v := s.View; v.Heading != "This Mac needs attention" || !strings.Contains(v.Lead, "Restart your Mac") ||
		!slices.Contains(rows(v), said) || !strings.Contains(v.Details, "c2: dead") || s.NextID != "lending" {
		t.Errorf("window %+v, next %q", v, s.NextID)
	}
	if slices.ContainsFunc(rows(s.View), func(r string) bool { return strings.HasPrefix(r, "Lends ") }) {
		t.Errorf("it says it lends: %v", rows(s.View))
	}

	// Paused by the person: the heading is the pause's, the line still says it.
	f.Host = &protocol.HostStatus{Mode: protocol.HostClosed, State: "closed"}
	if v := Build(f).Setup.View; v.Heading != "Lending is paused" || !slices.Contains(rows(v), said) {
		t.Errorf("paused: %+v", v)
	}
}

// A setup cut off says it holds no reason of its own; one blocked holds one.
func TestSetupCutOffHasNoReason(t *testing.T) {
	cases := viewCases(t)
	for name, want := range map[string]bool{"cut off at images": true, "blocked at images": false} {
		if got := check(Build(cases[name]).Setup, "setup").NoReason; got != want {
			t.Errorf("%s: no reason %t, want %t", name, got, want)
		}
	}
}

// A full disk leaves the last setup's record empty: the window says it could
// not be written and to check the disk, not only that it cannot tell.
func TestSetupViewEmptyRecordSaysDisk(t *testing.T) {
	f := viewCases(t)["unreadable record"]
	if v := Build(f).Setup.View; strings.Contains(v.Lead, "disk") {
		t.Errorf("a record that is not empty names the disk: %q", v.Lead)
	}
	f.Setup.RunErr, f.Setup.RunEmpty = "host-setup.json: the record is empty: the last run could not write it", true
	if v := Build(f).Setup.View; !strings.Contains(v.Lead, "write down how the last setup went") || !strings.Contains(v.Lead, "disk has free space") {
		t.Errorf("empty record: heading %q, lead %q", v.Heading, v.Lead)
	}
}
