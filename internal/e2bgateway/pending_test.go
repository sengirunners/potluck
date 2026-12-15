package e2bgateway

import (
	"bytes"
	"context"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
)

func TestReclaimAfterBudget(t *testing.T) {
	for _, mode := range []string{"outage", "busy", "unsupported", "release", "forbidden"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			h.g.cfg.KeyMax = 1
			h.g.reclaimWithin = 80 * time.Millisecond
			var asked []string
			madeThenLost(h, lostAnswer, &asked)
			s := spyOn(h)
			switch mode {
			case "outage", "release", "forbidden":
				s.fail = func(v string, _ int) error {
					if mode == "forbidden" {
						return api.Errorf(api.CodeForbidden, "access suspended")
					}
					if v == "list" && mode == "outage" || v == "release" && mode == "release" {
						return lostAnswer
					}
					return nil
				}
			default:
				s.list = func(_, id string) (computeapi.RunTargetHandles, error) {
					return computeapi.RunTargetHandles{Actor: "me", Handles: []computeapi.RunTargetHandle{ownRow(id, "", "acquiring")}}, nil
				}
				s.canc = func(_, id string) (computeapi.RunTargetAcquireCancel, error) {
					if mode == "unsupported" {
						return computeapi.RunTargetAcquireCancel{}, api.Errorf(api.CodeNotImplemented, "no cancel")
					}
					return computeapi.RunTargetAcquireCancel{RequestID: id, State: "ready"}, nil
				}
			}
			lostCreate(t, h)
			if len(asked) != 1 || len(liveBoxes(t, h)) != 1 {
				t.Fatal("expected one stranded box")
			}
			if w, _, _ := h.createAs(t, testKey, ""); w.Code != 429 {
				t.Fatalf("quota while live: %d", w.Code)
			}
			h.g.close()
			h.restart(t)
			s = spyOn(h)
			h.g.reclaimWithin = 15 * time.Second
			// Hold the first list answer until the sweep has released the
			// box and dropped its record. A stale answer must not recreate it.
			swept := make(chan struct{})
			if mode == "release" {
				handle := liveBoxes(t, h)[0]
				lookup := make(chan struct{})
				release := h.g.calls.release
				h.g.calls.release = func(ctx context.Context, c *client.Client, target, id string) (computeapi.RunTargetRelease, error) {
					select {
					case <-lookup:
					case <-ctx.Done():
						return computeapi.RunTargetRelease{}, ctx.Err()
					}
					return release(ctx, c, target, id)
				}
				s.list = func(target, id string) (computeapi.RunTargetHandles, error) {
					if len(s.of("list")) == 1 {
						close(lookup)
						<-swept
						return computeapi.RunTargetHandles{Actor: "me", Handles: []computeapi.RunTargetHandle{ownRow(id, handle, "ready")}}, nil
					}
					return computeclient.HandlesPage(context.Background(), h.owner, target, computeclient.HandleFilter{Request: id})
				}
			}
			h.sweep(false)
			close(swept)
			h.g.bg.idle()
			if !slices.Equal(slices.Compact(s.of("list")), asked) || len(s.of("release")) != 1 || len(liveBoxes(t, h)) != 0 {
				t.Fatalf("asked %v, lookup %v, live %v", asked, s.of("list"), liveBoxes(t, h))
			}
			h.restart(t)
			if len(h.g.pending.Requests) != 0 {
				t.Fatal("cleanup still pending")
			}
			if w, _, _ := h.createAs(t, testKey, ""); w.Code != 201 {
				t.Fatalf("quota after cleanup: %d %s", w.Code, w.Body)
			}
		})
	}
}

func TestReclaimRateLimitSurvivesRestart(t *testing.T) {
	h := newHarness(t)
	now := time.Now()
	var asked []string
	for n := range 3 {
		h.g.now = func() time.Time { return now }
		h.g.reclaimWithin = 60 * time.Millisecond
		s := spyOn(h)
		lostBeforeSent(h, lostAnswer, &asked)
		switch n {
		case 0:
			s.canc = func(string, string) (computeapi.RunTargetAcquireCancel, error) {
				return computeapi.RunTargetAcquireCancel{}, api.Errorf(api.CodeRateLimited, "wait").WithRetryAfter(90)
			}
			lostCreate(t, h)
			if len(s.of("cancel")) != 1 {
				t.Fatal(s.calls)
			}
		case 1:
			lostCreate(t, h)
			if len(s.of("cancel")) != 0 || len(s.of("list")) == 0 {
				t.Fatal(s.calls)
			}
		case 2:
			h.g.reclaimWithin = 5 * time.Second
			now = now.Add(91 * time.Second)
			h.sweep(false)
			h.g.bg.idle()
			got := s.of("cancel")
			slices.Sort(got)
			slices.Sort(asked)
			if !slices.Equal(got, asked) {
				t.Fatalf("cancel %v, want %v", got, asked)
			}
		}
		h.g.close()
		h.restart(t)
	}
}

