package runtarget_test

import (
	"context"
	"net/http"
	"net/url"
	"slices"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/runtarget"
)

// An authority keeps its hosts' adverts in memory, so after a start it
// lists their targets back only as each beats again. Until a host could
// have been heard (advertStale), its list says it is still filling and a
// target missing from it is not listed yet (unavailable, ask again), never
// not found. A pool no other machine joined has nothing to wait for, and
// after advertStale a miss is a miss.
func TestRestartedAuthorityIsStillFilling(t *testing.T) {
	rp := newRelayPair(t)
	ctx := context.Background()
	if err := rp.svc.Restarted(ctx, rp.project, time.Second); err != nil {
		t.Fatal(err)
	}
	gone := func(when string) {
		t.Helper()
		if l, err := computeclient.RunTargets(ctx, rp.owner, false); err != nil || l.Filling {
			t.Fatalf("%s: filling %v, %v", when, l.Filling, err)
		}
		if _, err := computeclient.FindRunTarget(ctx, rp.owner, "box", lent); !api.IsCode(err, api.CodeNotFound) {
			t.Errorf("%s: the client's lookup of %s: %v, want not found", when, lent, err)
		}
		if _, err := computeclient.DescribeRunTarget(ctx, rp.owner, lent); !api.IsCode(err, api.CodeNotFound) {
			t.Errorf("%s: the daemon's lookup of %s: %v, want not found", when, lent, err)
		}
		if _, err := computeclient.PlaceBox(ctx, rp.owner, computeclient.BoxWant{}); !api.IsCode(err, api.CodeNotFound) {
			t.Errorf("%s: placement with nothing listed: %v, want not found", when, err)
		}
	}
	gone("just started, no other machine joined")

	if err := rp.svc.JoinReplica(ctx, rp.project, "lender"); err != nil {
		t.Fatal(err)
	}
	l, err := computeclient.RunTargets(ctx, rp.owner, false)
	if err != nil || !l.Filling || slices.ContainsFunc(l.Targets, func(v computeapi.RunTargetView) bool { return v.Name == lent }) {
		t.Fatalf("just started: filling %v, %+v, %v; want filling, without %s", l.Filling, l.Targets, err, lent)
	}
	notYet := func(what string, err error) {
		t.Helper()
		if n, ok := computeapi.NotListed(err); !api.IsCode(err, api.CodeUnavailable) || !ok || n == "" {
			t.Errorf("%s while filling: %v, want unavailable, marked not listed", what, err)
		}
	}
	_, err = computeclient.FindRunTarget(ctx, rp.owner, "box", lent)
	notYet("the client's lookup of "+lent, err)
	_, err = computeclient.ResolveRunTarget(ctx, rp.owner, "box", "lender", "")
	notYet("--on lender", err)
	_, err = computeclient.DescribeRunTarget(ctx, rp.owner, lent)
	notYet("the daemon's lookup of "+lent, err)
	_, _, err = computeclient.AcquireBox(ctx, rp.owner, computeclient.BoxWant{On: lent}, computeapi.AcquireRunTargetRequest{RequestID: "early"}, nil)
	notYet("an acquire on "+lent, err)
	err = rp.owner.Do(ctx, http.MethodPost, "/v0/run_targets/"+url.PathEscape(lent)+"/acquire", computeapi.AcquireRunTargetRequest{RequestID: "early"}, nil)
	notYet("the daemon's acquire on "+lent, err)
	if !computeclient.MadeNothing(err) {
		t.Errorf("the daemon's acquire on %s: %v, want marked as made nothing", lent, err)
	}
	if _, err = computeclient.PlaceBox(ctx, rp.owner, computeclient.BoxWant{}); !api.IsCode(err, api.CodeUnavailable) {
		t.Errorf("placement with nothing listed yet: %v, want unavailable", err)
	}

	if err := rp.svc.Restarted(ctx, rp.project, runtarget.AdvertStale()); err != nil {
		t.Fatal(err)
	}
	gone("a minute on")
}
