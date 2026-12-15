package e2bgateway

import (
	"bytes"
	"context"
	"errors"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
)

// lostAnswer is the daemon's error for an acquire whose answer never came.
var lostAnswer = &api.Error{Code: api.CodeUnavailable, Message: "the daemon stopped or restarted during this request"}

// idle waits until no background work runs (tests only: nothing starts more).
func (b *background) idle() { b.wg.Wait() }

// spy records the reclaim's daemon calls ("list", "cancel", "release", each
// with its target and request or handle id) and asks the daemon for real,
// unless fail gives an error for the nth call of a verb (from 1) or a stand-in
// answers it.
type spy struct {
	mu    sync.Mutex
	calls []string
	n     map[string]int
	fail  func(verb string, n int) error
	list  func(target, rid string) (computeapi.RunTargetHandles, error)
	canc  func(target, rid string) (computeapi.RunTargetAcquireCancel, error)
}

func spyOn(h *harness) *spy {
	s := &spy{n: map[string]int{}}
	h.g.reclaimPause = time.Millisecond
	h.g.calls.list = func(ctx context.Context, c *client.Client, target, rid string) (computeapi.RunTargetHandles, error) {
		if err := s.note("list", target, rid); err != nil {
			return computeapi.RunTargetHandles{}, err
		}
		if s.list != nil {
			return s.list(target, rid)
		}
		return computeclient.HandlesPage(ctx, c, target, computeclient.HandleFilter{Request: rid})
	}
	h.g.calls.cancel = func(ctx context.Context, c *client.Client, target, rid string) (computeapi.RunTargetAcquireCancel, error) {
		if err := s.note("cancel", target, rid); err != nil {
			return computeapi.RunTargetAcquireCancel{}, err
		}
		if s.canc != nil {
			return s.canc(target, rid)
		}
		return computeclient.CancelRunTargetAcquire(ctx, c, target, rid, "")
	}
	h.g.calls.release = func(ctx context.Context, c *client.Client, target, id string) (computeapi.RunTargetRelease, error) {
		if err := s.note("release", target, id); err != nil {
			return computeapi.RunTargetRelease{}, err
		}
		return computeclient.ReleaseRunTarget(ctx, c, target, id)
	}
	return s
}

func (s *spy) note(verb, target, id string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, verb+" "+target+" "+id)
	s.n[verb]++
	if s.fail != nil {
		return s.fail(verb, s.n[verb])
	}
	return nil
}

// of is the calls of verb, each its target and id.
func (s *spy) of(verb string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, c := range s.calls {
		if v, rest, _ := strings.Cut(c, " "); v == verb {
			out = append(out, rest)
		}
	}
	return out
}

// madeThenLost makes the box for real (cut off from the request's ctx, as a
// daemon carries on after its caller left), then answers err: the box is up
// and the gateway never heard of it. It records what it asked.
func madeThenLost(h *harness, err error, asked *[]string) {
	h.g.acquire = func(ctx context.Context, c *client.Client, w computeclient.BoxWant, req computeapi.AcquireRunTargetRequest,
		prep func(context.Context, string, *computeapi.AcquireRunTargetRequest) error) (string, computeapi.RunTargetHandle, error) {
		target, hd, aerr := computeclient.AcquireBox(context.WithoutCancel(ctx), c, w, req, prep)
		if aerr != nil {
			return target, hd, aerr
		}
		*asked = append(*asked, target+" "+req.RequestID)
		if err == nil {
			err = ctx.Err()
		}
		return target, computeapi.RunTargetHandle{}, err
	}
}

// lostBeforeSent answers err for an acquire on "sandbox" that never reached
// the daemon, and records its request id.
func lostBeforeSent(h *harness, err error, asked *[]string) {
	h.g.acquire = func(_ context.Context, _ *client.Client, _ computeclient.BoxWant, req computeapi.AcquireRunTargetRequest,
		prep func(context.Context, string, *computeapi.AcquireRunTargetRequest) error) (string, computeapi.RunTargetHandle, error) {
		if e := prep(context.Background(), "sandbox", &req); e != nil {
			return "sandbox", computeapi.RunTargetHandle{}, e
		}
		*asked = append(*asked, "sandbox "+req.RequestID)
		return "sandbox", computeapi.RunTargetHandle{}, err
	}
}

