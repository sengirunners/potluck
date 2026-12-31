package issuers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/grants"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/events"
	"github.com/sengirunners/potluck/kit/secrets"
	"github.com/sengirunners/potluck/runtarget/rt"
)

// Options are what an issuer needs from its owner.
type Options struct {
	Deliver Deliverer // required: puts the value into the box
	Ledger  Ledger    // required: SQLLedger in the daemon
	ClassOf ClassOf   // required: the box's machine class, asked at every issue and renewal
	Live    Live      // required: whether an assigned box still exists, asked by Start
	Check   Check     // required: the grant check (GrantCheck)
	// BoxTakesSecrets is asked before a credential is minted: an error is
	// why the box's host may not be given one (swap that could put it on
	// disk), so a credential the door would refuse is never minted. nil:
	// not asked.
	BoxTakesSecrets func(ctx context.Context, box Box) error
	// JobHolds is asked before a job's credential is renewed or issued
	// again; nil: never renewed or issued again (it lapses or is ended).
	JobHolds JobHolds
	Events   Publisher // the pool's event log: renewed, revoked and refused (nil: none published)

	// Tokens, BoxExpires and Home are a potluck issuer's (required there):
	// the pool's token mint, each box's lease end, and the authority a box
	// reaches (its tunnel URL and key fingerprint). JobBox is its too, and
	// optional: without it a rule naming another project than the box's
	// serves nothing.
	Tokens     TokenMint
	BoxExpires BoxExpires
	Home       Home
	JobBox     JobBox

	// Lease is a provider-lease issuer's (required there): the program's
	// source of provider credentials (ProvideLeaseBackend).
	Lease LeaseBackend

	// Secrets, HTTP and Sleep are a github-app issuer's: its App key
	// reference (default secrets.Default()), its HTTP client, and the wait
	// between GitHub retries (tests).
	Secrets  *secrets.Reader
	HTTP     *http.Client
	Sleep    func(context.Context, time.Duration) error
	Now      func() time.Time
	Log      *slog.Logger
	Grace    time.Duration // a renewed-away credential is revoked this long after (default 5 minutes)
	Renewers int           // renewals and revocations Tick runs at once (default 8)
}

// Timing.
const (
	defaultGrace = 5 * time.Minute
	retryEvery   = time.Minute      // after a failed renewal, re-issue or revocation
	retryMax     = 5 * time.Minute  // the longest gap between revocation retries
	lapseMargin  = 10 * time.Minute // a revocation is retried this long past the credential's expiry
	tickCap      = time.Minute      // Tick never answers later than this
	// recheckGrace is how long a credential taken back from an earlier run
	// (held.recheck) may wait for its first checks to answer: one this run
	// has never checked is revoked once it passes, not kept to its expiry.
	recheckGrace = 5 * time.Minute
	mintTimeout  = 30 * time.Second
)

// Credential is one minted value: what the box gets, when it expires at its
// source, and the hash the ledger names it by. It is held in memory only.
type Credential interface {
	Reveal() string
	Expires() time.Time
	Hashed() string
}

// secretParts is a credential whose Reveal bundles secrets that may also
// appear alone (a box credential's token and key): each is scrubbed too.
type secretParts interface {
	parts() []string
}

// backend is one kind's own part of an issuer: what it checks in a request,
// how it mints and revokes at its source, and its grants' ceilings and
// params. Everything else (admission, holding, renewal, revocation on every
// end, the ledger, restarts) is Minted's, shared by every kind.
type backend interface {
	kind() string
	// check is every refusal decided before the machine class and the
	// grant: what to mint, or why not. err is the kind's source not
	// answering (not a refusal: the caller tries again).
	check(ctx context.Context, req Request) (plan, string, error)
	// mint mints what p names for req, bounding each call to its source
	// (mintTimeout). It may fill in fields of req it looked up (the App's
	// installation); they are kept for renewals. An error that is a
	// publicError answers the caller only its public text.
	mint(ctx context.Context, req *Request, p plan) (Credential, error)
	// revoke revokes c at its source: nil once the source confirms it.
	revoke(ctx context.Context, c Credential) error
	// settle is an earlier run's credential e, minted and never revoked
	// (the authority crashed): true when it was revoked now, false when it
	// can only lapse at its expiry.
	settle(ctx context.Context, e Entry) bool
	// keeps reports whether a job's credential still held when the issuer
	// closes is left valid for the next Start to take back (takeBack)
	// rather than revoked. True only for a kind whose credential
	// authenticates against this authority alone, so it serves nothing
	// while the authority is down, and that revoke takes back by its hash
	// alone (a heldOver).
	keeps() bool
	ceiling(raw json.RawMessage) (json.RawMessage, error)
	within(ceiling, params json.RawMessage) error
}

// safeBackend turns a panic in a kind's backend into an error that holds
// nothing the panic carried: a panic value can hold a credential, and an
// unrecovered one reaches net/http's log or stops the renewal loop.
type safeBackend struct{ backend }

func (s safeBackend) check(ctx context.Context, req Request) (p plan, refusal string, err error) {
	defer func() {
		if r := recover(); r != nil {
			p, refusal, err = plan{}, "", errors.New("the issuer's backend panicked in check")
		}
	}()
	return s.backend.check(ctx, req)
}

func (s safeBackend) mint(ctx context.Context, req *Request, p plan) (c Credential, err error) {
	defer func() {
		if r := recover(); r != nil {
			c, err = nil, errors.New("the issuer's backend panicked in mint")
		}
	}()
	return s.backend.mint(ctx, req, p)
}

func (s safeBackend) revoke(ctx context.Context, c Credential) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.New("the issuer's backend panicked in revoke")
		}
	}()
	return s.backend.revoke(ctx, c)
}

func (s safeBackend) settle(ctx context.Context, e Entry) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			ok = false
		}
	}()
	return s.backend.settle(ctx, e)
}

// plan is what a request is minted as, decided by the backend's check.
type plan struct {
	perms      map[string]string // what the credential may do (github-token: permissions, metadata read added)
	elevated   []string          // the elevated permissions granted at write, sorted
	ruleReason string            // the config rule's reason
	as         string            // potluck-token: the identity the token acts as
	project    string            // potluck-token: the project (ULID) the token acts in
	area       string            // potluck-token: the area it acts in ("": the whole project)
}

// publicError is a mint failure whose detail stays in the ledger: the
// caller is answered public() only.
type publicError interface {
	error
	public() string
}

// refusedError is a mint its source refused, with the source's own code
// (forbidden, not_found, ...): the caller is answered that code, never
// unavailable, which says only that the source could not be reached and is
// asked again. err's text is the answer's, scrubbed of any value.
type refusedError struct {
	code string
	err  error
}

func (e *refusedError) Error() string { return e.err.Error() }
func (e *refusedError) Unwrap() error { return e.err }

// unrevokedError is a mint whose source answered with a credential the
// backend refused and could not revoke: Minted retries the revocation.
type unrevokedError struct {
	cred Credential
	err  error
}

func (e *unrevokedError) Error() string { return e.err.Error() }

