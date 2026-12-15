package e2bgateway

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/atomicfile"
	"github.com/sengirunners/potluck/runtarget"
	"github.com/sengirunners/potluck/runtarget/rt"
)

// A create owns its entry until acquire returns. A restart sees only the
// durable fields, so even a crash during the call leaves work for the sweep.
type pendingAcquire struct {
	Key, Owner, Target string
	active             bool
	next               time.Time
	pause              time.Duration
}

type pendingAcquires struct {
	mu          sync.Mutex
	path        string
	running     map[*apiKey]bool
	Requests    map[string]*pendingAcquire
	CancelAfter map[string]time.Time
}

// A short key tag alone cannot identify a key across keys-file changes.
// Keys acting as the same client share the daemon's cancel quota.
func (g *gateway) fingerprint(k *apiKey, key string) string {
	mac := hmac.New(sha256.New, g.secret)
	c := k.c
	cwd := ""
	if c.Project == "" {
		cwd = c.Cwd
	}
	json.NewEncoder(mac).Encode([]string{key, c.Endpoint(), c.Project, cwd, c.As, c.Token})
	return hex.EncodeToString(mac.Sum(nil))
}

func (p *pendingAcquires) load(dir string) error {
	p.path = filepath.Join(dir, "reclaims.json")
	p.running = make(map[*apiKey]bool)
	p.Requests = make(map[string]*pendingAcquire)
	p.CancelAfter = make(map[string]time.Time)
	b, err := os.ReadFile(p.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	p.Requests, p.CancelAfter = nil, nil
	if err = json.Unmarshal(b, p); err != nil {
		return fmt.Errorf("%s: %w", p.path, err)
	}
	if p.Requests == nil || p.CancelAfter == nil {
		return fmt.Errorf("invalid %s", p.path)
	}
	for id, r := range p.Requests {
		if r == nil || len(r.Key) != 8 || len(r.Owner) != 64 {
			return fmt.Errorf("invalid request in %s", p.path)
		}
		if _, _, remote := runtarget.SplitRemoteName(r.Target); !remote && !rt.ValidName(r.Target) {
			return fmt.Errorf("invalid binding in %s", p.path)
		}
		suffix, ok := strings.CutPrefix(id, keyTag(&apiKey{name: r.Key}))
		if _, err := hex.DecodeString(suffix); !ok || err != nil || len(suffix) != 20 {
			return fmt.Errorf("invalid request id in %s", p.path)
		}
	}
	return nil
}

func (p *pendingAcquires) save() error {
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	return atomicfile.WritePrivate(p.path, b)
}

// acquireOnce records the binding before each attempt. AcquireBox moves on
// only after a refusal that made nothing. Commit success to disk before
// handing the box out, or a restart could release somebody's live sandbox.
func (g *gateway) acquireOnce(ctx context.Context, k *apiKey, w computeclient.BoxWant, req computeapi.AcquireRunTargetRequest) (string, computeapi.RunTargetHandle, error) {
	p := &g.pending
	id := req.RequestID
	r := &pendingAcquire{Key: k.name, Owner: g.fingerprint(k, k.key), active: true}
	prep := func(_ context.Context, target string, _ *computeapi.AcquireRunTargetRequest) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		r.Target = target
		p.Requests[id] = r
		if err := p.save(); err != nil {
			delete(p.Requests, id)
			return fmt.Errorf("recording sandbox request: %w", err)
		}
		return nil
	}
	target, h, err := g.acquire(ctx, k.c, w, req, prep)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.Requests[id] == nil {
		return target, h, err
	}
	if err != nil && mayHaveMade(ctx, target, err) {
		r.active = false
		g.startReclaims(k)
	} else {
		delete(p.Requests, id)
		if e := p.save(); e != nil {
			r.active = false
			p.Requests[id] = r
			g.startReclaims(k)
			if err == nil {
				err = api.Errorf(api.CodeInternal, "saving sandbox result: %v", e)
			}
		}
	}
	return target, h, err
}

// startReclaims runs at most one worker per key. Caller holds pending.mu.
// Each round is bounded. The next sweep resumes unfinished work.
func (g *gateway) startReclaims(k *apiKey) {
	p := &g.pending
	if p.running[k] {
		return
	}
	owner := g.fingerprint(k, k.key)
	if _, r := p.first(k, owner); r == nil || r.next.After(time.Now()) {
		return
	}
	p.running[k] = g.bg.do(func(ctx context.Context) {
		defer func() { p.mu.Lock(); delete(p.running, k); p.mu.Unlock() }()
		g.reclaimRound(ctx, k, owner)
	})
}

func (g *gateway) reclaimRound(ctx context.Context, k *apiKey, owner string) {
	p := &g.pending
	within := g.reclaimWithin
	if within <= 0 {
		within = reclaimFor
	}
	ctx, cancel := context.WithTimeout(ctx, within)
	defer cancel()
	for ctx.Err() == nil {
		p.mu.Lock()
		id, r := p.first(k, owner)
		p.mu.Unlock()
		if r == nil {
			return
		}
		if wait := time.Until(r.next); wait > 0 {
			select {
			case <-ctx.Done():
				return
			case <-time.After(wait):
			}
			continue
		}
		job := reclaimer{g: g, k: k, target: r.Target, requestID: id}
		attempt, stop := context.WithTimeout(ctx, sweepWait)
		retry := job.try(attempt)
		stop()
		p.mu.Lock()
		if !retry {
			delete(p.Requests, id)
			delete(p.CancelAfter, id)
			if err := p.save(); err != nil {
				g.complain(id, err.Error())
				p.Requests[id] = r
				retry = true
			}
		}
		if retry {
			if r.pause == 0 {
				r.pause = g.reclaimPause
				if r.pause <= 0 {
					r.pause = reclaimPause
				}
			} else {
				r.pause = min(2*r.pause, reclaimPauseMax)
			}
			r.next = time.Now().Add(r.pause)
		}
		p.mu.Unlock()
	}
}

// Serve the oldest due request first so a busy binding cannot monopolize a key.
func (p *pendingAcquires) first(k *apiKey, owner string) (string, *pendingAcquire) {
	var id string
	var first *pendingAcquire
	for rid, r := range p.Requests {
		if !r.active && r.Key == k.name && r.Owner == owner && (first == nil || r.next.Before(first.next)) {
			id, first = rid, r
		}
	}
	return id, first
}

func (g *gateway) resumeReclaims() {
	p := &g.pending
	p.mu.Lock()
	defer p.mu.Unlock()
	for key, until := range p.CancelAfter {
		if !g.now().Before(until) && p.Requests[key] == nil {
			delete(p.CancelAfter, key)
		}
	}
	if len(p.Requests) > 0 {
		for _, k := range g.keys {
			g.startReclaims(k)
		}
	}
}