func liveBoxes(t *testing.T, h *harness) []string {
	t.Helper()
	hs, err := computeclient.RunTargetHandles(context.Background(), h.inproc, "sandbox", true)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, x := range hs {
		// Include acquiring rows: these consume quota even before they are ready.
		out = append(out, x.Handle)
	}
	return out
}

// lostCreate is a keyless create whose acquire was lost: 503 with the
// acquire's error, and the reclaim run to its end.
func lostCreate(t *testing.T, h *harness) {
	t.Helper()
	w, _, _ := h.createAs(t, testKey, "")
	if w.Code != 503 || !strings.Contains(w.Body.String(), lostAnswer.Message) {
		t.Fatalf("create: %d %s, want 503 with the first error", w.Code, w.Body)
	}
	h.g.bg.idle()
}

func noRecords(t *testing.T, h *harness) {
	t.Helper()
	if ids := h.g.life.ids(); len(ids) != 0 {
		t.Fatalf("records left: %v", ids)
	}
}

// TestKeylessLostAnswerEndsTheBox: a keyless create whose acquire answer
// was lost looks its request up on that binding, by its request id,
// releases the box it finds, and acquires nothing.
func TestKeylessLostAnswerEndsTheBox(t *testing.T) {
	h := newHarness(t)
	var asked []string
	madeThenLost(h, lostAnswer, &asked)
	s := spyOn(h)
	lostCreate(t, h)
	if len(asked) != 1 || !strings.HasPrefix(asked[0], "sandbox ") {
		t.Fatalf("acquired %v", asked)
	}
	if got := s.of("list"); len(got) != 1 || got[0] != asked[0] {
		t.Fatalf("looked up %v, want once with the acquire's target and id %q", got, asked[0])
	}
	if got := s.of("cancel"); len(got) != 0 {
		t.Fatalf("cancelled %v though the handle was found", got)
	}
	if live := liveBoxes(t, h); len(live) != 0 {
		t.Fatalf("boxes still up: %v", live)
	}
	noRecords(t, h)
}

// TestKeylessAnswersBeforeTheReclaim: the caller has the acquire's error
// while the reclaim still waits on the daemon.
func TestKeylessAnswersBeforeTheReclaim(t *testing.T) {
	h := newHarness(t)
	var asked []string
	madeThenLost(h, lostAnswer, &asked)
	s := spyOn(h)
	held := make(chan struct{})
	s.fail = func(verb string, n int) error {
		if verb == "list" && n == 1 {
			<-held
		}
		return nil
	}
	answered := make(chan int, 1)
	go func() {
		w, _, _ := h.createAs(t, testKey, "")
		answered <- w.Code
	}()
	select {
	case code := <-answered:
		if code != 503 {
			t.Fatalf("create: %d", code)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the create waited on its reclaim")
	}
	close(held)
	h.g.bg.idle()
	if live := liveBoxes(t, h); len(live) != 0 {
		t.Fatalf("boxes still up: %v", live)
	}
}

// TestKeylessCancelledCreateEndsTheBox: the caller hangs up while the box is
// made; the cleanup runs anyway, past the cancelled request.
func TestKeylessCancelledCreateEndsTheBox(t *testing.T) {
	h := newHarness(t)
	var asked []string
	ctx, cancel := context.WithCancel(context.Background())
	madeThenLost(h, nil, &asked)
	inner := h.g.acquire
	h.g.acquire = func(c context.Context, cl *client.Client, w computeclient.BoxWant, req computeapi.AcquireRunTargetRequest,
		prep func(context.Context, string, *computeapi.AcquireRunTargetRequest) error) (string, computeapi.RunTargetHandle, error) {
		cancel() // hung up mid-acquire
		return inner(c, cl, w, req, prep)
	}
	s := spyOn(h)
	req := httptest.NewRequest("POST", "/v2/sandboxes", bytes.NewReader([]byte(`{"timeout":120}`))).WithContext(ctx)
	req.Header.Set("X-API-Key", testKey)
	h.g.ServeHTTP(httptest.NewRecorder(), req)
	h.g.bg.idle()
	if got := s.of("list"); len(asked) != 1 || len(got) == 0 || got[0] != asked[0] {
		t.Fatalf("acquired %v, looked up %v", asked, got)
	}
	if live := liveBoxes(t, h); len(live) != 0 {
		t.Fatalf("boxes still up: %v", live)
	}
}

// TestReclaimNoRowCancelsTheRequest: an acquire the daemon never recorded
// is cancelled there, and the daemon refuses it when it comes after: no box
// is made for it, then or later.
func TestReclaimNoRowCancelsTheRequest(t *testing.T) {
	h := newHarness(t)
	var asked []string
	lostBeforeSent(h, lostAnswer, &asked)
	s := spyOn(h)
	lostCreate(t, h)
	if got := s.of("cancel"); len(got) != 1 || got[0] != asked[0] {
		t.Fatalf("cancelled %v, want once %q", got, asked[0])
	}
	if got := s.of("release"); len(got) != 0 {
		t.Fatalf("released %v", got)
	}
	rid := strings.TrimPrefix(asked[0], "sandbox ")
	_, err := computeclient.AcquireRunTarget(context.Background(), h.g.keys[0].c, "sandbox", computeapi.AcquireRunTargetRequest{TTLS: 120, RequestID: rid})
	if !api.IsCode(err, api.CodeConflict) || !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("the late acquire: %v, want refused as cancelled", err)
	}
	if live := liveBoxes(t, h); len(live) != 0 {
		t.Fatalf("boxes up: %v", live)
	}
}