// heldOver is a credential an earlier run of this authority minted and left
// valid in its box at its stop (backend.keeps), held again by Start: known
// by its ledger hash and expiry only, its value being in the box alone.
// Only a backend that keeps revokes one.
type heldOver struct {
	hash string
	exp  time.Time
}

func (c heldOver) Reveal() string     { return "" }
func (c heldOver) Expires() time.Time { return c.exp }
func (c heldOver) Hashed() string     { return c.hash }

// Minted is one issuer of a minted kind: per box, a credential its backend
// mints inside the issuer's config ceiling. Credentials are held in memory
// only and never written anywhere; what is written is the assignment (the
// request) and the ledger.
//
// The backend's key is read once, when the issuer is built: rotating it
// takes a daemon restart.
type Minted struct {
	name string // the issuer's name in config
	b    backend
	o    Options
	born time.Time

	mu      sync.Mutex
	closed  bool
	started bool             // Start has succeeded (settleEarlier)
	held    map[string]*held // box key \x00 name
	old     []*retired       // renewed-away credentials and revocations to retry
	reissue []*pendingIssue  // assignments Start could not issue yet
	// rechecks counts recheck calls: an issue whose checks began before
	// one lands marked to be checked again (its check may have read the
	// rules the recheck was for).
	rechecks uint64
}

// held is a box's current credential under one name. A pending one is
// being issued (no credential yet); done closes when it is settled either
// way.
type held struct {
	e        Entry // the ledger fields of this box, name and request
	req      Request
	box      Box
	plan     plan
	tok      Credential
	minted   time.Time
	pending  bool
	done     chan struct{}
	renewing bool
	nextTry  time.Time
	// recheck is a credential taken back from an earlier run (takeBack):
	// renewed at the first Tick from nextTry whatever its age, so every
	// check is asked again before it is kept a moment longer than needed.
	recheck bool
	// again counts the config ceiling rules removed that may have served
	// it (Minted.recheck): while it is above zero it is renewed at the next
	// Tick from nextTry whatever its age, so the kind's check is asked again
	// now. A renewal that succeeds takes off the count it started with
	// (seen): a removal during it is asked again after.
	again, seen int
}

// retired is a credential to revoke at at.
type retired struct {
	e     Entry
	tok   Credential
	at    time.Time
	why   string
	tries int
}

// pendingIssue is an assignment to issue again at at.
type pendingIssue struct {
	req   Request
	at    time.Time
	tries int
}

// reissueTries bounds how often an assignment the source keeps failing for
// is tried again (once a minute): then it is dropped.
const reissueTries = 60

// Load builds the issuer named name from config.json's secrets.issuers.
func Load(ctx context.Context, f config.File, name string, o Options) (*Minted, error) {
	specs, err := Specs(f)
	if err != nil {
		return nil, err
	}
	s, ok := specs[name]
	if !ok {
		return nil, fmt.Errorf("secrets.issuers has no issuer %q", name)
	}
	return New(ctx, s, o)
}

