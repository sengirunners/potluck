package e2bgateway

// Pause and resume, by E2B's rules. A paused sandbox keeps its box. The
// gateway ends the requests to it, refuses the ones that follow and asks the
// box for nothing, so a binding that naps an idle box (cloudhv's
// ch_nap_idle_s) writes the box's memory out and frees it. Until the binding
// has had the time for that (--pause-nap seconds from the pause) the sandbox
// still counts as one its key runs. A resume lets requests through again;
// with --envd it first asks the box's envd for its health, which wakes the
// box.
//
// The gateway keeps a record of a sandbox that was made with autoPause or
// pausedRetentionSeconds, was given a paused retention, or was paused once
// (a pause that fails at raising the box's lease leaves the record too).
// Such a sandbox runs by the gateway's clock: its box's lease is raised to
// the end of the binding's lifetime cap, and the gateway pauses or kills it
// at its timeout. A sandbox with no record ends by its box's lease.
//
// The records are <state>/lifecycle.json. <state>/pauses.jsonl has one line
// for each time a sandbox stopped counting as running (pause), counted again
// (resume), or was ended by the gateway's clock (end): `potluck-e2b usage`
// counts a sandbox's running time by them (usage.go). The gateway reads it
// only when it starts, to find which of the lines its records owe are written.

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/placement"
)

const (
	onKill  = "kill"
	onPause = "pause"

	// E2B's bounds of pausedRetentionSeconds: an hour to 100 years.
	retentionMin       = 3600
	retentionMax int64 = 3153600000
	// resumeDefaultS and connectDefaultS are E2B's timeouts of a resume, and
	// of a /v2 connect, that names none.
	resumeDefaultS  = 15
	connectDefaultS = 300
	// maxTimeoutS is the longest timeout a request may name: 100 years.
	maxTimeoutS int64 = 3153600000

	// holdMargin is how long before its lifetime cap a kept sandbox's lease
	// ends: the daemon refuses a renew that passes the cap by its own clock,
	// which is this machine's when the gateway calls its own daemon.
	holdMargin = 5 * time.Second
	// holdUncapped is the lease of a kept sandbox on a binding with no
	// lifetime cap, raised again when half of it is left.
	holdUncapped = 30 * 24 * time.Hour
	// napMax is the longest --pause-nap: no more than the shortest retention,
	// so a sandbox's pause line is never later than its end.
	napMax = retentionMin
	// Every checkEvery-th look of the sweep also asks the daemon about each
	// record's box.
	checkEvery = 30
)

// sweepEvery is how often the gateway looks for what is due, and sweepWait
// what one look does for one sandbox at most (a test's are shorter).
var (
	sweepEvery = time.Second
	sweepWait  = 30 * time.Second
)

// lifeRecord is what the gateway keeps of one sandbox it runs by its own
// clock. Times are RFC 3339. A record says at least one of when the sandbox's
// timeout is, when it was paused and when it was ended.
type lifeRecord struct {
	Handle    string `json:"handle"`
	Key       string `json:"key"`        // the API key's tag (apiKey.name)
	OnTimeout string `json:"on_timeout"` // onKill or onPause
	// EndAt is the timeout of a running sandbox; a paused one has none.
	EndAt string `json:"end_at,omitempty"`
	// PausedAt is set while the sandbox is paused: when its pause began (for
	// a pause at its timeout, the timeout), or the last resume its envd did
	// not answer.
	PausedAt string `json:"paused_at,omitempty"`
	// Asleep says a paused sandbox has been paused for the gateway's nap
	// time: it counts as kept, not run, and its pause line is owed or written.
	Asleep bool `json:"asleep,omitempty"`
	// RetentionS is how long the sandbox may stay paused before it is
	// killed (0: until its box's lease ends).
	RetentionS int64 `json:"retention_s,omitempty"`
	// RetainFrom is where a paused sandbox's retention counts from when that
	// is not its pause: the request that set the retention since, or after a
	// resume its envd did not answer, the pause before it.
	RetainFrom string `json:"retain_from,omitempty"`
	// EndedAt is set once the sandbox has ended: by the gateway's clock, at
	// its timeout or its retention's end, by a kill whose record stayed, or by
	// a create that failed. It takes no request, and its box is released as
	// soon as the daemon does it.
	EndedAt      string `json:"ended_at,omitempty"`
	ReclaimOwner string `json:"reclaim_owner,omitempty"` // full key and client fingerprint for lost creates
	// Owed are the sandbox's journal lines that are not written.
	Owed []lifeEvent `json:"owed,omitempty"`
}

func (r lifeRecord) paused() bool { return r.PausedAt != "" }

// retentionEnd is when a paused sandbox with a retention is killed.
func (r lifeRecord) retentionEnd() (time.Time, bool) {
	from := r.RetainFrom
	if from == "" {
		from = r.PausedAt
	}
	at, ok := parseAt(from)
	if !ok || r.RetentionS <= 0 {
		return time.Time{}, false
	}
	return at.Add(time.Duration(r.RetentionS) * time.Second), true
}