// ownRow is a row of the list asked by request rid, as the daemon keys it.
func ownRow(rid, handle, state string) computeapi.RunTargetHandle {
	return computeapi.RunTargetHandle{Target: "sandbox", Actor: "me", RequestID: "0123456789-" + rid, Handle: handle, State: state, Kind: "box"}
}

// TestReclaimHandlelessRowIsCancelled: a request the daemon holds with no
// handle (acquiring, or unconfirmed) is cancelled, never released, and a
// cancel that stands ends the reclaim: the daemon settles the rest.
func TestReclaimHandlelessRowIsCancelled(t *testing.T) {
	h := newHarness(t)
	var asked []string
	lostBeforeSent(h, lostAnswer, &asked)
	s := spyOn(h)
	s.list = func(_, rid string) (computeapi.RunTargetHandles, error) {
		r := ownRow(rid, "", "acquiring")
		r.AcquireUnconfirmed = true
		return computeapi.RunTargetHandles{Actor: "me", Handles: []computeapi.RunTargetHandle{r}}, nil
	}
	s.canc = func(_, rid string) (computeapi.RunTargetAcquireCancel, error) {
		return computeapi.RunTargetAcquireCancel{RequestID: rid, Cancelled: true, State: "cancelled"}, nil
	}
	lostCreate(t, h)
	if got := s.of("cancel"); len(got) != 1 || got[0] != asked[0] {
		t.Fatalf("cancelled %v, want once %q", got, asked[0])
	}
	if got := s.of("release"); len(got) != 0 {
		t.Fatalf("released %v", got)
	}
}

// TestReclaimAcquiringHandleIsReleased: a box the daemon recovered (its row
// acquiring with a handle) is released directly, never cancelled.
func TestReclaimAcquiringHandleIsReleased(t *testing.T) {
	h := newHarness(t)
	var asked []string
	madeThenLost(h, lostAnswer, &asked)
	s := spyOn(h)
	var handle string
	s.list = func(target, rid string) (computeapi.RunTargetHandles, error) {
		l, err := computeclient.HandlesPage(context.Background(), h.g.keys[0].c, target, computeclient.HandleFilter{Request: rid})
		for i := range l.Handles {
			l.Handles[i].State = "acquiring" // as recordFound leaves a box nobody checked
			handle = l.Handles[i].Handle
		}
		return l, err
	}
	lostCreate(t, h)
	_, hid, _ := computeclient.SplitBoxHandle(handle)
	if got := s.of("release"); len(got) != 1 || got[0] != "sandbox "+hid {
		t.Fatalf("released %v, want %s", got, hid)
	}
	if got := s.of("cancel"); len(got) != 0 {
		t.Fatalf("cancelled %v", got)
	}
	if live := liveBoxes(t, h); len(live) != 0 {
		t.Fatalf("boxes still up: %v", live)
	}
	noRecords(t, h)
}