// New builds an issuer from a validated spec, reading its key.
func New(ctx context.Context, s Spec, o Options) (*Minted, error) {
	if o.Deliver == nil || o.Ledger == nil || o.ClassOf == nil || o.Live == nil || o.Check == nil {
		return nil, errors.New("issuers: Deliver, Ledger, ClassOf, Live and Check are required")
	}
	if o.Secrets == nil {
		o.Secrets = secrets.Default()
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Grace <= 0 {
		o.Grace = defaultGrace
	}
	if o.Renewers <= 0 {
		o.Renewers = 8
	}
	if o.Log == nil {
		o.Log = slog.New(slog.DiscardHandler)
	}
	var b backend
	var err error
	switch s.Kind {
	case KindGitHubApp:
		b, err = newGitHubBackend(ctx, s, o)
	case KindPotluck:
		b, err = newPotluckBackend(s, o)
	case kindLease:
		b, err = newLeaseBackend(o.Lease, o)
	default:
		return nil, fmt.Errorf("issuers: %s: no issuer of kind %q", s.Name, s.Kind)
	}
	if err != nil {
		return nil, err
	}
	return &Minted{name: s.Name, b: safeBackend{b}, o: o, born: o.Now(), held: map[string]*held{}}, nil
}

// Kind is the credential kind the issuer mints.
func (g *Minted) Kind() string { return g.b.kind() }

// Name is the issuer's name in config.
func (g *Minted) Name() string { return g.name }

// Ceiling checks a grant's ceiling when the grant is added and answers it in
// its stored form (grants.Issuer). One not inside the config ceiling is
// refused.
func (g *Minted) Ceiling(raw json.RawMessage) (json.RawMessage, error) { return g.b.ceiling(raw) }

// Within reports whether a request's params sit inside a stored grant
// ceiling (nil: they do; grants.Issuer). It never mints.
func (g *Minted) Within(ceiling, params json.RawMessage) error { return g.b.within(ceiling, params) }

var (
	_ Issuer        = (*Minted)(nil)
	_ grants.Issuer = (*Minted)(nil)
)

func heldKey(b Box, name string) string { return b.key() + "\x00" + name }

// base is the ledger fields of a request.
func (g *Minted) base(req Request) Entry {
	e := Entry{Issuer: g.name, Kind: g.b.kind(), Name: req.Name, Project: req.Box.Project, Area: req.Box.Area, Box: req.Box.ID,
		Host: req.Box.Host, Repo: req.Repo, Permissions: permString(req.Permissions), Reason: req.Reason, Grant: req.Grant,
		Job: req.Subject.Job}
	switch {
	case req.Subject.Job != nil:
		j := req.Subject.Job
		e.Subject = "job:" + j.Repo + ":" + j.Workflow + "@" + j.Ref + "#" + strconv.FormatInt(j.RunID, 10)
	case req.Subject.IdentityID != "":
		e.Subject = "identity:" + req.Subject.IdentityID
	}
	return e
}

// record writes e to the ledger (a refusal is only published) and publishes
// renewals, revocations and refusals to the pool's event log, audience
// Operate on the box's area. A renewal neither the ledger nor the log takes
// is an error: the caller revokes it.
func (g *Minted) record(ctx context.Context, e Entry, event, why string) error {
	e.At, e.Event, e.Why = g.o.Now().UTC(), event, why
	var err error
	if event != EventRefused {
		if err = g.o.Ledger.Record(context.WithoutCancel(ctx), e); err != nil {
			g.o.Log.Error("secrets issuer: the ledger refused a row", "issuer", g.name, "event", event, "err", err)
		}
	}
	typ := map[string]string{EventRenewed: EventSecretRenewed, EventRevoked: EventSecretRevoked, EventRefused: EventSecretRefused}[event]
	if typ != "" && g.o.Events != nil {
		if perr := g.publish(ctx, typ, e); perr != nil {
			g.o.Log.Error("secrets issuer: the event log refused an event", "issuer", g.name, "event", typ, "err", perr)
			if err == nil && event == EventRenewed {
				err = perr
			}
		}
	}
	return err
}

func (g *Minted) publish(ctx context.Context, typ string, e Entry) error {
	d := SecretEvent{By: e.Subject, Job: e.Job, Kind: e.Kind, Issuer: e.Issuer, Names: []string{e.Name}, Box: e.Box, Host: e.Host,
		HostClass: e.HostClass, Grant: e.Grant, Reason: e.Reason, HashedToken: e.HashedToken, Why: e.Why,
		TokenProject: e.TokenProject, TokenArea: e.TokenArea}
	d.Count = len(d.Names)
	d.Params, _ = json.Marshal(map[string]any{"repo": e.Repo, "permissions": e.Permissions})
	if !e.ExpiresAt.IsZero() {
		d.ExpiresAt = e.ExpiresAt.UTC().Format(time.RFC3339)
	}
	if e.Elevated != "" {
		d.Elevated = strings.Split(e.Elevated, ",")
	}
	_, err := g.o.Events.Publish(context.WithoutCancel(ctx), events.Input{Type: typ, Subject: e.Box, Project: e.Project, Area: e.Area,
		Data: d, Audience: grants.LedgerAudience(authz.Operate, computeapi.SecretEventWithheld)})
	return err
}

func (g *Minted) refusal(why string) error {
	return api.Errorf(api.CodeForbidden, "%s refused: %s", g.b.kind(), why)
}

// errClosed matches (errors.Is) every Issue refused because the issuer
// closed.
var errClosed = errors.New("the issuer is closed")

// closedError is that refusal: an unavailable api error that is errClosed.
type closedError struct{ e *api.Error }

func (c closedError) Error() string        { return c.e.Error() }
func (c closedError) Unwrap() error        { return c.e }
func (c closedError) Is(target error) bool { return target == errClosed }

func (g *Minted) closedErr() error {
	return closedError{api.Errorf(api.CodeUnavailable, "%s: the issuer is closed (the authority is stopping)", g.b.kind())}
}

// unavailable is an api CodeUnavailable error prefixed with the kind.
func (g *Minted) unavailable(format string, a ...any) error {
	return api.Errorf(api.CodeUnavailable, "%s: %s", g.b.kind(), fmt.Sprintf(format, a...))
}

// ErrHostAway marks an Issue that failed because the box's host is out of
// touch now (computeapi.NotListed): nothing reached the box and nothing
// minted is live, so the same request may be made again in a moment.
var ErrHostAway = errors.New("the box's host is out of touch now")

// away is err marked ErrHostAway when cause says the host is not listed now
// and nothing may have reached the box.
func away(err, cause error) error {
	if _, gone := computeapi.NotListed(cause); gone && !errors.Is(cause, rt.ErrMaybeDelivered) {
		return fmt.Errorf("%w: %w", err, ErrHostAway)
	}
	return err
}

// admit is the backend's check, the machine class and the grant: every
// refusal, decided before the source is called. It sets req's and e's grant
// from the grant check's Decision.
func (g *Minted) admit(ctx context.Context, req *Request, e *Entry) (plan, string, error) {
	req.Grant, e.Grant = "", ""
	p, why, err := g.check(ctx, *req)
	if why != "" || err != nil {
		return plan{}, why, err
	}
	class, err := g.o.ClassOf(ctx, req.Box)
	e.HostClass = class
	if err != nil || class != ClassTrusted {
		return plan{}, "the box's machine is not trusted", nil
	}
	dec, err := g.o.Check(ctx, *req)
	if err != nil {
		return plan{}, "no grant: " + err.Error(), nil
	}
	if dec.Grant == "" {
		return plan{}, "no grant named by the grant check", nil
	}
	req.Grant, e.Grant = dec.Grant, dec.Grant
	return p, "", nil
}

// check is what every kind refuses (the name, the box, the subject), then
// the backend's own check.
func (g *Minted) check(ctx context.Context, req Request) (plan, string, error) {
	if req.Kind != "" && req.Kind != g.b.kind() {
		return plan{}, "a " + req.Kind + " request for a " + g.b.kind() + " issuer", nil
	}
	if !secretNameRE.MatchString(req.Name) {
		return plan{}, "the name must match [A-Z][A-Z0-9_]{0,63}", nil
	}
	if req.Box.Project == "" || req.Box.ID == "" {
		return plan{}, "no box", nil
	}
	if (req.Subject.IdentityID == "") == (req.Subject.Job == nil) {
		return plan{}, "the subject must be one identity or one job", nil
	}
	return g.b.check(ctx, req)
}

// takesSecrets is Options.BoxTakesSecrets, nil when it is not set.
func (g *Minted) takesSecrets(ctx context.Context, box Box) error {
	if g.o.BoxTakesSecrets == nil {
		return nil
	}
	return g.o.BoxTakesSecrets(ctx, box)
}

// Issue mints a credential for req.Box under req.Name, records it, delivers
// it and keeps the assignment. Every refusal is decided before the source is
// called, and every failure after a mint revokes what was minted. The same
// request again answers what the box holds, waiting for one still being
// issued.
func (g *Minted) Issue(ctx context.Context, req Request) (Issued, error) {
	return g.issue(ctx, req, false)
}

// issue is Issue; again is a re-issue after a restart (Start, Tick), which
// a job's credential gets only while JobHolds says the job still holds the
// box.
func (g *Minted) issue(ctx context.Context, req Request, again bool) (Issued, error) {
	if req.Kind == "" { // an assignment kept by an earlier version names none
		req.Kind = g.b.kind()
	}
	e := g.base(req)
	g.mu.Lock()
	gen := g.rechecks
	g.mu.Unlock()
	p, why, err := g.admit(ctx, &req, &e)
	if err != nil {
		g.record(ctx, e, EventFailed, err.Error())
		return Issued{}, g.unavailable("%v", err)
	}
	if why != "" {
		g.record(ctx, e, EventRefused, why)
		return Issued{}, g.refusal(why)
	}
	if err := g.takesSecrets(ctx, req.Box); err != nil {
		var ae *api.Error
		if errors.As(err, &ae) && ae.Code == api.CodeUnavailable {
			// Not known now (right after a restart no host has said anything
			// yet): not a refusal, so a re-issue waits and tries again.
			g.record(ctx, e, EventFailed, err.Error())
			return Issued{}, away(g.unavailable("%v", err), err)
		}
		g.record(ctx, e, EventRefused, err.Error())
		return Issued{}, g.refusal(err.Error())
	}
	e.Permissions = permString(p.perms)
	e.Elevated = strings.Join(p.elevated, ",")
	e.RuleReason = p.ruleReason
	e.TokenProject, e.TokenArea = p.project, p.area
	k := heldKey(req.Box, req.Name)
	var me *held
	for {
		g.mu.Lock()
		if g.closed {
			g.mu.Unlock()
			return Issued{}, g.closedErr()
		}
		h := g.held[k]
		if h == nil {
			me = &held{e: e, req: req, box: req.Box, plan: p, pending: true, done: make(chan struct{})}
			g.held[k] = me
			g.mu.Unlock()
			break
		}
		same := strings.EqualFold(h.e.Repo, req.Repo) && h.e.Permissions == e.Permissions && h.e.Subject == e.Subject
		pending, done, out := h.pending, h.done, g.issued(h)
		g.mu.Unlock()
		if !same {
			why := "the box already holds this name (or is being issued it) for another request"
			g.record(ctx, e, EventRefused, why)
			return Issued{}, api.Errorf(api.CodeConflict, "%s refused: %s", g.b.kind(), why)
		}
		if !pending {
			return out, nil
		}
		select { // the same request in flight: wait for it, then look again
		case <-done:
		case <-ctx.Done():
			return Issued{}, ctx.Err()
		}
	}
	defer close(me.done)
	drop := func() {
		g.mu.Lock()
		if g.held[k] == me {
			delete(g.held, k)
		}
		g.mu.Unlock()
	}

	// Asked again now that the box is held here: an End (a demotion, the
	// job's completion) from this point on removes this pending entry, and
	// the issue then revokes what it minted; one before it is seen here.
	if why, err := g.stillHolds(ctx, req, again); why != "" || err != nil {
		drop()
		if err != nil {
			g.record(ctx, e, EventFailed, "asking whether the job still holds the box: "+err.Error())
			return Issued{}, g.unavailable("could not ask whether the job still holds the box: %v", err)
		}
		g.record(ctx, e, EventRefused, why)
		return Issued{}, g.refusal(why)
	}
	tok, err := g.mint(ctx, e, &req, p)
	if err != nil {
		drop()
		var re *refusedError
		if errors.As(err, &re) {
			return Issued{}, api.Errorf(re.code, "%s refused: %v", g.b.kind(), re.err)
		}
		var pe publicError
		if errors.As(err, &pe) {
			return Issued{}, g.unavailable("%s", pe.public())
		}
		return Issued{}, g.unavailable("the issuer did not mint: %v", err)
	}
	g.mu.Lock()
	me.req = req // what mint looked up is kept for renewals
	g.mu.Unlock()
	e.ExpiresAt, e.HashedToken = tok.Expires(), tok.Hashed()
	if err := g.record(ctx, e, EventIssued, ""); err != nil {
		drop()
		g.revokeNow(ctx, e, tok, "the ledger refused the issue")
		return Issued{}, g.unavailable("the ledger refused the row; the credential was revoked")
	}
	if err := g.deliver(ctx, req.Box, req.Name, tok); err != nil {
		drop()
		if errors.Is(err, rt.ErrMaybeDelivered) {
			g.record(ctx, e, EventMaybeDelivered, err.Error())
			g.revokeNow(ctx, e, tok, "delivery may have reached the box")
			return Issued{}, fmt.Errorf("%w: %w", g.unavailable(
				"the delivery may have reached the box (the credential was revoked; do not deliver again): %v", err), rt.ErrMaybeDelivered)
		}
		g.revokeNow(ctx, e, tok, "delivery failed")
		return Issued{}, g.unavailable("delivering to the box failed (the credential was revoked): %v", err)
	}
	g.mu.Lock()
	if g.held[k] != me || g.closed { // the box ended, or the issuer closed, while it was being issued
		if g.held[k] == me {
			delete(g.held, k)
		}
		g.mu.Unlock()
		g.revokeNow(ctx, e, tok, "the box ended while it was being issued")
		return Issued{}, api.Errorf(api.CodeConflict, "%s: the box ended while the credential was being issued; it was revoked", g.b.kind())
	}
	me.e, me.tok, me.minted, me.pending = e, tok, g.o.Now(), false
	if g.rechecks != gen { // a recheck came while it was checked and minted
		me.again, me.nextTry = me.again+1, time.Time{}
	}
	out := g.issued(me)
	g.mu.Unlock()
	if err := g.o.Ledger.Assign(context.WithoutCancel(ctx), g.name, req); err != nil {
		g.o.Log.Error("secrets issuer: the assignment was not kept; after a restart this box gets no new credential", "issuer", g.name,
			"box", req.Box.key(), "name", req.Name, "err", err)
	}
	return out, nil
}

// stillHolds is why req's box may not get a credential now that its issue
// holds the name ("" it may): its machine is asked again (a demotion between
// the admission and here is seen), and a job's re-issue asks JobHolds. err
// is JobHolds not answering.
func (g *Minted) stillHolds(ctx context.Context, req Request, again bool) (string, error) {
	if class, err := g.o.ClassOf(ctx, req.Box); err != nil || class != ClassTrusted {
		return "the box's machine is not trusted", nil
	}
	if !again || req.Subject.Job == nil {
		return "", nil
	}
	return g.jobHolds(ctx, req)
}

// jobHolds is why job request req may not be renewed or issued again (""
// it may), from JobHolds.
func (g *Minted) jobHolds(ctx context.Context, req Request) (string, error) {
	if g.o.JobHolds == nil {
		return "nothing on this machine can say whether the job still holds the box", nil
	}
	ok, err := g.o.JobHolds(ctx, req)
	if err != nil {
		return "", err
	}
	if !ok {
		return "the job no longer holds the box", nil
	}
	return "", nil
}

func (g *Minted) issued(h *held) Issued {
	return Issued{Name: h.e.Name, Repo: h.e.Repo, Permissions: maps.Clone(h.plan.perms), ExpiresAt: h.e.ExpiresAt,
		HashedToken: h.e.HashedToken}
}

// mint mints through the backend and records a failure. A refused answer
// the backend could not revoke goes to the revocation retries.
func (g *Minted) mint(ctx context.Context, e Entry, req *Request, p plan) (Credential, error) {
	tok, err := g.b.mint(ctx, req, p)
	if err == nil {
		return tok, nil
	}
	var ue *unrevokedError
	if errors.As(err, &ue) && ue.cred != nil && ue.cred.Hashed() != "" {
		u := ue.cred
		e.ExpiresAt, e.HashedToken = u.Expires(), u.Hashed()
		g.record(ctx, e, EventFailed, scrub(err.Error(), u))
		g.mu.Lock()
		g.old = append(g.old, &retired{e: e, tok: u, at: g.o.Now().Add(retryEvery), why: "refused answer", tries: 1})
		g.mu.Unlock()
		return nil, errors.New(scrub(err.Error(), u))
	}
	g.record(ctx, e, EventFailed, err.Error())
	return nil, err
}

// deliver hands the value to the Deliverer. Its error, or a panic, is
// returned with the value scrubbed out.
func (g *Minted) deliver(ctx context.Context, box Box, name string, tok Credential) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = fmt.Errorf("the deliverer panicked: %s", scrub(fmt.Sprint(r), tok))
		}
	}()
	if err := g.o.Deliver.Deliver(ctx, box, name, secrets.NewValue(tok.Reveal())); err != nil {
		if errors.Is(err, rt.ErrMaybeDelivered) { // kept: the caller must not deliver again as if nothing arrived
			return fmt.Errorf("%w: %s", rt.ErrMaybeDelivered, scrub(err.Error(), tok))
		}
		return errors.New(scrub(err.Error(), tok))
	}
	return nil
}

