package runners_test

import (
	"context"
	"testing"

	"github.com/sengirunners/potluck/runners"
)

// A host out of touch for a moment costs a job nothing: its credential is
// asked for again, and the marker follows.
func TestJobGrantHostAwayForAMoment(t *testing.T) {
	tries, back, restore := runners.HostAwayFrom(0)
	t.Cleanup(restore) // before the fixture's cleanup, so it runs after it
	df := newDoorFixture(t, true, grantGH)
	df.set(func(d *doorGitHub) { d.runs[780] = doorRun{event: "push", branch: "main", sha: mainSHA} })
	df.served(t, 7801, 780, 1)
	df.deliver(t, "workflow_job", df.startOn(7801, 780, "acme/app", "potluck-a1-7801"))
	eventually(t, "asked again", func() bool { return tries() >= 2 })
	if df.marked() {
		t.Fatal("the marker was written before the credential")
	}
	back()
	eventually(t, "the marker", df.marked)
	if all, rev := df.issued(); len(all) != 1 || len(rev) != 0 {
		t.Fatalf("issued %+v, revoked %v; want one live token", all, rev)
	}
}

// A job that completes while its box's host is out of touch gets nothing
// more once the host is back, and what its box got before is revoked while
// the host is still away.
func TestJobGrantCompletedWhileTheHostIsAway(t *testing.T) {
	tries, back, restore := runners.HostAwayFrom(1)
	t.Cleanup(restore)
	df := newDoorFixture(t, true, grantGH, [2]string{"GH_ISSUES", "issues"})
	df.set(func(d *doorGitHub) { d.runs[790] = doorRun{event: "push", branch: "main", sha: mainSHA} })
	df.served(t, 7901, 790, 1)
	df.deliver(t, "workflow_job", df.startOn(7901, 790, "acme/app", "potluck-a1-7901"))
	eventually(t, "the second asked again", func() bool { return tries() >= 2 })
	df.deliver(t, "workflow_job", jobEvent("completed", 7901, 790, "acme/app", true, "self-hosted", "sengi"))
	eventually(t, "the issue over", func() bool {
		return df.svc.Undone(context.Background()) == 0 && df.svc.IssuingNow() == 0
	})
	eventually(t, "the first token revoked", func() bool { _, rev := df.issued(); return len(rev) == 1 })
	back()
	if all, _ := df.issued(); len(all) != 1 || df.marked() {
		t.Fatalf("issued %+v, marked %v; want nothing after the completion", all, df.marked())
	}
}