// TestReclaimMatchesTheExactRequest: rows of a longer request id, another
// binding, another actor or a key of another shape are not the request's:
// none is released, and the request is cancelled.
func TestReclaimMatchesTheExactRequest(t *testing.T) {
	h := newHarness(t)
	var asked []string
	lostBeforeSent(h, lostAnswer, &asked)
	s := spyOn(h)
	s.list = func(_, rid string) (computeapi.RunTargetHandles, error) {
		longer := ownRow(rid+"0", "box:sandbox/a", "ready")
		other := ownRow(rid, "box:other/b", "ready")
		other.Target = "other"
		actor := ownRow(rid, "box:sandbox/c", "ready")
		actor.Actor = "you"
		shape := ownRow(rid, "box:sandbox/d", "ready")
		shape.RequestID = "zz-" + rid
		cross := ownRow(rid, "box:other/e", "ready") // the row says sandbox, its handle another binding
		return computeapi.RunTargetHandles{Actor: "me", Handles: []computeapi.RunTargetHandle{longer, other, actor, shape, cross}}, nil
	}
	s.canc = func(_, rid string) (computeapi.RunTargetAcquireCancel, error) {
		return computeapi.RunTargetAcquireCancel{RequestID: rid, Cancelled: true, State: "cancelled"}, nil
	}
	lostCreate(t, h)
	if got := s.of("release"); len(got) != 0 {
		t.Fatalf("released %v", got)
	}
	if got := s.of("cancel"); len(got) != 1 {
		t.Fatalf("cancelled %v", got)
	}
	// A list from a daemon that does not say whose it is counts for nothing.
	s.list = func(_, rid string) (computeapi.RunTargetHandles, error) {
		return computeapi.RunTargetHandles{Handles: []computeapi.RunTargetHandle{ownRow(rid, "box:sandbox/f", "ready")}}, nil
	}
	lostCreate(t, h)
	if got := s.of("release"); len(got) != 0 {
		t.Fatalf("released %v from a list that says no actor", got)
	}
}

// TestReclaimCancelHandsOverTheBox: a cancel that comes too late answers
// the box's handle, which is released.
func TestReclaimCancelHandsOverTheBox(t *testing.T) {
	h := newHarness(t)
	var asked []string
	madeThenLost(h, lostAnswer, &asked)
	s := spyOn(h)
	s.list = func(string, string) (computeapi.RunTargetHandles, error) {
		return computeapi.RunTargetHandles{Actor: "me"}, nil // not listed yet
	}
	lostCreate(t, h)
	if got := s.of("cancel"); len(got) != 1 {
		t.Fatalf("cancelled %v", got)
	}
	if got := s.of("release"); len(got) != 1 {
		t.Fatalf("released %v", got)
	}
	if live := liveBoxes(t, h); len(live) != 0 {
		t.Fatalf("boxes still up: %v", live)
	}
}

// TestReclaimRidesOutAnOutage: a daemon that is away, restarting or busy
// is asked again after a pause, until it answers.
func TestReclaimRidesOutAnOutage(t *testing.T) {
	h := newHarness(t)
	var asked []string
	madeThenLost(h, lostAnswer, &asked)
	s := spyOn(h)
	s.fail = func(verb string, n int) error {
		switch {
		case verb == "list" && n == 1:
			return errors.New("dial unix: connection refused")
		case verb == "list" && n == 2:
			return lostAnswer
		case verb == "list" && n == 3:
			return &api.Error{Code: api.CodeQueued, Message: "busy"}
		case verb == "cancel" && n <= 3:
			return lostAnswer
		}
		return nil
	}
	lostCreate(t, h)
	if live := liveBoxes(t, h); len(live) != 0 {
		t.Fatalf("boxes still up: %v (calls %v)", live, s.calls)
	}
	if got := s.of("list"); len(got) != 4 {
		t.Fatalf("looked up %d times, want 4: %v", len(got), got)
	}
	noRecords(t, h)
}