func scrub(s string, tok Credential) string {
	if tok == nil {
		return s
	}
	if v := tok.Reveal(); v != "" {
		s = strings.ReplaceAll(s, v, "[secret]")
	}
	if p, ok := tok.(secretParts); ok {
		for _, v := range p.parts() {
			if v != "" {
				s = strings.ReplaceAll(s, v, "[secret]")
			}
		}
	}
	return s
}

// revokeNow revokes tok and records it; a failure is retried by Tick.
func (g *Minted) revokeNow(ctx context.Context, e Entry, tok Credential, why string) bool {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mintTimeout)
	err := g.b.revoke(rctx, tok)
	cancel()
	e.ExpiresAt, e.HashedToken = tok.Expires(), tok.Hashed()
	if err == nil {
		g.record(ctx, e, EventRevoked, why)
		return true
	}
	g.record(ctx, e, EventFailed, "revoke failed ("+why+"): "+scrub(err.Error(), tok))
	g.o.Log.Warn("secrets issuer: a revoke failed; retrying", "issuer", g.name, "box", e.Project+"/"+e.Box, "name", e.Name, "err", scrub(err.Error(), tok))
	g.mu.Lock()
	g.old = append(g.old, &retired{e: e, tok: tok, at: g.o.Now().Add(retryEvery), why: why, tries: 1})
	g.mu.Unlock()
	return false
}