func TestReclaimOneWorkerPerKey(t *testing.T) {
	h := newHarness(t)
	var asked []string
	lostBeforeSent(h, lostAnswer, &asked)
	s := spyOn(h)
	started := make(chan struct{}, 4)
	release := make(chan struct{})
	s.list = func(_, _ string) (computeapi.RunTargetHandles, error) {
		started <- struct{}{}
		<-release
		return computeapi.RunTargetHandles{Actor: "me"}, nil
	}
	for range 3 {
		if w, _, _ := h.createAs(t, testKey, ""); w.Code != 503 {
			t.Fatal(w.Code)
		}
	}
	<-started
	h.sweep(false)
	select {
	case <-started:
		t.Error("parallel cleanup for one key")
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	h.g.bg.idle()
	if len(s.of("cancel")) != 3 {
		t.Fatal(s.calls)
	}
}

func TestReclaimOnlyWithOriginalKey(t *testing.T) {
	h := newHarness(t)
	var asked []string
	madeThenLost(h, lostAnswer, &asked)
	h.g.close()
	lostCreate(t, h)
	if err := os.WriteFile(h.g.cfg.KeysFile, []byte(testKey2+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	h.restart(t)
	s := spyOn(h)
	h.sweep(false)
	h.g.bg.idle()
	if len(s.calls) != 0 || len(liveBoxes(t, h)) != 1 {
		t.Fatal("another key reclaimed the box")
	}
	h.twoKeys(t)
	h.sweep(false)
	h.g.bg.idle()
	if len(liveBoxes(t, h)) != 0 {
		t.Fatal("original key did not reclaim the box")
	}
}

// Read the state as a replacement process would, while the original
// acquire is still running. The live gateway must leave that request alone.
func TestReclaimInterruptedRemoteAcquire(t *testing.T) {
	h := newHarness(t)
	h.owner.Project = ""
	h.owner.Cwd = t.TempDir()
	h.restart(t)
	const binding = "sandbox@Lender"
	var rid string
	h.g.acquire = func(ctx context.Context, c *client.Client, _ computeclient.BoxWant, req computeapi.AcquireRunTargetRequest, prep func(context.Context, string, *computeapi.AcquireRunTargetRequest) error) (string, computeapi.RunTargetHandle, error) {
		rid = req.RequestID
		if err := prep(ctx, binding, &req); err != nil {
			t.Fatal(err)
		}
		h.sweep(false)
		h.g.bg.idle()
		b, err := os.ReadFile(h.statePath("reclaims.json"))
		if err != nil || bytes.Contains(b, []byte(testKey)) {
			t.Fatal("missing or unsafe journal", err)
		}
		other := *c
		other.Cwd = t.TempDir()
		for _, cl := range []*client.Client{&other, c} {
			g, err := newGateway(h.g.cfg, cl)
			if err != nil {
				t.Fatal(err)
			}
			s := spyOn(&harness{g: g})
			s.list = func(string, string) (computeapi.RunTargetHandles, error) {
				return computeapi.RunTargetHandles{}, api.Errorf(api.CodeNotFound, "gone")
			}
			g.sweep(context.Background(), false)()
			g.bg.idle()
			g.close()
			got := s.of("list")
			if cl == &other && len(got) != 0 || cl == c && !slices.Equal(got, []string{binding + " " + rid}) {
				t.Fatalf("lookup %v", got)
			}
		}
		return binding, computeapi.RunTargetHandle{}, api.Errorf(api.CodeBadRequest, "done")
	}
	s := spyOn(h)
	h.createAs(t, testKey, "")
	if len(s.calls) != 0 || rid == "" {
		t.Fatalf("live gateway cleanup %v", s.calls)
	}
}

func TestReclaimUnsupportedNeverSent(t *testing.T) {
	h := newHarnessBug(t, "no-acquire-progress")
	var asked []string
	lostBeforeSent(h, lostAnswer, &asked)
	h.g.reclaimWithin = 80 * time.Millisecond
	s := spyOn(h)
	s.canc = func(string, string) (computeapi.RunTargetAcquireCancel, error) {
		return computeapi.RunTargetAcquireCancel{}, api.Errorf(api.CodeNotImplemented, "no cancel")
	}
	lostCreate(t, h)
	if len(s.of("cancel")) != 1 {
		t.Fatal(s.calls)
	}
	h.restart(t)
	h.g.now = func() time.Time { return time.Now().Add(time.Minute) }
	h.g.reclaimWithin = 15 * time.Second
	h.sweep(false)
	h.g.bg.idle()
	h.restart(t)
	if len(h.g.pending.Requests) != 0 {
		t.Fatal("kept an absent request")
	}
}

// A still-running gateway resumes a late cancel after the binding was
// occupied for the entire first round, even if list still has no handle.
func TestReclaimAcrossRounds(t *testing.T) {
	h := newHarness(t)
	var asked []string
	madeThenLost(h, lostAnswer, &asked)
	h.g.reclaimWithin = 100 * time.Millisecond
	s := spyOn(h)
	s.list = func(_, id string) (computeapi.RunTargetHandles, error) {
		return computeapi.RunTargetHandles{Actor: "me", Handles: []computeapi.RunTargetHandle{ownRow(id, "", "acquiring")}}, nil
	}
	s.canc = func(_, id string) (computeapi.RunTargetAcquireCancel, error) {
		return computeapi.RunTargetAcquireCancel{State: "ready", RequestID: id}, nil
	}
	lostCreate(t, h)
	if len(s.of("cancel")) == 0 || len(liveBoxes(t, h)) != 1 {
		t.Fatal(s.calls)
	}
	s.canc = nil
	h.g.reclaimWithin = 15 * time.Second
	for deadline := time.Now().Add(4 * time.Second); time.Now().Before(deadline); {
		h.sweep(false)
		h.g.bg.idle()
		if len(s.of("release")) > 0 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if len(asked) != 1 || len(s.of("release")) != 1 || len(liveBoxes(t, h)) != 0 {
		t.Fatalf("acquires %v, cleanup %v", asked, s.calls)
	}
}