// due says a running sandbox is at its timeout by now, and when that is.
func (r lifeRecord) due(now time.Time) (time.Time, bool) {
	end, ok := parseAt(r.EndAt)
	return end, ok && !now.Before(end)
}

// owe adds one line to what the journal is owed of sandbox id.
func (r *lifeRecord) owe(id, event string, at time.Time) {
	r.Owed = append(append([]lifeEvent(nil), r.Owed...), lifeEvent{At: stamp(at), Event: event, Sandbox: id, Handle: r.Handle, Key: r.Key})
}

// valid refuses a record no gateway writes.
func (r lifeRecord) valid() error {
	for _, s := range []string{r.EndAt, r.PausedAt, r.RetainFrom, r.EndedAt} {
		if _, ok := parseAt(s); s != "" && !ok {
			return fmt.Errorf("%q is not a time", s)
		}
	}
	if r.EndAt == "" && r.PausedAt == "" && r.EndedAt == "" {
		return errors.New("it says neither a timeout nor a pause nor an end")
	}
	if r.OnTimeout != onKill && r.OnTimeout != onPause {
		return fmt.Errorf("on_timeout is %q", r.OnTimeout)
	}
	if r.Key == "" {
		return errors.New("it names no key")
	}
	if r.RetentionS != 0 && !retentionOK(r.RetentionS) {
		return fmt.Errorf("retention_s is %d", r.RetentionS)
	}
	if _, _, err := computeclient.SplitBoxHandle(r.Handle); err != nil {
		return err
	}
	return nil
}

func stamp(t time.Time) string { return t.UTC().Format(time.RFC3339Nano) }

func parseAt(s string) (time.Time, bool) {
	t, err := time.Parse(time.RFC3339Nano, s)
	return t, err == nil && s != ""
}

// lifeEvent is one line of pauses.jsonl: a pause (the sandbox stopped
// counting as running: its pause and the gateway's nap time), a resume, or an
// end by the gateway's clock (the timeout or the retention's end, whenever
// the gateway got to it).
type lifeEvent struct {
	At      string `json:"at"`
	Event   string `json:"event"` // pause, resume or end
	Sandbox string `json:"sandbox"`
	Handle  string `json:"handle"`
	Key     string `json:"key"`
}

func (e lifeEvent) line() []byte {
	b, _ := json.Marshal(e)
	return append(b, '\n')
}

// written says whether e is a line a gateway writes: a pause, a resume or an
// end, at a time that reads, of a key's box and of the sandbox that is its
// handle's.
func (e lifeEvent) written() bool {
	_, timed := parseAt(e.At)
	_, _, err := computeclient.SplitBoxHandle(e.Handle)
	return timed && err == nil && e.Key != "" && e.Sandbox == sandboxID(e.Handle) && (e.Event == "pause" || e.Event == "resume" || e.Event == "end")
}

// gate is why a request may not reach a sandbox.
type gate int

const (
	gateOpen   gate = iota
	gatePaused      // paused, or at the timeout that pauses it
	gateEnded       // ended by the gateway's clock, or at the timeout that kills it
)

// lifecycle is the gateway's records and the requests in flight to each
// sandbox.
type lifecycle struct {
	path, journal string

	mu   sync.Mutex
	recs map[string]lifeRecord                 // by sandbox id
	live map[string]map[int]context.CancelFunc // requests in flight, by sandbox id
	next int
	torn bool              // the journal does not end with a newline
	said map[string]string // each sandbox's last complaint on stderr

	ops keyedLock // one change of a sandbox's state at a time
}

// newLifecycle is a gateway's records with none read: the files are dir's.
func newLifecycle(dir string) *lifecycle {
	return &lifecycle{path: filepath.Join(dir, "lifecycle.json"), journal: filepath.Join(dir, "pauses.jsonl"),
		recs: map[string]lifeRecord{}, live: map[string]map[int]context.CancelFunc{},
		said: map[string]string{}, ops: keyedLock{m: map[string]*lockEntry{}}}
}