// renewAt is two thirds of the credential's life.
func renewAt(h *held) time.Time {
	life := h.tok.Expires().Sub(h.minted)
	return h.minted.Add(life * 2 / 3)
}

// recheck has every held credential whose request which answers true for
// renewed at the next Tick, so every check (the kind's config ceiling
// among them) is asked again now: one no rule serves any more is ended.
// Every issue under way when it is called is renewed at the next Tick
// once it lands, whatever which answers (issue).
func (g *Minted) recheck(which func(Request) bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.rechecks++
	for _, h := range g.held {
		if !h.pending && which(h.req) {
			h.again, h.nextTry = h.again+1, time.Time{}
		}
	}
}

// Tick renews every credential at two thirds of its life (through the
// Deliverer, replacing the old value), revokes renewed-away credentials
// after the grace, retries failed revocations and re-issues, and revokes a
// credential that reached its expiry unrenewed. Renewals and revocations run
// concurrently, at most Options.Renewers at once. It answers when it is next
// due, never later than a minute from now, so an owner that sleeps until
// then never misses a credential issued meanwhile.
func (g *Minted) Tick(ctx context.Context) time.Time {
	now := g.o.Now()
	var renew []*held
	var due []*retired
	var again []*pendingIssue
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return now.Add(tickCap)
	}
	var lapsed []*held
	for k, h := range g.held {
		if h.pending || h.renewing {
			continue
		}
		if !now.Before(h.tok.Expires()) {
			delete(g.held, k)
			lapsed = append(lapsed, h)
			continue
		}
		if (h.recheck || h.again > 0 || !now.Before(renewAt(h))) && !now.Before(h.nextTry) {
			h.renewing, h.seen = true, h.again
			renew = append(renew, h)
		}
	}
	for _, h := range lapsed {
		// The source should no longer take it; revoke anyway, until expiry plus a margin.
		due = append(due, &retired{e: h.e, tok: h.tok, at: now, why: "lapsed: renewal did not succeed before expiry"})
	}
	keep := g.old[:0]
	for _, r := range g.old {
		if now.Before(r.at) {
			keep = append(keep, r)
		} else {
			due = append(due, r)
		}
	}
	g.old = keep
	keepRe := g.reissue[:0]
	for _, p := range g.reissue {
		if now.Before(p.at) {
			keepRe = append(keepRe, p)
		} else {
			again = append(again, p)
		}
	}
	g.reissue = keepRe
	g.mu.Unlock()
	for _, h := range lapsed {
		g.record(ctx, h.e, EventFailed, "renewal did not succeed before the credential expired; the box has none")
		if err := g.o.Ledger.Unassign(context.WithoutCancel(ctx), g.name, h.box, h.e.Name); err != nil {
			g.o.Log.Error("secrets issuer: an assignment was not removed", "issuer", g.name, "err", err)
		}
	}
	g.parallel(len(renew), func(i int) { g.renew(ctx, renew[i]) })
	g.parallel(len(due), func(i int) { g.retry(ctx, due[i]) })
	for _, p := range again {
		g.reissueOne(ctx, p)
	}
	next := g.next()
	if next.IsZero() || next.After(now.Add(tickCap)) {
		next = now.Add(tickCap)
	}
	return next
}

// parallel runs f(0..n-1), at most Options.Renewers at once.
func (g *Minted) parallel(n int, f func(int)) {
	sem := make(chan struct{}, g.o.Renewers)
	var wg sync.WaitGroup
	for i := range n {
		sem <- struct{}{}
		wg.Add(1)
		go func() {
			defer func() { <-sem; wg.Done() }()
			f(i)
		}()
	}
	wg.Wait()
}

// next is the earliest time Tick has work (zero: none).
func (g *Minted) next() time.Time {
	g.mu.Lock()
	defer g.mu.Unlock()
	var t time.Time
	early := func(x time.Time) {
		if t.IsZero() || x.Before(t) {
			t = x
		}
	}
	for _, h := range g.held {
		if h.pending {
			continue
		}
		at := renewAt(h)
		if h.recheck || h.again > 0 {
			at = h.nextTry
		}
		if h.nextTry.After(at) {
			at = h.nextTry
		}
		if h.tok.Expires().Before(at) {
			at = h.tok.Expires()
		}
		early(at)
	}
	for _, r := range g.old {
		early(r.at)
	}
	for _, p := range g.reissue {
		early(p.at)
	}
	return t
}

