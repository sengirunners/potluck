package issuers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/secrets"
)

// KindProviderLease is the credential kind a lease backend mints.
const KindProviderLease = computeapi.SecretKindProviderLease

// kindLease is the issuer's name in the module: it has no config entry (the
// backend is registered by the program that embeds Potluck, not named in
// config.json), so a daemon with no backend runs no such issuer at all.
const kindLease = "provider-lease"

// LeaseBackend is a program's source of provider credentials (a coding
// agent's login) for boxes. The program that embeds Potluck registers one
// with ProvideLeaseBackend before the daemon's modules are built; Potluck
// itself has none, imports nothing of whoever supplies it, and a pool
// without one mints no provider-lease secrets.
//
// The lifecycle is the other minted kinds' (Minted): the grant check, the
// trusted-machine rule, delivery into the box's secrets directory, renewal
// at two thirds of the credential's life, and release at every way the box
// ends or its grant is removed. The backend only answers who gets which
// credential.
type LeaseBackend interface {
	// Lease picks a credential for req and holds it for req.Holder. Every
	// call answers a lease id of its own: a renewal is a new Lease, and the
	// renewed-away lease is Released after a grace period, so Release must
	// end exactly the lease it is given. An error that is an *api.Error
	// with the code forbidden, not_found or bad_request is a refusal,
	// answered with that code (forbidden: no seat for this holder); any
	// other error is an outage, answered unavailable, which a caller asks
	// again. Its text reaches the ledger and the answer, so it must hold no
	// secret.
	Lease(ctx context.Context, req LeaseRequest) (LeaseCredential, error)
	// Release ends lease id. It is asked again after a failure and for a
	// lease an earlier run left (the id is all that is kept), so an id it
	// does not know, or has already ended, answers nil.
	Release(ctx context.Context, id string) error
}

// LeaseRequest is what a backend is asked. Provider and Model are the
// request's; Holder names who the credential is for ("identity:<id>"); Box
// is where it lands, HostClass that box's machine's class (always trusted:
// nothing is leased to another). Name is the file name the credential must
// take in the box (the request's): a backend answers a credential of that
// name, or refuses, rather than lease one that is released again unused.
type LeaseRequest struct {
	Provider  string
	Model     string // "": any
	Holder    string
	Name      string
	Box       Box
	HostClass string
}

// LeaseCredential is what a backend answers. Name is the file name in the
// box, which must be the request's name; Value its bytes, delivered by file
// descriptor and shown nowhere else. LeaseID is an opaque, non-secret id: it
// goes to the ledger and the events as the credential's hash. ExpiresAt is
// zero for none (the credential then lasts as long as the box's lease, at
// most leaseLife).
type LeaseCredential struct {
	Name      string
	Value     secrets.Value
	LeaseID   string
	ExpiresAt time.Time
}

// leaseLife is the longest a provider-lease is held without being leased
// again.
const leaseLife = 12 * time.Hour

const leaseBackendService = "issuers.leasebackend"

// ProvideLeaseBackend registers the program's lease backend on d, before
// wiring builds the modules (NewModule reads it once). Without one,
// provider-lease is refused everywhere with a door that says so.
func ProvideLeaseBackend(d *core.Deps, b LeaseBackend) { d.Provide(leaseBackendService, b) }

// leaseBackendOf is the backend registered on d, or nil.
func leaseBackendOf(d *core.Deps) LeaseBackend {
	b, _ := d.Service(leaseBackendService).(LeaseBackend)
	if isNilBackend(b) {
		return nil
	}
	return b
}

// isNilBackend is true for no backend and for a typed nil inside the
// interface, which passes a == nil and panics at first use.
func isNilBackend(b LeaseBackend) bool {
	if b == nil {
		return true
	}
	v := reflect.ValueOf(b)
	switch v.Kind() {
	case reflect.Pointer, reflect.Map, reflect.Slice, reflect.Func, reflect.Chan, reflect.Interface:
		return v.IsNil()
	}
	return false
}

// safeLease runs a backend so that a panic in it is an error whose text
// holds nothing the panic carried (a panic value can hold a credential, and
// an unrecovered one reaches net/http's log or stops the renewal loop).
type safeLease struct{ b LeaseBackend }