func loadLifecycle(dir string) (*lifecycle, error) {
	l := newLifecycle(dir)
	b, err := os.ReadFile(l.path)
	switch {
	case errors.Is(err, os.ErrNotExist):
	case err != nil:
		return nil, err
	default:
		// A file that does not read is refused: without its records a paused
		// sandbox would take requests, and one kept past its timeout would run on.
		if err := json.Unmarshal(b, &l.recs); err != nil {
			return nil, fmt.Errorf("%s: %w", l.path, err)
		}
		if l.recs == nil { // the file says null
			l.recs = map[string]lifeRecord{}
		}
		for id, r := range l.recs {
			if err := r.valid(); err != nil {
				return nil, fmt.Errorf("%s: sandbox %s: %w", l.path, id, err)
			}
			if id != sandboxID(r.Handle) {
				return nil, fmt.Errorf("%s: sandbox %s: its handle %s is another sandbox's", l.path, id, r.Handle)
			}
		}
	}
	f, err := os.Open(l.journal)
	if errors.Is(err, os.ErrNotExist) {
		return l, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	// The lines a record owes may be written: the gateway before this one
	// stopped between writing them and saving that it had.
	// A line cut just short of its newline is written too: the next write
	// ends it.
	text := func(e lifeEvent) string { return strings.TrimSuffix(string(e.line()), "\n") }
	owed := map[string]bool{}
	for _, r := range l.recs {
		for _, e := range r.Owed {
			owed[text(e)] = true
		}
	}
	written := map[string]bool{}
	rd := bufio.NewReader(f)
	for {
		line, err := rd.ReadString('\n')
		l.torn = line != "" && !strings.HasSuffix(line, "\n") // a line a crash or a failed write cut: the next one starts afresh
		if line = strings.TrimSuffix(line, "\n"); owed[line] {
			written[line] = true
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("%s: %w", l.journal, err)
		}
	}
	for id, r := range l.recs {
		var left []lifeEvent
		for _, e := range r.Owed {
			if !written[text(e)] {
				left = append(left, e)
			}
		}
		r.Owed = left
		l.recs[id] = r
	}
	return l, nil
}

// save writes the records, whole, under mu.
func (l *lifecycle) save() error {
	b, err := json.MarshalIndent(l.recs, "", "  ")
	if err != nil {
		return err
	}
	tmp := l.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return err
	}
	if err := os.Rename(tmp, l.path); err != nil {
		return err
	}
	if d, err := os.Open(filepath.Dir(l.path)); err == nil { // the new name, on disk too
		_ = d.Sync()
		d.Close()
	}
	return nil
}

func (l *lifecycle) get(id string) (lifeRecord, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	r, ok := l.recs[id]
	return r, ok
}

func (l *lifecycle) isPaused(id string) bool {
	r, _ := l.get(id)
	return r.paused()
}

// asleep says sandbox id counts as kept, not run.
func (l *lifecycle) asleep(id string) bool {
	r, _ := l.get(id)
	return r.paused() && r.Asleep
}

func (l *lifecycle) ids() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]string, 0, len(l.recs))
	for id := range l.recs {
		out = append(out, id)
	}
	return out
}

// put keeps rec as id's record, on disk before it holds. A record that says
// paused or ended ends the requests in flight to the sandbox. Then the lines
// the record owes the journal are written.
func (l *lifecycle) put(id string, rec lifeRecord) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	old, had := l.recs[id]
	l.recs[id] = rec
	if err := l.save(); err != nil {
		if had {
			l.recs[id] = old
		} else {
			delete(l.recs, id)
		}
		return err
	}
	if rec.paused() || rec.EndedAt != "" {
		for _, cancel := range l.live[id] {
			cancel()
		}
		delete(l.live, id)
	}
	l.flush(id)
	return nil
}

// del drops id's record: its sandbox has ended. A record whose journal lines
// cannot be written stays.
func (l *lifecycle) del(id string) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, had := l.recs[id]; !had {
		return nil
	}
	if !l.flush(id) {
		return fmt.Errorf("sandbox %s has lines that are not in %s", id, l.journal)
	}
	old := l.recs[id]
	delete(l.recs, id)
	if err := l.save(); err != nil {
		l.recs[id] = old
		return err
	}
	delete(l.said, id)
	return nil
}

// enter lets one request through to sandbox id, unless the sandbox is
// paused, ended, or at its timeout by now; cancel ends the request when the
// sandbox is paused or ended under it. leave is called when the request is
// over.
func (l *lifecycle) enter(id string, now time.Time, cancel context.CancelFunc) (leave func(), why gate) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if rec, ok := l.recs[id]; ok {
		_, due := rec.due(now)
		switch {
		case rec.EndedAt != "", due && rec.OnTimeout != onPause:
			return nil, gateEnded
		case rec.paused(), due:
			return nil, gatePaused
		}
	}
	l.next++
	n := l.next
	if l.live[id] == nil {
		l.live[id] = map[int]context.CancelFunc{}
	}
	l.live[id][n] = cancel
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if m := l.live[id]; m != nil {
			if delete(m, n); len(m) == 0 {
				delete(l.live, id)
			}
		}
	}, gateOpen
}