func (g *Minted) renew(ctx context.Context, h *held) {
	k := heldKey(h.box, h.e.Name)
	// unchecked is fail for a check that could not be asked: a credential
	// taken back from an earlier run that no check of this run has passed
	// is revoked once recheckGrace has gone by, never kept to its expiry
	// on the earlier run's word alone.
	var fail func(string)
	unchecked := func(why string) {
		g.mu.Lock()
		over := h.recheck && !g.o.Now().Before(g.born.Add(recheckGrace))
		if over {
			h.renewing = false
		}
		g.mu.Unlock()
		if over {
			g.endOne(ctx, k, "held over from an earlier run, and its checks did not answer within the grace: "+why)
			return
		}
		fail(why)
	}
	fail = func(why string) {
		g.record(ctx, h.e, EventFailed, "renewal: "+why)
		g.o.Log.Warn("secrets issuer: renewal failed; the old credential stays until it expires", "issuer", g.name,
			"box", h.box.key(), "name", h.e.Name, "why", why)
		g.mu.Lock()
		h.renewing, h.nextTry = false, g.o.Now().Add(retryEvery)
		g.mu.Unlock()
	}
	g.mu.Lock()
	closed := g.closed
	g.mu.Unlock()
	if closed {
		g.mu.Lock()
		h.renewing = false
		g.mu.Unlock()
		return
	}
	class, err := g.o.ClassOf(ctx, h.box)
	if err != nil || class != ClassTrusted {
		g.mu.Lock()
		h.renewing = false
		g.mu.Unlock()
		g.End(ctx, h.box, EndHostDemoted)
		return
	}
	if err := g.takesSecrets(ctx, h.box); err != nil {
		g.mu.Lock()
		h.renewing = false
		g.mu.Unlock()
		var ae *api.Error
		if errors.As(err, &ae) && ae.Code == api.CodeUnavailable {
			unchecked("asking whether the box's host may hold a secret: " + err.Error())
			return
		}
		g.End(ctx, h.box, EndSwapUnsafe) // its swap is not safe now: nothing more goes there, and what is there is revoked
		return
	}
	g.mu.Lock()
	req := h.req
	g.mu.Unlock()
	if req.Subject.Job != nil {
		why, err := g.jobHolds(ctx, req)
		if err != nil {
			unchecked("asking whether the job still holds the box: " + err.Error())
			return
		}
		if why != "" {
			g.mu.Lock()
			h.renewing = false
			g.mu.Unlock()
			g.End(ctx, h.box, EndJobCompleted)
			return
		}
	}
	// The kind's own check again: what it judged at issue (the identity
	// a token acts as, its role) may have changed since.
	p, why, err := g.check(ctx, req)
	if err != nil {
		unchecked("asking the kind's check: " + err.Error())
		return
	}
	if why != "" {
		g.mu.Lock()
		h.renewing = false
		g.mu.Unlock()
		g.endOne(ctx, k, "refused at renewal: "+why)
		return
	}
	dec, err := g.o.Check(ctx, req)
	if err == nil && dec.Grant == "" {
		err = errors.New("no grant named")
	}
	if err != nil {
		g.mu.Lock()
		h.renewing = false
		g.mu.Unlock()
		g.endOne(ctx, k, "no grant at renewal: "+err.Error())
		return
	}
	g.mu.Lock()
	h.req.Grant, h.e.Grant = dec.Grant, dec.Grant // a renewal is under the grant that covers it now
	e, req := h.e, h.req
	g.mu.Unlock()
	e.TokenProject, e.TokenArea = p.project, p.area // the check just now decided where it acts
	tok, err := g.mint(ctx, e, &req, p)
	if err != nil {
		fail(err.Error())
		return
	}
	e.HostClass, e.ExpiresAt, e.HashedToken = class, tok.Expires(), tok.Hashed()
	if err := g.record(ctx, e, EventRenewed, ""); err != nil {
		g.revokeNow(ctx, e, tok, "the ledger refused the renewal")
		fail("the ledger refused the row")
		return
	}
	if err := g.deliver(ctx, h.box, h.e.Name, tok); err != nil {
		// A renewal that may have reached the box is retried all the same: the
		// box may now hold the revoked new credential, and only a renewal puts
		// a live one back (a whole-file replace, never a second live value).
		if errors.Is(err, rt.ErrMaybeDelivered) {
			g.record(ctx, e, EventMaybeDelivered, "renewal: "+err.Error())
		}
		g.revokeNow(ctx, e, tok, "renewal delivery failed")
		fail("delivery: " + err.Error())
		return
	}
	g.mu.Lock()
	if g.held[k] != h || (g.closed && !g.keeps(h.req)) { // ended or closed meanwhile: they revoked the old one
		g.mu.Unlock()
		g.revokeNow(ctx, e, tok, "the box ended during renewal")
		return
	}
	// Closed meanwhile with a credential it keeps: the new one, now in the
	// box, is the one kept, and the old one is left to the next Start's
	// settle (it is no longer the box's newest).
	old := &retired{e: h.e, tok: h.tok, at: g.o.Now().Add(g.o.Grace), why: "renewed"}
	h.e, h.req, h.plan, h.tok, h.minted, h.renewing, h.nextTry, h.recheck = e, req, p, tok, g.o.Now(), false, time.Time{}, false
	h.again -= h.seen
	g.old = append(g.old, old)
	g.mu.Unlock()
}

// retry revokes a retired credential, or reschedules it. One still
// unrevoked lapseMargin past its expiry is recorded as expired and dropped.
func (g *Minted) retry(ctx context.Context, r *retired) {
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), mintTimeout)
	err := g.b.revoke(rctx, r.tok)
	cancel()
	e := r.e
	e.ExpiresAt, e.HashedToken = r.tok.Expires(), r.tok.Hashed()
	if err == nil {
		g.record(ctx, e, EventRevoked, r.why)
		return
	}
	now := g.o.Now()
	if !now.Before(r.tok.Expires().Add(lapseMargin)) {
		g.record(ctx, e, EventExpired, "revocation never succeeded ("+r.why+"): "+scrub(err.Error(), r.tok))
		return
	}
	if r.tries == 0 {
		g.record(ctx, e, EventFailed, "revoke failed ("+r.why+"): "+scrub(err.Error(), r.tok))
	}
	r.tries++
	r.at = now.Add(min(retryEvery*time.Duration(r.tries), retryMax))
	g.mu.Lock()
	g.old = append(g.old, r)
	g.mu.Unlock()
}

// End revokes every credential issued for box, and any renewed-away one of
// it still in its grace, and forgets the box's assignments. A revocation the
// source does not confirm is retried by Tick until it does or the credential
// is well past its expiry. One being issued is revoked as its issue
// finishes.
func (g *Minted) End(ctx context.Context, box Box, why EndReason) error {
	if err := g.o.Ledger.Unassign(context.WithoutCancel(ctx), g.name, box, ""); err != nil {
		g.o.Log.Error("secrets issuer: an assignment was not removed; Start asks the owner before issuing to it", "issuer", g.name,
			"box", box.key(), "err", err)
	}
	g.settleEarlier(ctx, string(why), func(e Entry) bool { return e.Project == box.Project && e.Box == box.ID })
	g.mu.Lock()
	keep := g.reissue[:0]
	for _, p := range g.reissue {
		if p.req.Box.key() != box.key() {
			keep = append(keep, p)
		}
	}
	g.reissue = keep
	g.mu.Unlock()
	return g.revokeBox(ctx, box, string(why))
}

// EndGrant revokes every credential issued under grant id and forgets those
// assignments (the grant was deleted; the grants package calls it).
func (g *Minted) EndGrant(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("issuers: EndGrant needs a grant id")
	}
	g.settleEarlier(ctx, string(EndGrant), func(e Entry) bool { return e.Grant == id })
	var ks []string
	g.mu.Lock()
	for k, h := range g.held {
		if h.req.Grant == id {
			ks = append(ks, k)
		}
	}
	keep := g.reissue[:0]
	for _, p := range g.reissue {
		if p.req.Grant != id {
			keep = append(keep, p)
		}
	}
	g.reissue = keep
	g.mu.Unlock()
	for _, k := range ks {
		g.endOne(ctx, k, string(EndGrant))
	}
	reqs, err := g.o.Ledger.Assigned(ctx, g.name)
	if err != nil {
		return err
	}
	for _, r := range reqs {
		if r.Grant == id {
			if err := g.o.Ledger.Unassign(context.WithoutCancel(ctx), g.name, r.Box, r.Name); err != nil {
				return err
			}
		}
	}
	return nil
}

// endOne revokes the credential held under k and forgets its assignment.
func (g *Minted) endOne(ctx context.Context, k, why string) {
	g.mu.Lock()
	h := g.held[k]
	if h != nil {
		delete(g.held, k)
	}
	g.mu.Unlock()
	if h == nil || h.pending {
		return
	}
	if err := g.o.Ledger.Unassign(context.WithoutCancel(ctx), g.name, h.box, h.e.Name); err != nil {
		g.o.Log.Error("secrets issuer: an assignment was not removed", "issuer", g.name, "err", err)
	}
	g.revokeNow(ctx, h.e, h.tok, why)
}