func (s safeLease) Lease(ctx context.Context, req LeaseRequest) (got LeaseCredential, err error) {
	defer func() {
		if r := recover(); r != nil {
			got, err = LeaseCredential{}, errors.New("the lease backend panicked in Lease")
		}
	}()
	return s.b.Lease(ctx, req)
}

func (s safeLease) Release(ctx context.Context, id string) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = errors.New("the lease backend panicked in Release")
		}
	}()
	return s.b.Release(ctx, id)
}

// leaseRefusals are the codes of a backend's error that are a refusal for
// good, answered as they are; any other is an outage (unavailable).
var leaseRefusals = []string{api.CodeForbidden, api.CodeNotFound, api.CodeBadRequest}

// NoLeaseBackend is the refusal where a provider-lease is asked of a pool
// that has no backend.
const NoLeaseBackend = "no provider-lease backend on this pool"

var (
	leaseProviderRE = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)
	leaseModelRE    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/\[\]-]{0,99}$`)
)

// leaseCred is a leased credential as a Credential: Reveal is the value,
// Hashed the lease id.
type leaseCred struct {
	id    string
	value secrets.Value
	exp   time.Time
}

func (c leaseCred) Reveal() string     { return c.value.Reveal() }
func (c leaseCred) Expires() time.Time { return c.exp }
func (c leaseCred) Hashed() string     { return c.id }
func (c leaseCred) String() string     { return "provider-lease " + c.id }
func (c leaseCred) GoString() string   { return c.String() }

// leaseBackend is the provider-lease kind over a registered LeaseBackend.
type leaseBackend struct {
	b       LeaseBackend
	classOf ClassOf
	expires BoxExpires
	now     func() time.Time
}

func newLeaseBackend(b LeaseBackend, o Options) (*leaseBackend, error) {
	if isNilBackend(b) || o.BoxExpires == nil {
		return nil, errors.New("a provider-lease issuer needs a lease backend and the boxes' leases")
	}
	return &leaseBackend{b: safeLease{b}, classOf: o.ClassOf, expires: o.BoxExpires, now: o.Now}, nil
}

func (b *leaseBackend) kind() string { return KindProviderLease }

func (b *leaseBackend) check(_ context.Context, req Request) (plan, string, error) {
	if req.Repo != "" || len(req.Permissions) > 0 || req.Role != "" || req.Reason != "" {
		return plan{}, "a provider-lease names a provider and a model, nothing else", nil
	}
	if req.Subject.Job != nil {
		return plan{}, "a provider-lease is for an identity: a job's is not built", nil
	}
	if !leaseProviderRE.MatchString(req.Provider) {
		return plan{}, "the provider is a lower case name such as claude", nil
	}
	if req.Model != "" && !leaseModelRE.MatchString(req.Model) {
		return plan{}, "the model is not a model name", nil
	}
	return plan{perms: map[string]string{"provider": req.Provider, "model": req.Model}}, "", nil
}

func (b *leaseBackend) mint(ctx context.Context, req *Request, _ plan) (Credential, error) {
	ctx, cancel := context.WithTimeout(ctx, mintTimeout)
	defer cancel()
	now := b.now()
	exp := now.Add(leaseLife)
	end, err := b.expires(ctx, req.Box)
	if err != nil {
		return nil, fmt.Errorf("reading the box's lease: %w", err)
	}
	if !end.IsZero() && end.Before(exp) {
		exp = end
	}
	if exp.Sub(now) < minLease {
		return nil, errors.New("the box's lease ends within a minute")
	}
	class, err := b.classOf(ctx, req.Box)
	if err != nil {
		return nil, fmt.Errorf("reading the box's machine class: %w", err)
	}
	got, err := b.b.Lease(ctx, LeaseRequest{Provider: req.Provider, Model: req.Model, Holder: "identity:" + req.Subject.IdentityID,
		Name: req.Name, Box: req.Box, HostClass: class})
	cred := leaseCred{id: got.LeaseID, value: got.Value, exp: exp}
	if !got.ExpiresAt.IsZero() && got.ExpiresAt.Before(exp) {
		cred.exp = got.ExpiresAt
	}
	// What was leased is released again unless it is exactly what was asked
	// for: a credential no one is told of must not stay held.
	bad := func(why string) (Credential, error) {
		if cred.id != "" {
			if err := b.revoke(context.WithoutCancel(ctx), cred); err != nil {
				return nil, &unrevokedError{cred: cred, err: errors.New(why + ", and releasing it failed")}
			}
		}
		return nil, errors.New(why + " (it was released)")
	}
	if err != nil {
		// A backend may answer a lease id together with an error: what it
		// holds is released, not left until the box ends.
		if got.LeaseID != "" {
			if rerr := b.revoke(context.WithoutCancel(ctx), cred); rerr != nil {
				return nil, &unrevokedError{cred: cred, err: fmt.Errorf("the lease backend did not lease, and releasing what it held failed: %w", err)}
			}
		}
		// The backend's error text is scrubbed of what it answered: a value
		// must never reach the answer or the ledger. A refusal keeps its code.
		why := errors.New("the lease backend did not lease: " + scrub(err.Error(), cred))
		if ae := (*api.Error)(nil); errors.As(err, &ae) && slices.Contains(leaseRefusals, ae.Code) {
			return nil, &refusedError{code: ae.Code, err: why}
		}
		return nil, why
	}
	switch {
	case got.LeaseID == "":
		return nil, errors.New("the lease backend answered no lease id")
	case got.Value.IsZero():
		return bad("the lease backend answered no value")
	case got.Name != req.Name:
		return bad("the lease backend named another file than the request's")
	case cred.exp.Sub(now) < minLease:
		return bad("the lease ends within a minute")
	}
	return cred, nil
}

func (b *leaseBackend) revoke(ctx context.Context, c Credential) error {
	switch t := c.(type) {
	case leaseCred:
		return b.b.Release(ctx, t.id)
	case heldOver:
		return b.b.Release(ctx, t.hash)
	}
	return api.Errorf(api.CodeInternal, "provider-lease: not a lease")
}

// settle releases an earlier run's lease by its id (the ledger kept it).
func (b *leaseBackend) settle(ctx context.Context, e Entry) bool {
	if e.HashedToken == "" {
		return false
	}
	return b.b.Release(ctx, e.HashedToken) == nil
}

// keeps: a lease is the backend's to end, not something that lapses with
// this authority, so Close releases it.
func (b *leaseBackend) keeps() bool { return false }

// LeaseCeiling is a provider-lease grant's ceiling:
//
//	{"providers": ["claude"], "models": ["claude-opus-5-5"]}
//
// models may be left out: any model.
type LeaseCeiling struct {
	Providers []string `json:"providers"`
	Models    []string `json:"models,omitempty"`
}

// LeaseParams is what a provider-lease request asks for.
type LeaseParams struct {
	Provider string `json:"provider"`
	Model    string `json:"model,omitempty"`
}

func parseLeaseCeiling(raw json.RawMessage) (LeaseCeiling, error) {
	var c LeaseCeiling
	if err := strict(raw, &c); err != nil {
		return c, fmt.Errorf("provider-lease ceiling: %w", err)
	}
	if len(c.Providers) == 0 {
		return c, errors.New(`provider-lease ceiling: {"providers": ["claude"], "models": [...]} names at least one provider`)
	}
	for _, p := range c.Providers {
		if !leaseProviderRE.MatchString(p) {
			return c, fmt.Errorf("provider-lease ceiling: provider %q is not a lower case name", p)
		}
	}
	for _, m := range c.Models {
		if !leaseModelRE.MatchString(m) {
			return c, fmt.Errorf("provider-lease ceiling: %q is not a model name", m)
		}
	}
	return c, nil
}

func (b *leaseBackend) ceiling(raw json.RawMessage) (json.RawMessage, error) {
	c, err := parseLeaseCeiling(raw)
	if err != nil {
		return nil, err
	}
	return json.Marshal(c)
}

func (b *leaseBackend) within(ceiling, params json.RawMessage) error {
	c, err := parseLeaseCeiling(ceiling)
	if err != nil {
		return err
	}
	var p LeaseParams
	if err := strict(params, &p); err != nil {
		return fmt.Errorf("provider-lease params: %w", err)
	}
	if !slices.Contains(c.Providers, p.Provider) {
		return errors.New("provider-lease params: this provider is outside the grant's ceiling")
	}
	if len(c.Models) > 0 && !slices.Contains(c.Models, p.Model) {
		return errors.New("provider-lease params: this model is outside the grant's ceiling")
	}
	return nil
}

// leaseSpec is the issuer's spec: a name and a kind, nothing configured.
func leaseSpec() Spec { return Spec{Name: kindLease, Kind: kindLease} }