// TestReclaimRetriesAFailedRelease: a release that fails is tried again.
func TestReclaimRetriesAFailedRelease(t *testing.T) {
	h := newHarness(t)
	var asked []string
	madeThenLost(h, lostAnswer, &asked)
	s := spyOn(h)
	s.fail = func(verb string, n int) error {
		if verb == "release" && n <= 2 {
			return lostAnswer
		}
		return nil
	}
	lostCreate(t, h)
	if got := s.of("release"); len(got) != 3 {
		t.Fatalf("released %v, want three tries", got)
	}
	if live := liveBoxes(t, h); len(live) != 0 {
		t.Fatalf("boxes still up: %v", live)
	}
	noRecords(t, h)
}

// TestReclaimLeavesAStuckReleaseToTheSweep: a release that fails until the
// reclaim's bound leaves the box recorded ended, and the sweep releases it
// once the daemon lets it.
func TestReclaimLeavesAStuckReleaseToTheSweep(t *testing.T) {
	h := newHarness(t)
	var asked []string
	madeThenLost(h, lostAnswer, &asked)
	s := spyOn(h)
	h.g.reclaimWithin = 300 * time.Millisecond
	stuck := true
	s.fail = func(verb string, n int) error {
		if verb == "release" && stuck {
			return lostAnswer
		}
		return nil
	}
	lostCreate(t, h)
	live := liveBoxes(t, h)
	ids := h.g.life.ids()
	if len(live) != 1 || len(ids) != 1 || ids[0] != sandboxID(live[0]) {
		t.Fatalf("live %v, records %v: want the box recorded", live, ids)
	}
	if rec, _ := h.g.life.get(ids[0]); rec.EndedAt == "" || rec.Handle != live[0] {
		t.Fatalf("record %+v, want it ended", rec)
	}
	s.mu.Lock()
	stuck = false
	s.mu.Unlock()
	h.g.sweep(context.Background(), false)()
	if live := liveBoxes(t, h); len(live) != 0 {
		t.Fatalf("boxes still up after the sweep: %v", live)
	}
	noRecords(t, h)
}

// TestReclaimWithoutCancelWatchesForTheHandle: a driver that cannot cancel
// an acquire is asked once; the reclaim then watches the list for the box.
func TestReclaimWithoutCancelWatchesForTheHandle(t *testing.T) {
	h := newHarnessBug(t, "no-acquire-progress")
	var asked []string
	madeThenLost(h, lostAnswer, &asked)
	s := spyOn(h)
	s.list = func(target, rid string) (computeapi.RunTargetHandles, error) {
		if len(s.of("list")) <= 2 {
			return computeapi.RunTargetHandles{Actor: "me"}, nil // not listed yet
		}
		return computeclient.HandlesPage(context.Background(), h.g.keys[0].c, target, computeclient.HandleFilter{Request: rid})
	}
	lostCreate(t, h)
	if got := s.of("cancel"); len(got) != 1 {
		t.Fatalf("cancelled %v, want once", got)
	}
	if live := liveBoxes(t, h); len(live) != 0 {
		t.Fatalf("boxes still up: %v", live)
	}
}