// revokeBox revokes box's credentials, keeping its assignments.
func (g *Minted) revokeBox(ctx context.Context, box Box, why string) error {
	var hs []*held
	var olds []*retired
	g.mu.Lock()
	for k, h := range g.held {
		if h.box.key() == box.key() {
			delete(g.held, k)
			if !h.pending {
				hs = append(hs, h)
			}
		}
	}
	keep := g.old[:0]
	for _, r := range g.old {
		if r.e.Project == box.Project && r.e.Box == box.ID {
			olds = append(olds, r)
		} else {
			keep = append(keep, r)
		}
	}
	g.old = keep
	g.mu.Unlock()
	failed := 0
	for _, h := range hs {
		if !g.revokeNow(ctx, h.e, h.tok, why) {
			failed++
		}
	}
	for _, r := range olds {
		r.why = why
		g.retry(ctx, r)
	}
	if failed > 0 {
		return g.unavailable("%d revocation(s) for box %s not confirmed; retried until the source confirms or the credential expires", failed, box.key())
	}
	return nil
}

// Sweep ends every box holding a credential that live does not answer true
// for, and, until Start has succeeded, every box an earlier run left a kept
// credential in (earlierBoxes).
func (g *Minted) Sweep(ctx context.Context, live func(Box) bool) {
	seen := g.earlierBoxes(ctx)
	g.mu.Lock()
	for _, h := range g.held {
		if !h.pending {
			seen[h.box.key()] = h.box
		}
	}
	g.mu.Unlock()
	for _, b := range seen {
		if !live(b) {
			g.End(ctx, b, EndGone)
		}
	}
}

// EndUntrusted ends every box holding a credential, or being issued one,
// that ClassOf no longer answers trusted for (EndHostDemoted). A box being
// issued is ended too: its issue then revokes what it minted. A box whose
// issue starts after this read asks ClassOf itself once it holds the name
// (stillHolds), so a demotion is never missed between the two.
//
// Until Start has succeeded it also checks every box an earlier run left a
// kept credential in (earlierBoxes): its class, and its host's swap, which
// for a held box is asked at each renewal but for these at nothing else. A
// swap that cannot be asked now (unavailable) ends nothing.
func (g *Minted) EndUntrusted(ctx context.Context) {
	earlier := g.earlierBoxes(ctx)
	seen := map[string]Box{}
	g.mu.Lock()
	for _, h := range g.held {
		seen[h.box.key()] = h.box
	}
	g.mu.Unlock()
	for k, b := range earlier {
		if _, ok := seen[k]; !ok {
			seen[k] = b
		}
	}
	for k, b := range seen {
		if class, err := g.o.ClassOf(ctx, b); err != nil || class != ClassTrusted {
			g.End(ctx, b, EndHostDemoted)
			continue
		}
		if _, ok := earlier[k]; !ok {
			continue
		}
		var ae *api.Error
		if err := g.takesSecrets(ctx, b); err != nil && !(errors.As(err, &ae) && ae.Code == api.CodeUnavailable) {
			g.End(ctx, b, EndSwapUnsafe)
		}
	}
}

// Start settles what an earlier run minted and did not revoke: the backend
// revokes each it can, recorded revoked; the rest lapse at their expiry,
// recorded expired_unrevoked. The one exception is a job's credential that
// the earlier run left valid at its stop (keptOver): if its box still
// lives it is held again (takeBack), so the box keeps a working credential
// across the restart, and the next Tick renews it, asking every check
// again. Every other assignment is issued again, through the whole of
// Issue (ceiling, class, grant), to every assigned box its owner says still
// lives, delivering the new credential in place of the old. An assignment
// whose box is gone, or that no longer passes, is dropped; one the source
// fails for is tried again by Tick.
func (g *Minted) Start(ctx context.Context) error {
	es, err := g.o.Ledger.Outstanding(ctx, g.name)
	if err != nil {
		return err
	}
	reqs, err := g.o.Ledger.Assigned(ctx, g.name)
	if err != nil {
		return err
	}
	kept := g.keptOver(es, reqs)
	for _, e := range es {
		if !e.At.Before(g.born) {
			continue
		}
		if k, ok := kept[entryKey(e)]; ok && k.HashedToken == e.HashedToken {
			continue
		}
		if err := g.settleOne(ctx, e); err != nil {
			return err
		}
	}
	for _, req := range reqs {
		if e, ok := kept[heldKey(req.Box, req.Name)]; ok {
			g.takeBack(ctx, req, e)
			continue
		}
		g.reissueOne(ctx, &pendingIssue{req: req})
	}
	g.mu.Lock()
	g.started = true
	g.mu.Unlock()
	return nil
}

// settleEarlier revokes now, by the backend, each credential an earlier run
// left outstanding that match picks, until Start has succeeded: a kept
// credential (keeps) is not in held until Start takes it back, so a box or
// grant that ends before then would otherwise leave it valid until Start
// succeeds or it expires. One the backend cannot revoke now stays
// outstanding for Start to settle. Once Start has succeeded every earlier
// credential is settled or held, and the end revokes it through held.
func (g *Minted) settleEarlier(ctx context.Context, why string, match func(Entry) bool) {
	es := g.earlier(ctx)
	if len(es) == 0 {
		return
	}
	mine := map[string]bool{} // this run's own: the end revokes them through held and old
	g.mu.Lock()
	for _, h := range g.held {
		if h.tok != nil {
			mine[h.tok.Hashed()] = true
		}
	}
	for _, r := range g.old {
		mine[r.tok.Hashed()] = true
	}
	g.mu.Unlock()
	for _, e := range es {
		if mine[e.HashedToken] || !match(e) {
			continue
		}
		if !g.b.settle(ctx, e) {
			g.o.Log.Warn("secrets issuer: a credential of an earlier run was not revoked at its end; the next start settles it", "issuer", g.name,
				"box", e.Project+"/"+e.Box, "name", e.Name)
			continue
		}
		g.record(ctx, e, EventRevoked, why) // a refusal is logged by record
	}
}

// earlier is, until Start has succeeded and for a kind that keeps
// (backend.keeps), what an earlier run left outstanding: Start has not yet
// settled it or taken it back into held, so an end that walks held alone
// would miss it. Nil once started, for a kind that does not keep, or when
// the ledger cannot be read (logged; the next start settles it).
func (g *Minted) earlier(ctx context.Context) []Entry {
	g.mu.Lock()
	started := g.started
	g.mu.Unlock()
	if started || !g.b.keeps() {
		return nil
	}
	es, err := g.o.Ledger.Outstanding(ctx, g.name)
	if err != nil {
		g.o.Log.Error("secrets issuer: reading what an earlier run left, to end it; the next start settles it", "issuer", g.name, "err", err)
		return nil
	}
	var out []Entry
	for _, e := range es {
		if e.At.Before(g.born) {
			out = append(out, e)
		}
	}
	return out
}

// earlierBoxes is, by box key, each box holding a credential of an earlier
// run (earlier): the boxes EndUntrusted and Sweep check besides those in
// held; End revokes it through settleEarlier.
func (g *Minted) earlierBoxes(ctx context.Context) map[string]Box {
	out := map[string]Box{}
	for _, e := range g.earlier(ctx) {
		b := Box{Project: e.Project, Area: e.Area, ID: e.Box, Host: e.Host}
		out[b.key()] = b
	}
	return out
}

