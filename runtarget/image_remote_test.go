package runtarget_test

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/runtarget"
)

// The authority sees a cleaned heartbeat. The host still boots only its
// actual binding's image, and the authority checks the digest it gets back.
func TestRemoteBoxImage(t *testing.T) {
	ctx := context.Background()
	rp := newRelayPair(t)
	project, err := rp.owner.GetProject(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	ads := rp.svc.HostAdverts(ctx, rp.project)
	var names []string
	var releases int
	rp.svc.FakeHost(rp.project, "lender", ads, func(ctx context.Context, op computeapi.RunTargetOp) (json.RawMessage, error) {
		switch op.Verb {
		case "acquire":
			var a struct{ Image string }
			if err := json.Unmarshal(op.Args, &a); err != nil {
				return nil, err
			}
			names = append(names, a.Image)
		case "release":
			releases++
		}
		res, err := rp.svc.HostCall(ctx, rp.project, op.Binding, op.Verb, op.ID, op.Args)
		return runtarget.AsRelayed(op.Verb, res, err)
	})
	other := "other@sha256:" + strings.Repeat("a", 64)
	stale := "ref-image@sha256:" + strings.Repeat("b", 64)
	for _, tc := range []struct {
		name            string
		pins            []string
		image, template string
		sent            []string
		wantErr         string
	}{
		{"explicit", []string{other, refPin}, "ref-image", "", []string{"ref-image"}, ""},
		{"first-match", []string{refPin, stale}, "ref-image", "", []string{"ref-image"}, ""},
		{"missing", []string{other}, "ref-image", "", nil, "not one of"},
		{"malformed", []string{"ref-image@sha256:bad"}, "ref-image", "", nil, "no images"},
		{"raw-pin", []string{refPin}, refPin, "", nil, "not one of"},
		{"both", []string{refPin}, "ref-image", "agent", nil, "not both"},
		{"not-on-host", []string{other}, "other", "", []string{"other"}, "not one of"},
		{"stale", []string{stale}, "ref-image", "", []string{"ref-image"}, "released"},
		{"default", nil, "", "", []string{""}, ""},
		{"template", nil, "", "agent", []string{"ghcr.io/sengirunners/potluck-box-agent"}, "not one of"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ads[0].Describe.Images = tc.pins
			if err := rp.svc.Beat(ctx, project, "lender", ads); err != nil {
				t.Fatal(err)
			}
			names = nil
			releases = 0
			h, err := computeclient.AcquireRunTarget(ctx, rp.owner, lent, computeapi.AcquireRunTargetRequest{RequestID: tc.name, Image: tc.image, Template: tc.template, TTLS: 60})
			if !slices.Equal(names, tc.sent) {
				t.Fatalf("relayed images %q, want %q: %v", names, tc.sent, err)
			}
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) || h.Handle != "" {
					t.Fatalf("want refusal %q, got %+v %v", tc.wantErr, h, err)
				}
				if tc.name == "stale" && releases != 1 {
					t.Fatalf("stale image released %d times", releases)
				}
				if len(tc.sent) == 0 && !api.IsCode(err, api.CodeBadRequest) {
					t.Fatalf("want bad_request: %v", err)
				}
				return
			}
			if err != nil || h.ImageDigest != strings.TrimPrefix(refPin, "ref-image@") {
				t.Fatalf("got %+v %v", h, err)
			}
			if _, err := computeclient.ReleaseRunTarget(ctx, rp.owner, lent, idOf(h.Handle)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// If a mismatched box cannot be ended immediately, its handle is for
// cleanup only. A later status, retry or progress read cannot hand it out.
func TestRemoteImageReleaseRetry(t *testing.T) {
	ctx := context.Background()
	rp := newRelayPair(t)
	ads := rp.svc.HostAdverts(ctx, rp.project)
	ads[0].Describe.Images = []string{"ref-image@sha256:" + strings.Repeat("c", 64)}
	releases := 0
	rp.svc.FakeHost(rp.project, "lender", ads, func(ctx context.Context, op computeapi.RunTargetOp) (json.RawMessage, error) {
		if op.Verb == "release" {
			releases++
			if releases == 1 {
				return nil, api.Errorf(api.CodeUnavailable, "relay interrupted")
			}
		}
		res, err := rp.svc.HostCall(ctx, rp.project, op.Binding, op.Verb, op.ID, op.Args)
		return runtarget.AsRelayed(op.Verb, res, err)
	})
	req := computeapi.AcquireRunTargetRequest{RequestID: "drift", Image: "ref-image", TTLS: 60}
	if _, err := computeclient.AcquireRunTarget(ctx, rp.owner, lent, req); err == nil || !strings.Contains(err.Error(), "did not release") {
		t.Fatalf("first release: %v", err)
	}
	rows, err := computeclient.RunTargetHandles(ctx, rp.owner, lent, true)
	if err != nil || len(rows) != 1 || rows[0].State == "ready" {
		t.Fatalf("cleanup pending: %+v %v", rows, err)
	}
	id := idOf(rows[0].Handle)
	if st, err := rp.status(rows[0]); err != nil || st == "ready" {
		t.Fatalf("status %q %v", st, err)
	}
	if _, err := computeclient.ExecRunTarget(ctx, rp.owner, lent, id, computeapi.ExecRunTargetRequest{Argv: []string{"true"}}); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("exec: %v", err)
	}
	if _, err := computeclient.RenewRunTarget(ctx, rp.owner, lent, id, 60); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("renew: %v", err)
	}
	if _, err := computeclient.RunTargetAcquireProgress(ctx, rp.owner, lent, req.RequestID, ""); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("progress: %v", err)
	}
	if _, err := computeclient.AcquireRunTarget(ctx, rp.owner, lent, req); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("retry: %v", err)
	}
	rp.svc.Sweep(ctx)
	if st, err := rp.status(rows[0]); err != nil || st != "released" || releases != 2 {
		t.Fatalf("after sweep: %q %v, releases %d", st, err, releases)
	}
}
