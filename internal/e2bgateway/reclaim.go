package e2bgateway

import (
	"context"
	"encoding/hex"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
)

// A keyless create whose acquire failed with no word that nothing was made
// (mayHaveMade) may have left a box nobody can name. The create answers its
// caller the acquire's error at once; reclaim ends that box in the
// background. It never acquires: it looks the request up on the one binding
// it went to, by its exact request id, releases the handle it finds (ready,
// or acquiring and recovered), and cancels a request with no handle, or none
// the daemon knows yet, with the daemon's acquire cancel. A cancel that
// stands is the daemon's to settle and keep (it marks the request cancelled,
// its sweep ends what the driver made after, and the driver refuses an
// acquire that comes later); a handle it answers is released here.
//
// A busy or unreachable daemon is tried again in bounded rounds. The
// sweep resumes pending requests, including after a gateway restart.

// reclaimFor bounds one reclaim; reclaimPause is its first pause between
// tries, doubling to reclaimPauseMax.
const (
	reclaimFor      = 2 * time.Minute
	reclaimPause    = 200 * time.Millisecond
	reclaimPauseMax = 5 * time.Second
)

// background is the gateway's work that outlives a request (a reclaim):
// close stops it and waits for it.
type background struct {
	mu     sync.Mutex
	ctx    context.Context
	stop   context.CancelFunc
	closed bool
	wg     sync.WaitGroup
}

// do runs f on its own, with a context close cancels; false, and f never
// runs, once closed.
func (b *background) do(f func(context.Context)) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return false
	}
	if b.ctx == nil {
		b.ctx, b.stop = context.WithCancel(context.Background())
	}
	ctx := b.ctx
	b.wg.Add(1)
	go func() {
		defer b.wg.Done()
		f(ctx)
	}()
	return true
}

// close stops the work and waits until all of it has returned.
func (b *background) close() {
	b.mu.Lock()
	b.closed = true
	if b.stop != nil {
		b.stop()
	}
	b.mu.Unlock()
	b.wg.Wait()
}

func (g *gateway) close() { g.bg.close() }

type reclaimer struct {
	g                 *gateway
	k                 *apiKey
	target, requestID string
	released          uint64
}

// try takes one step; true when there is more to do after a pause.
func (r *reclaimer) try(ctx context.Context) bool {
	r.released = r.k.released.Load()
	h, found, err := r.find(ctx)
	switch {
	case ctx.Err() != nil || err != nil && transient(ctx, err):
		return true
	case err != nil && api.IsCode(err, api.CodeNotFound): // the binding is gone, and its boxes with it
		return false
	case found && h.Handle != "" && !boxLive(h.State): // ended already
		return false
	case found && h.Handle != "":
		return r.end(ctx, h.Handle)
	}
	// No handle yet, no row, or a list that cannot be read: the cancel
	// answers for the request whatever the list said.
	p := &r.g.pending
	actor := r.g.fingerprint(r.k, "")
	p.mu.Lock()
	unsupported := p.CancelAfter[r.requestID]
	wait := r.g.now().Before(p.CancelAfter[actor]) || r.g.now().Before(unsupported)
	p.mu.Unlock()
	if wait {
		return true
	}
	// A driver without cancel may never have seen the request. After
	// a grace period, progress also checks the daemon's queue. Check
	// the row again in case the acquire completed during that lookup.
	if !unsupported.IsZero() && !found && err == nil {
		_, e := computeclient.RunTargetAcquireProgress(ctx, r.k.c, r.target, r.requestID, "")
		if api.IsCode(e, api.CodeNotFound) {
			l, e := r.g.listRequest(ctx, r.k.c, r.target, r.requestID)
			if e == nil && l.Actor != "" && !l.Truncated && len(l.Handles) == 0 {
				return false
			}
		}
	}
	a, err := r.g.cancelAcquire(ctx, r.k.c, r.target, r.requestID)
	switch {
	case ctx.Err() != nil && err != nil:
		return true
	case err == nil && a.RequestID != r.requestID:
		return true
	case err == nil && a.Cancelled:
		return false
	case err == nil && a.Handle != "":
		return r.end(ctx, a.Handle)
	case err == nil: // made, and its handle not recorded yet: the list finds it
		return true
	case api.IsCode(err, api.CodeNotImplemented), api.IsCode(err, api.CodeRateLimited):
		key, delay := r.requestID, 30*time.Second
		if api.IsCode(err, api.CodeRateLimited) {
			key, delay = actor, 24*time.Hour
			var e *api.Error
			if errors.As(err, &e) && e.RetryAfter > 0 {
				delay = time.Duration(e.RetryAfter) * time.Second
			}
		}
		p.mu.Lock()
		until := r.g.now().Add(delay)
		if until.After(p.CancelAfter[key]) {
			p.CancelAfter[key] = until
			if err := p.save(); err != nil {
				r.g.complain(r.requestID, err.Error())
			}
		}
		p.mu.Unlock()
		return true
	}
	// A refusal (for example, lost access) is no evidence the box ended.
	return !api.IsCode(err, api.CodeConflict)
}