// settleOne settles e, a credential of an earlier run: revoked by the
// backend if it can, else recorded to lapse at its expiry. err is the
// ledger refusing the row.
func (g *Minted) settleOne(ctx context.Context, e Entry) error {
	if g.b.settle(ctx, e) {
		return g.record(ctx, e, EventRevoked, "the authority restarted: a credential of an earlier run, revoked at start")
	}
	g.o.Log.Warn("secrets issuer: a credential of an earlier run could not be revoked; it lapses at its expiry", "issuer", g.name,
		"box", e.Project+"/"+e.Box, "name", e.Name, "repo", e.Repo, "expires", e.ExpiresAt)
	return g.record(ctx, e, EventExpiredUnrevoked, "the authority restarted: the credential was held in memory only and lapses at its expiry")
}

// entryKey is the held key of ledger entry e's box and name.
func entryKey(e Entry) string { return heldKey(Box{Project: e.Project, ID: e.Box}, e.Name) }

// keptOver is, by held key, each credential an earlier run left valid for
// Start to take back: for a kind that keeps, the newest outstanding entry
// of an earlier run under a job's assignment of the same box, name and
// subject, with at least minLease left. A box whose newest entry does not
// qualify gets none back (an older one is no longer what the box holds).
func (g *Minted) keptOver(es []Entry, reqs []Request) map[string]Entry {
	if !g.b.keeps() {
		return nil
	}
	newest := map[string]Entry{}
	for _, e := range es { // oldest first (Outstanding): a later one replaces it
		if e.At.Before(g.born) {
			newest[entryKey(e)] = e
		}
	}
	out := map[string]Entry{}
	limit := g.o.Now().Add(minLease)
	for _, req := range reqs {
		k := heldKey(req.Box, req.Name)
		e, ok := newest[k]
		if !ok || !g.keeps(req) || e.Kind != g.b.kind() || e.Subject != g.base(req).Subject || !e.ExpiresAt.After(limit) {
			continue
		}
		out[k] = e
	}
	return out
}

// keeps reports whether req's credential is left valid when the issuer
// closes (backend.keeps): a job's only. An identity's could not pass again
// after a restart (its caller is kept in memory only), so it is revoked.
func (g *Minted) keeps(req Request) bool { return g.b.keeps() && req.Subject.Job != nil }

// takeBack holds e, a credential an earlier run left valid in req's box at
// its stop, again: if the box lives, as if issued here, due for renewal at
// the next Tick (recheck), which asks the class, the swap, whether the job
// still holds the box, the kind's check and the grant again and ends it on
// a refusal. Otherwise, or if the box is held here already, e is settled
// now and the assignment goes the way of any other (reissueOne).
func (g *Minted) takeBack(ctx context.Context, req Request, e Entry) {
	k := heldKey(req.Box, req.Name)
	live, err := g.o.Live(ctx, req.Box)
	if err == nil && live {
		e.Job = req.Subject.Job // published, not stored
		h := &held{e: e, req: req, box: req.Box, plan: plan{perms: permMap(e.Permissions)},
			tok: heldOver{hash: e.HashedToken, exp: e.ExpiresAt}, minted: e.At, done: closedDone, recheck: true, nextTry: g.o.Now()}
		g.mu.Lock()
		cur := g.held[k]
		switch {
		case cur != nil && !cur.pending && cur.tok.Hashed() == e.HashedToken: // a Start tried again: held already
			g.mu.Unlock()
			return
		case cur == nil && !g.closed:
			g.held[k] = h
			g.mu.Unlock()
			g.o.Log.Info("secrets issuer: a credential of the earlier run is held again; it is renewed at once", "issuer", g.name,
				"box", req.Box.key(), "name", req.Name)
			return
		}
		g.mu.Unlock()
	}
	if err := g.settleOne(ctx, e); err != nil {
		g.o.Log.Error("secrets issuer: the ledger refused a settle row; the next start settles it again", "issuer", g.name, "err", err)
	}
	g.reissueOne(ctx, &pendingIssue{req: req})
}

// closedDone is a held entry's done for one never pending.
var closedDone = func() chan struct{} { c := make(chan struct{}); close(c); return c }()

// reissueOne issues an assignment again if its box lives.
func (g *Minted) reissueOne(ctx context.Context, p *pendingIssue) {
	req := p.req
	unassign := func() {
		if err := g.o.Ledger.Unassign(context.WithoutCancel(ctx), g.name, req.Box, req.Name); err != nil {
			g.o.Log.Error("secrets issuer: an assignment was not removed", "issuer", g.name, "err", err)
		}
	}
	later := func() {
		if p.tries++; p.tries >= reissueTries {
			g.o.Log.Warn("secrets issuer: giving up issuing again after a restart", "issuer", g.name, "box", req.Box.key(), "name", req.Name)
			unassign()
			return
		}
		p.at = g.o.Now().Add(retryEvery)
		g.mu.Lock()
		g.reissue = append(g.reissue, p)
		g.mu.Unlock()
	}
	live, err := g.o.Live(ctx, req.Box)
	if err != nil {
		later()
		return
	}
	if !live {
		unassign()
		return
	}
	_, err = g.issue(ctx, req, true)
	var ae *api.Error
	switch {
	case err == nil:
	case errors.Is(err, errClosed):
	case errors.Is(err, rt.ErrMaybeDelivered):
		unassign() // never delivered again: the box keeps nothing live (the credential was revoked)
	case errors.As(err, &ae) && ae.Code == api.CodeUnavailable:
		later()
	case errors.As(err, &ae) && ae.Code == api.CodeConflict:
		// the box holds another request under the name now: its row stands
	default:
		unassign()
	}
}

// Close refuses every later Issue and renewal, and revokes every credential
// still held and every renewed-away one, except a job's credential of a
// kind that keeps (keeps): that one stays valid and outstanding in the
// ledger, serving nothing while this authority is down, so the next Start
// takes it back and the job's box is never left with a revoked one across
// a restart. It keeps the assignments, so Start issues again. One the
// source does not confirm stays outstanding in the ledger, and the next
// Start settles it.
func (g *Minted) Close(ctx context.Context) error {
	var ends []*held
	g.mu.Lock()
	g.closed = true
	for k, h := range g.held {
		if !h.pending && g.keeps(h.req) {
			continue
		}
		delete(g.held, k) // one being issued revokes what it mints
		if !h.pending {
			ends = append(ends, h)
		}
	}
	olds := g.old
	g.old, g.reissue = nil, nil
	g.mu.Unlock()
	failed := 0
	for _, h := range ends {
		if !g.revokeNow(ctx, h.e, h.tok, string(EndShutdown)) {
			failed++
		}
	}
	for _, r := range olds {
		g.retry(ctx, r)
	}
	g.mu.Lock()
	g.old = nil // Close does not keep retrying; Start settles the rest
	g.mu.Unlock()
	if failed > 0 {
		return g.unavailable("%d revocation(s) not confirmed at close; the next start settles them", failed)
	}
	return nil
}