// TestReclaimStopsWithTheGateway: close stops a reclaim that is waiting on
// the daemon, and waits for it; none starts after.
func TestReclaimStopsWithTheGateway(t *testing.T) {
	h := newHarness(t)
	var asked []string
	lostBeforeSent(h, lostAnswer, &asked)
	s := spyOn(h)
	started := make(chan struct{}, 1)
	stopped := make(chan error, 1)
	h.g.calls.list = func(ctx context.Context, _ *client.Client, target, rid string) (computeapi.RunTargetHandles, error) {
		_ = s.note("list", target, rid)
		started <- struct{}{}
		<-ctx.Done()
		stopped <- ctx.Err()
		return computeapi.RunTargetHandles{}, ctx.Err()
	}
	if w, _, _ := h.createAs(t, testKey, ""); w.Code != 503 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	<-started
	closed := make(chan struct{})
	go func() { h.g.close(); close(closed) }()
	select {
	case <-closed:
	case <-time.After(10 * time.Second):
		t.Fatal("close did not stop the reclaim")
	}
	if err := <-stopped; !errors.Is(err, context.Canceled) {
		t.Fatalf("the reclaim's context ended with %v", err)
	}
	if w, _, _ := h.createAs(t, testKey, ""); w.Code != 503 {
		t.Fatalf("create after close: %d %s", w.Code, w.Body)
	}
	if got := s.of("list"); len(got) != 1 {
		t.Fatalf("looked up %v: a reclaim started after close", got)
	}
}

// TestKeyedLostAnswerKeepsTheBox: with an Idempotency-Key the box is the
// key's retry to answer: no cleanup, and the retry gets that same box.
func TestKeyedLostAnswerKeepsTheBox(t *testing.T) {
	h := newHarness(t)
	var asked []string
	madeThenLost(h, lostAnswer, &asked)
	s := spyOn(h)
	if w, _, _ := h.createAs(t, testKey, "k1"); w.Code != 503 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	h.g.bg.idle()
	if len(s.calls) != 0 {
		t.Fatalf("reclaimed a keyed create: %v", s.calls)
	}
	live := liveBoxes(t, h)
	if len(live) != 1 {
		t.Fatalf("live %v, want the keyed box kept", live)
	}
	h.g.acquire = computeclient.AcquireBox
	w, id, _ := h.createAs(t, testKey, "k1")
	if w.Code != 201 || id != sandboxID(live[0]) {
		t.Fatalf("retry: %d %s, want 201 for %s", w.Code, w.Body, sandboxID(live[0]))
	}
	h.g.bg.idle()
	if len(s.calls) != 0 || len(liveBoxes(t, h)) != 1 {
		t.Fatalf("calls %v, live %v after the retry", s.calls, liveBoxes(t, h))
	}
}

// TestCreateFailuresThatMadeNothingAskNothing: a refusal the daemon marked
// as made nothing, a Misfit, a placement failure and a plain bad request
// leave nothing to end: no reclaim, and the caller gets the error as is.
func TestCreateFailuresThatMadeNothingAskNothing(t *testing.T) {
	cases := []struct {
		name, target string
		err          error
	}{
		{"no room", "sandbox", api.Errorf(api.CodeUnavailable, "full for now").WithData(computeapi.AcquireRefused{Reason: computeapi.RefusedNoRoom, On: "sandbox"})},
		{"handles max", "sandbox", api.Errorf(api.CodeUnavailable, "too many").WithData(computeapi.AcquireRefused{Reason: computeapi.RefusedHandlesMax})},
		{"misfit", "sandbox", &computeclient.Misfit{Err: api.Errorf(api.CodeBadRequest, "ttl past cap")}},
		{"placement", "", &computeclient.NoTarget{Err: api.Errorf(api.CodeUnavailable, "no shared machine fits")}},
		{"bad request", "sandbox", api.Errorf(api.CodeBadRequest, "bad image")},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			h.g.acquire = func(context.Context, *client.Client, computeclient.BoxWant, computeapi.AcquireRunTargetRequest,
				func(context.Context, string, *computeapi.AcquireRunTargetRequest) error) (string, computeapi.RunTargetHandle, error) {
				return c.target, computeapi.RunTargetHandle{}, c.err
			}
			s := spyOn(h)
			w, _, _ := h.createAs(t, testKey, "")
			if w.Code < 400 {
				t.Fatalf("create: %d %s", w.Code, w.Body)
			}
			h.g.bg.idle()
			if len(s.calls) != 0 {
				t.Fatalf("reclaimed %v after %v", s.calls, c.err)
			}
		})
	}
}