// flush writes the lines id's record owes the journal, and says whether none
// is left; under mu. Lines that cannot be written are said on stderr and
// stay owed: the next sweep tries them again (sync). The records are saved
// again without the written lines; a gateway that starts over records that
// were not finds the lines in the journal (loadLifecycle). Whoever flushes
// holds id's lock: a request that held a copy of the record from before would
// owe, and write, the same lines again.
func (l *lifecycle) flush(id string) bool {
	rec := l.recs[id]
	if len(rec.Owed) == 0 {
		return true
	}
	var buf []byte
	if l.torn {
		buf = append(buf, '\n')
	}
	for _, e := range rec.Owed {
		buf = append(buf, e.line()...)
	}
	f, err := os.OpenFile(l.journal, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err == nil {
		_, err = f.Write(buf)
		l.torn = err != nil // a part of the lines may be there
		if err == nil {
			err = f.Sync()
		}
		if cerr := f.Close(); err == nil {
			err = cerr
		}
	}
	if err != nil {
		l.complain(id, fmt.Sprintf("%d lines are not in %s: %v", len(rec.Owed), l.journal, err))
		return false
	}
	rec.Owed = nil
	l.recs[id] = rec
	_ = l.save()
	return true
}

// sync writes the journal lines of sandbox id that an earlier write could
// not. The caller holds id's lock.
func (l *lifecycle) sync(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.flush(id)
}

// complain says msg about sandbox id on stderr, once until it changes; under
// mu.
func (l *lifecycle) complain(id, msg string) {
	if l.said[id] == msg {
		return
	}
	l.said[id] = msg
	fmt.Fprintf(os.Stderr, "potluck-e2b: sandbox %s: %s\n", id, msg)
}

// keyedLock is one lock per name, kept while it is held or waited for.
type keyedLock struct {
	mu sync.Mutex
	m  map[string]*lockEntry
}

type lockEntry struct {
	mu sync.Mutex
	n  int
}

func (k *keyedLock) entry(name string) *lockEntry {
	k.mu.Lock()
	defer k.mu.Unlock()
	e := k.m[name]
	if e == nil {
		e = &lockEntry{}
		k.m[name] = e
	}
	e.n++
	return e
}

func (k *keyedLock) leave(name string, e *lockEntry) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if e.n--; e.n == 0 {
		delete(k.m, name)
	}
}

func (k *keyedLock) lock(name string) (unlock func()) {
	e := k.entry(name)
	e.mu.Lock()
	return func() { e.mu.Unlock(); k.leave(name, e) }
}

func (k *keyedLock) tryLock(name string) (unlock func(), ok bool) {
	e := k.entry(name)
	if !e.mu.TryLock() {
		k.leave(name, e)
		return nil, false
	}
	return func() { e.mu.Unlock(); k.leave(name, e) }, true
}

// keyNamed is the API key with tag name, nil when the keys file has none.
func (g *gateway) keyNamed(name string) *apiKey {
	for _, k := range g.keys {
		if k.name == name {
			return k
		}
	}
	return nil
}

func (g *gateway) nap() time.Duration { return time.Duration(g.cfg.NapS) * time.Second }

// hold raises a box's lease to the end of its binding's lifetime cap, less
// holdMargin (holdUncapped from now on a binding with none), unless it ends
// about there already. The cap is counted as the daemon counts it (the lower
// of the binding's and the driver's, from the box's last start, or with none
// from when it was made); a renew the daemon finds past it is refused there,
// and comes back as the error. The answer is the box as it stands.
func (g *gateway) hold(ctx context.Context, k *apiKey, target, hid string, h computeapi.RunTargetHandle) (computeapi.RunTargetHandle, error) {
	v, err := computeclient.DescribeRunTarget(ctx, k.c, target)
	if err != nil {
		return h, err
	}
	driver := 0
	if v.Describe != nil {
		driver = v.Describe.TTLMaxS
	}
	now := g.now()
	until, slack := now.Add(holdUncapped), holdUncapped/2
	if c := placement.LifeCap(v.TTLMaxS, driver); c > 0 {
		from, ok := parseAt(h.Started)
		if !ok {
			from, ok = parseAt(h.Created)
		}
		if !ok {
			return h, api.Errorf(api.CodeInternal, "box %s does not say when it was made, so its lifetime cap cannot be counted", h.Handle)
		}
		until, slack = from.Add(time.Duration(c)*time.Second-holdMargin), time.Minute
	}
	if exp, ok := parseAt(h.ExpiresAt); ok && !exp.Before(until.Add(-slack)) {
		return h, nil
	}
	ttl := int(until.Sub(now) / time.Second)
	if ttl <= 0 { // at its cap: nothing to raise
		return h, nil
	}
	held, err := computeclient.RenewRunTarget(ctx, k.c, target, hid, ttl)
	if err != nil {
		return h, err
	}
	return held, nil
}

// manage starts s's record as rec, a running sandbox whose timeout is its
// box's lease as it stands, and holds the box. The record is kept first, and
// stays when the hold fails: the daemon may have raised the lease all the
// same, and then only the record ends the sandbox at its timeout. A box that
// is not held is held at the sweep's next check.
func (g *gateway) manage(ctx context.Context, s *sandbox, h computeapi.RunTargetHandle, rec *lifeRecord) error {
	end, ok := parseAt(h.ExpiresAt)
	if !ok {
		return api.Errorf(api.CodeInternal, "box %s does not say when its lease ends", h.Handle)
	}
	rec.Handle, rec.Key, rec.EndAt, rec.PausedAt = s.handle, s.key.name, stamp(end), ""
	if err := g.life.put(s.id, *rec); err != nil {
		return err
	}
	_, err := g.hold(ctx, s.key, s.target, s.hid, h)
	return err
}