// find is the request's own row on target, if the daemon has one: the list
// asked by request is the caller's own handles whose request id starts with
// it, so only an exact match counts (the same binding, the actor the list
// says, the whole request id after the actor's tag). A daemon that does not
// say whose its list is did not read request: nothing it lists counts.
func (r *reclaimer) find(ctx context.Context) (computeapi.RunTargetHandle, bool, error) {
	l, err := r.g.listRequest(ctx, r.k.c, r.target, r.requestID)
	if err != nil || l.Actor == "" {
		return computeapi.RunTargetHandle{}, false, err
	}
	var row computeapi.RunTargetHandle
	found := false
	for _, h := range l.Handles {
		if h.Target != r.target || h.Actor != l.Actor || requestOf(h.RequestID) != r.requestID {
			continue
		}
		if h.Handle != "" {
			if b, _, err := computeclient.SplitBoxHandle(h.Handle); err != nil || b != r.target {
				continue
			}
		}
		if !found || row.Handle == "" {
			row, found = h, true
		}
	}
	return row, found, nil
}

// requestOf is the caller's request id in a request key the daemon keeps:
// the actor's tag (hex), a dash, then the request id; "" for any other shape.
func requestOf(key string) string {
	tag, id, ok := strings.Cut(key, "-")
	if !ok || len(tag) != 2*actorTagBytes {
		return ""
	}
	if _, err := hex.DecodeString(tag); err != nil {
		return ""
	}
	return id
}

// actorTagBytes is the length of the actor's tag in a daemon's request key.
const actorTagBytes = 5

// end releases handle, a box on target nobody was told of. It is recorded
// ended first, so the sweep releases it should this not; true while it is
// not yet ended.
func (r *reclaimer) end(ctx context.Context, handle string) bool {
	b, hid, err := computeclient.SplitBoxHandle(handle)
	if err != nil || b != r.target {
		return true
	}
	id := sandboxID(handle)
	unlock, ok := r.g.life.ops.tryLock(id)
	if !ok {
		return true // the sweep may already be releasing this handle
	}
	defer unlock()
	// A release may have completed and dropped its record while the
	// lookup was in flight. Ask again before trusting the old answer.
	if r.released != r.k.released.Load() {
		return true
	}
	rec, kept := r.g.life.get(id)
	if !kept {
		rec = lifeRecord{OnTimeout: onKill, Handle: handle, Key: r.k.name, ReclaimOwner: r.g.fingerprint(r.k, r.k.key), EndedAt: stamp(r.g.now())}
		if r.g.life.put(id, rec) != nil { // no record: released by hand, tried again here
			if !r.k.releasing.TryLock() {
				return true
			}
			defer r.k.releasing.Unlock()
			return r.g.releaseEnded(ctx, r.k.c, b, hid) != nil
		}
	} else if rec.EndedAt == "" || rec.Handle != handle || rec.Key != r.k.name {
		return false // a sandbox the gateway knows: never this create's to end
	}
	r.g.release(ctx, id, rec)
	_, still := r.g.life.get(id)
	return still
}

// releaseEnded releases box hid on target: nil once it is ended (released,
// gone, or ended by itself), else the release's error.
func (g *gateway) releaseEnded(ctx context.Context, c *client.Client, target, hid string) error {
	_, err := g.releaseBox(ctx, c, target, hid)
	if err == nil || api.IsCode(err, api.CodeNotFound) {
		return nil
	}
	h, serr := computeclient.RunTargetStatus(ctx, c, target, hid)
	if api.IsCode(serr, api.CodeNotFound) || serr == nil && !boxLive(h.State) {
		return nil
	}
	return err
}

// boxLive: a box in state may still run. One acquiring with a handle was
// recovered by the daemon and runs unchecked.
func boxLive(state string) bool { return state == "ready" || state == "acquiring" }

// transient: err may pass if asked again (a daemon restarting, busy or cut
// off), while ctx lasts.
func transient(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var e *api.Error
	if !errors.As(err, &e) {
		return true // no answer: the daemon is away
	}
	switch e.Code {
	case api.CodeUnavailable, api.CodeInternal, api.CodeQueued, api.CodeParked, api.CodeRateLimited:
		return true
	}
	return false
}

// The reclaim's daemon calls: computeclient's, unless a test stands in.
func (g *gateway) listRequest(ctx context.Context, c *client.Client, target, requestID string) (computeapi.RunTargetHandles, error) {
	if g.calls.list != nil {
		return g.calls.list(ctx, c, target, requestID)
	}
	return computeclient.HandlesPage(ctx, c, target, computeclient.HandleFilter{Request: requestID})
}

func (g *gateway) cancelAcquire(ctx context.Context, c *client.Client, target, requestID string) (computeapi.RunTargetAcquireCancel, error) {
	if g.calls.cancel != nil {
		return g.calls.cancel(ctx, c, target, requestID)
	}
	return computeclient.CancelRunTargetAcquire(ctx, c, target, requestID, "")
}

func (g *gateway) releaseBox(ctx context.Context, c *client.Client, target, id string) (computeapi.RunTargetRelease, error) {
	if g.calls.release != nil {
		return g.calls.release(ctx, c, target, id)
	}
	return computeclient.ReleaseRunTarget(ctx, c, target, id)
}

// daemonCalls stand in for computeclient's in tests.
type daemonCalls struct {
	list    func(ctx context.Context, c *client.Client, target, requestID string) (computeapi.RunTargetHandles, error)
	cancel  func(ctx context.Context, c *client.Client, target, requestID string) (computeapi.RunTargetAcquireCancel, error)
	release func(ctx context.Context, c *client.Client, target, id string) (computeapi.RunTargetRelease, error)
}