// setPaused pauses sandbox id, whose record is rec, as of at: the record
// says so, the requests in flight end, and the connections the gateway keeps
// to the box's envd close, so nothing of the gateway's keeps the box awake.
func (g *gateway) setPaused(id string, rec lifeRecord, at time.Time) error {
	rec.PausedAt, rec.EndAt, rec.RetainFrom, rec.Asleep = stamp(at), "", "", false
	if err := g.life.put(id, rec); err != nil {
		return err
	}
	g.mu.Lock()
	s := g.sandboxes[id]
	g.mu.Unlock()
	if s != nil {
		if l := s.envd.Load(); l != nil {
			l.tr.CloseIdleConnections()
		}
	}
	return nil
}

// until is now + secs, a timeout a request names for a kept sandbox, which
// must be within its box's lease: the binding's lifetime cap.
func (g *gateway) until(h computeapi.RunTargetHandle, secs int) (time.Time, error) {
	lease, ok := parseAt(h.ExpiresAt)
	if !ok {
		return time.Time{}, api.Errorf(api.CodeInternal, "box %s does not say when its lease ends", h.Handle)
	}
	end := g.now().Add(time.Duration(secs) * time.Second)
	if end.After(lease) {
		return time.Time{}, api.Errorf(api.CodeBadRequest, "a timeout of %ds passes the sandbox's lifetime cap: it ends by %s", secs, h.ExpiresAt)
	}
	return end, nil
}

// resumeID names a resume in flight among a key's creates in flight (admit).
func resumeID(id string) string { return resumePrefix + id }

const resumePrefix = "resume-"

// napped marks rec asleep, and owes the journal its pause line, when it has
// been paused for the gateway's nap time by now; it says whether it did. A
// sandbox whose retention ends before that is never asleep: its end is its
// one line. A gateway with no nap time (it runs without --pause-nap, and the
// record's key has left its keys file) marks none: the line waits for a
// gateway that has one.
func (g *gateway) napped(id string, rec *lifeRecord, now time.Time) bool {
	at, _ := parseAt(rec.PausedAt)
	at = at.Add(g.nap())
	if over, limited := rec.retentionEnd(); !g.cfg.Pause || !rec.paused() || rec.Asleep || now.Before(at) || (limited && over.Before(at)) {
		return false
	}
	rec.Asleep = true
	rec.owe(id, "pause", at)
	return true
}

// wake resumes paused sandbox s for timeoutS seconds: within its box's
// lease, and within the key's --key-sandboxes, which a sandbox that is asleep
// is outside of. onTimeout, unless "", is what its record says from here on.
// With --envd the box's envd must answer first, and the sandbox counts as
// running from that ask. An envd that does not answer leaves the sandbox
// paused, as of now and not asleep: the ask may have woken its box.
func (g *gateway) wake(ctx context.Context, s *sandbox, h computeapi.RunTargetHandle, timeoutS int, onTimeout string) error {
	if _, err := g.until(h, timeoutS); err != nil {
		return err
	}
	done, err := g.admit(ctx, s.key, resumeID(s.id), false)
	if err != nil {
		return err
	}
	defer done()
	rec, _ := g.life.get(s.id)
	began := g.now()
	var deaf error
	if g.cfg.Envd {
		deaf = g.envdReady(ctx, s)
	}
	now := g.now()
	if at, ok := rec.retentionEnd(); ok && !now.Before(at) { // its retention ended while it woke
		g.end(ctx, s.id, rec, at)
		return api.NotFound("sandbox", s.id)
	}
	if rec.Asleep {
		rec.owe(s.id, "resume", began)
	}
	if deaf != nil {
		if rec.RetentionS > 0 && rec.RetainFrom == "" { // the retention counts on from where it did
			rec.RetainFrom = rec.PausedAt
		}
		rec.PausedAt, rec.Asleep = stamp(now), false
		if err := g.life.put(s.id, rec); err != nil {
			return err
		}
		return api.Errorf(api.CodeUnavailable, "the paused sandbox did not wake: %v", deaf)
	}
	end := now.Add(time.Duration(timeoutS) * time.Second)
	if lease, _ := parseAt(h.ExpiresAt); end.After(lease) { // the wake took the rest of the lease's room
		end = lease
	}
	if onTimeout != "" {
		rec.OnTimeout = onTimeout
	}
	rec.PausedAt, rec.RetainFrom, rec.Asleep, rec.EndAt = "", "", false, stamp(end)
	return g.life.put(s.id, rec)
}

// writeAdmit answers a create or a resume that admit refused.
func (g *gateway) writeAdmit(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errKeyMax) && g.cfg.Pause:
		writeErr(w, http.StatusTooManyRequests, "this API key runs %d sandboxes, the most it may at once (a paused one is one of them for %d seconds): kill one, or wait for one to end", g.cfg.KeyMax, g.cfg.NapS)
	case errors.Is(err, errKeyMax):
		writeErr(w, http.StatusTooManyRequests, "this API key runs %d sandboxes, the most it may at once: kill one, or wait for one to end", g.cfg.KeyMax)
	case errors.Is(err, errKeyKept):
		writeErr(w, http.StatusTooManyRequests, "this API key keeps %d sandboxes, running and paused, the most it may: kill one, or wait for one to end", g.cfg.KeyKept)
	default:
		writeZm(w, err)
	}
}

// find is lookup for a route that changes a sandbox's state: it takes the
// sandbox's lock, which unlock gives back, and what is due by the gateway's
// clock is done first, once the sandbox is known to be the key's. A sandbox
// kept for another key is refused before the lock: it is not k's to wait in,
// and the sweep skips a sandbox whose lock is taken.
func (g *gateway) find(ctx context.Context, k *apiKey, id string) (s *sandbox, h computeapi.RunTargetHandle, unlock func(), err error) {
	if rec, kept := g.life.get(id); kept && rec.Key != k.name {
		return nil, h, nil, api.NotFound("sandbox", id)
	}
	unlock = g.life.ops.lock(id)
	if s, h, err = g.lookup(ctx, k, id); err == nil && g.settle(ctx, id) {
		err = api.NotFound("sandbox", id)
	}
	if err != nil {
		unlock()
		return nil, h, nil, err
	}
	return s, h, unlock, nil
}

// pause is POST /sandboxes/{id}/pause.
func (g *gateway) pause(w http.ResponseWriter, r *http.Request, k *apiKey, id string) {
	var b struct {
		Memory              *bool `json:"memory"`
		RequireHealthyGuest bool  `json:"requireHealthyGuest"`
	}
	if err := decode(r, &b); err != nil {
		writeErr(w, http.StatusBadRequest, "bad body: %v", err)
		return
	}
	switch {
	case b.Memory != nil && !*b.Memory:
		writeErr(w, http.StatusBadRequest, "potluck-e2b pauses keep the sandbox's memory: a pause of its files only (memory false) is not served")
		return
	case b.RequireHealthyGuest && !g.cfg.Envd:
		writeErr(w, http.StatusBadRequest, "potluck-e2b asks a sandbox's guest for its health only with --envd (requireHealthyGuest)")
		return
	}
	ctx := r.Context()
	s, h, unlock, err := g.find(ctx, k, id)
	if err != nil {
		writeZm(w, err)
		return
	}
	defer unlock()
	rec, kept := g.life.get(id)
	if rec.paused() {
		writeErr(w, http.StatusConflict, "sandbox %s is already paused", id)
		return
	}
	if b.RequireHealthyGuest {
		hctx, cancel := context.WithTimeout(ctx, envdDialWait)
		err := g.envdHealth(hctx, s)
		cancel()
		if err != nil {
			writeErr(w, http.StatusServiceUnavailable, "potluck: the sandbox's envd does not answer, so it is not paused: %v", err)
			return
		}
	}
	// Nothing is paused on a lease that is not held: it would end the sandbox early.
	if kept {
		_, err = g.hold(ctx, s.key, s.target, s.hid, h)
	} else {
		rec = lifeRecord{OnTimeout: onKill}
		err = g.manage(ctx, s, h, &rec)
	}
	// The guest's health and the lease took time: what came due meanwhile is
	// done first, and a sandbox that paused at its timeout is paused.
	if err == nil && g.settle(ctx, id) {
		err = api.NotFound("sandbox", id)
	}
	if rec, _ = g.life.get(id); err == nil && !rec.paused() {
		err = g.setPaused(id, rec, g.now())
	}
	if err != nil {
		writeZm(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

const (
	noPause = "potluck-e2b pauses sandboxes only when it runs with --pause-nap (autoPause, pausedRetentionSeconds)"
	// What a resume cannot do is refused, by either route.
	noColdResume = "potluck-e2b resumes a sandbox with its memory: a resume from its files only (memory false) is not served"
	noResize     = "potluck-e2b resumes a sandbox at the size it has (memoryMB, cpuCount)"
)

var (
	badRetention = fmt.Sprintf("pausedRetentionSeconds is %d to %d seconds, or null", retentionMin, retentionMax)
	badTimeout   = fmt.Sprintf("a timeout is 1 to %d seconds", maxTimeoutS)
)

func retentionOK(n int64) bool { return n >= retentionMin && n <= retentionMax }

// timeoutOK says n is a timeout a request may name, in seconds.
func timeoutOK(n int) bool { return n > 0 && int64(n) <= maxTimeoutS }

// resumeBody is what a resume and a connect that resumes may ask for.
type resumeBody struct {
	Timeout   *int            `json:"timeout"`
	AutoPause *bool           `json:"autoPause"` // the resume route's only: a connect that names it is refused
	Memory    *bool           `json:"memory"`
	MemoryMB  json.RawMessage `json:"memoryMB"`
	CPUCount  json.RawMessage `json:"cpuCount"`
}

// refusal is why the gateway cannot resume as b asks, "" when it can.
func (b resumeBody) refusal() string {
	switch {
	case b.Memory != nil && !*b.Memory:
		return noColdResume
	case !empty(b.MemoryMB), !empty(b.CPUCount):
		return noResize
	}
	return ""
}

// resume is POST /sandboxes/{id}/resume, E2B's older way to resume: 409 for
// a sandbox that runs.
func (g *gateway) resume(w http.ResponseWriter, r *http.Request, k *apiKey, id string) {
	var b resumeBody
	if err := decode(r, &b); err != nil {
		writeErr(w, http.StatusBadRequest, "bad body: %v", err)
		return
	}
	timeout := resumeDefaultS
	if b.Timeout != nil {
		timeout = *b.Timeout
	}
	switch why := b.refusal(); {
	case !timeoutOK(timeout):
		writeErr(w, http.StatusBadRequest, "%s", badTimeout)
		return
	case why != "":
		writeErr(w, http.StatusBadRequest, "%s", why)
		return
	case b.AutoPause != nil && *b.AutoPause && !g.cfg.Pause:
		writeErr(w, http.StatusBadRequest, "%s", noPause)
		return
	}
	ctx := r.Context()
	s, h, unlock, err := g.find(ctx, k, id)
	if err != nil {
		writeZm(w, err)
		return
	}
	defer unlock()
	if !g.life.isPaused(id) {
		writeErr(w, http.StatusConflict, "sandbox %s is already running", id)
		return
	}
	onTimeout := "" // as it was
	if b.AutoPause != nil {
		if onTimeout = onKill; *b.AutoPause {
			onTimeout = onPause
		}
	}
	if err := g.wake(ctx, s, h, timeout, onTimeout); err != nil {
		g.writeAdmit(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, g.sandboxView(s))
}

// setRetention is PUT /sandboxes/{id}/paused-retention: how long the sandbox
// may stay paused before it is killed, null for until its box's lease ends.
// It counts from the sandbox's pause; set while the sandbox is paused, from
// the request.
func (g *gateway) setRetention(w http.ResponseWriter, r *http.Request, k *apiKey, id string) {
	var b map[string]json.RawMessage
	if err := decode(r, &b); err != nil {
		writeErr(w, http.StatusBadRequest, "bad body: %v", err)
		return
	}
	var n *int64 // a body without the field has nothing to read: refused
	if json.Unmarshal(b["pausedRetentionSeconds"], &n) != nil || (n != nil && !retentionOK(*n)) {
		writeErr(w, http.StatusBadRequest, "%s", badRetention)
		return
	}
	secs := int64(0)
	if n != nil {
		secs = *n
	}
	ctx := r.Context()
	s, h, unlock, err := g.find(ctx, k, id)
	if err != nil {
		writeZm(w, err)
		return
	}
	defer unlock()
	rec, kept := g.life.get(id)
	switch {
	case !kept && secs == 0:
	case !kept:
		rec = lifeRecord{OnTimeout: onKill, RetentionS: secs}
		err = g.manage(ctx, s, h, &rec)
	default:
		rec.RetentionS, rec.RetainFrom = secs, ""
		if rec.paused() && secs > 0 {
			rec.RetainFrom = stamp(g.now())
		}
		err = g.life.put(id, rec)
	}
	if err != nil {
		writeZm(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// extend sets kept, running sandbox s's timeout to now + secs, within its
// box's lease, which is held first: a pause that failed can have left it
// short. A hold that fails is the error only of a timeout past the lease as
// it stands. onlyLater leaves a later timeout as it is.
func (g *gateway) extend(ctx context.Context, s *sandbox, rec lifeRecord, h computeapi.RunTargetHandle, secs int, onlyLater bool) error {
	if cur, ok := parseAt(rec.EndAt); ok && onlyLater && !g.now().Add(time.Duration(secs)*time.Second).After(cur) {
		return nil
	}
	h, held := g.hold(ctx, s.key, s.target, s.hid, h)
	end, err := g.until(h, secs)
	if err != nil && held != nil {
		return held
	}
	if err != nil {
		return err
	}
	rec.EndAt = stamp(end)
	return g.life.put(s.id, rec)
}

// settle does what is due for sandbox id by the gateway's clock, and says
// whether the sandbox is ended. A running sandbox at its timeout is paused,
// as of that timeout, or ended, as its record says; a paused one counts as
// asleep once it has been paused for the gateway's nap time, and past its
// retention it is ended; an ended one's box is released. The caller holds
// id's lock.
func (g *gateway) settle(ctx context.Context, id string) (ended bool) {
	rec, ok := g.life.get(id)
	if !ok {
		return false
	}
	now := g.now()
	end, due := rec.due(now)
	switch {
	case rec.EndedAt != "":
		g.release(ctx, id, rec)
		return true
	case rec.paused():
		asleep := g.napped(id, &rec, now)
		if at, ok := rec.retentionEnd(); ok && !now.Before(at) {
			g.end(ctx, id, rec, at)
			return true
		}
		if asleep {
			if err := g.life.put(id, rec); err != nil {
				g.complain(id, "still counted as running: "+err.Error())
			}
		}
	case due && rec.OnTimeout == onPause:
		if err := g.setPaused(id, rec, end); err != nil {
			g.complain(id, "not paused at its timeout: "+err.Error())
			return false
		}
		return g.settle(ctx, id) // what is due of a pause that began at the timeout: its nap time, its retention's end
	case due:
		g.end(ctx, id, rec, end)
		return true
	}
	return false
}

// end ends kept sandbox id as of at, its timeout or its retention's end: the
// record says so, which closes the sandbox to requests and ends the ones in
// flight, and then the box is released.
func (g *gateway) end(ctx context.Context, id string, rec lifeRecord, at time.Time) {
	rec.EndedAt = stamp(at)
	rec.owe(id, "end", at)
	if err := g.life.put(id, rec); err != nil {
		g.complain(id, "not ended when it was due: "+err.Error())
		return
	}
	g.release(ctx, id, rec)
}

// release releases an ended sandbox's box and drops its record. A sandbox
// whose key has left the keys file is left to its box's lease: the gateway
// has nobody to release it as.
func (g *gateway) release(ctx context.Context, id string, rec lifeRecord) {
	k := g.keyNamed(rec.Key)
	target, hid, err := computeclient.SplitBoxHandle(rec.Handle)
	if k == nil || err != nil {
		return
	}
	if rec.ReclaimOwner != "" {
		if rec.ReclaimOwner != g.fingerprint(k, k.key) || !k.releasing.TryLock() {
			return
		}
		defer k.releasing.Unlock()
	}
	// A box that ended by itself is as good as released; one acquiring
	// with a handle still runs (recovered, unchecked).
	if err := g.releaseEnded(ctx, k.c, target, hid); err != nil {
		g.complain(id, "not killed when it was due: "+err.Error())
		return
	}
	if rec.ReclaimOwner != "" {
		k.released.Add(1)
	}
	g.drop(id)
}

// drop forgets sandbox id and its record: its box has ended. A record that
// stays is dropped by the sweep's next check.
func (g *gateway) drop(id string) {
	g.forget(id)
	if err := g.life.del(id); err != nil {
		g.complain(id, "its record is not dropped: "+err.Error())
	}
}

// check asks the daemon about kept sandbox id's box: a box that has ended
// takes its record with it, and one that lives on has its lease held.
func (g *gateway) check(ctx context.Context, id string, rec lifeRecord) {
	k := g.keyNamed(rec.Key)
	target, hid, err := computeclient.SplitBoxHandle(rec.Handle)
	if k == nil || err != nil {
		return
	}
	h, err := computeclient.RunTargetStatus(ctx, k.c, target, hid)
	switch {
	case api.IsCode(err, api.CodeNotFound), err == nil && h.State != "ready":
		g.drop(id)
	case err == nil && rec.EndedAt == "":
		if _, err := g.hold(ctx, k, target, hid, h); err != nil {
			g.complain(id, "its box's lease is not held to the lifetime cap: "+err.Error())
		}
	}
}

func (g *gateway) complain(id, msg string) {
	g.life.mu.Lock()
	defer g.life.mu.Unlock()
	g.life.complain(id, msg)
}

// sweep settles every kept sandbox that no request or earlier sweep is
// changing, writes the journal lines it still owes, and with check asks the
// daemon about its box. Each sandbox is seen to by itself, for sweepWait at
// most, and sweep does not wait for them (wait does): one whose daemon call
// hangs holds up no other's timeout, in this look or the next.
func (g *gateway) sweep(ctx context.Context, check bool) (wait func()) {
	var wg sync.WaitGroup
	for _, id := range g.life.ids() {
		unlock, ok := g.life.ops.tryLock(id)
		if !ok {
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			defer unlock()
			ctx, cancel := context.WithTimeout(ctx, sweepWait)
			defer cancel()
			ended := g.settle(ctx, id)
			g.life.sync(id)
			if ended || !check {
				return
			}
			if rec, ok := g.life.get(id); ok {
				g.check(ctx, id, rec)
			}
		}()
	}
	// Give already recorded releases first use of their sandbox locks.
	g.resumeReclaims()
	return wg.Wait
}

// run sweeps every sweepEvery until ctx ends.
func (g *gateway) run(ctx context.Context) {
	t := time.NewTicker(sweepEvery)
	defer t.Stop()
	for n := 0; ; n++ {
		g.sweep(ctx, n%checkEvery == 0)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}
