package vmhost

// Admission (binding key admission_url): a host that runs other work beside
// Potluck may name a controller Potluck must ask for room before every VM.
// Package admissionapi is the contract: types, paths, statuses. This is its
// client.
//
// The run's supervisor makes every call, so the lease holds while the daemon
// is down, as the TTL does. It renews at a third of admission_ttl_s (default
// 120 s). admission_token_file (a 0600 file) holds the bearer token.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/sengirunners/potluck/admissionapi"
)

const defaultAdmissionTTL = 120

// admission is a host's admission controller.
type admission struct {
	url, token string
	ttl        int
	hc         *http.Client
}

// noRoom is a 409: the controller has no room now.
type noRoom struct {
	reason string
	retry  int
}

func (e noRoom) Error() string {
	if e.retry > 0 {
		return fmt.Sprintf("no room on this host now: %s (retry in %d s)", e.reason, e.retry)
	}
	return "no room on this host now: " + e.reason
}

// errLeaseGone: the controller took the room back (404 or 410 on renew).
var errLeaseGone = errors.New("the host's admission controller took the room back")

func newAdmission(c config) (*admission, error) {
	if c.AdmissionURL == "" {
		return nil, nil
	}
	// No redirects: a 3xx would turn a POST or DELETE into something else,
	// or send it elsewhere; it surfaces as an error instead.
	hc := &http.Client{Timeout: 15 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	a := &admission{url: strings.TrimRight(c.AdmissionURL, "/"), ttl: c.AdmissionTTL, hc: hc}
	if c.AdmissionTokenFile != "" {
		tok, err := admissionapi.ReadToken(c.AdmissionTokenFile)
		if err != nil {
			return nil, fmt.Errorf("admission_token_file: %w", err)
		}
		a.token = tok
	}
	return a, nil
}

func (a *admission) call(ctx context.Context, method, path string, in, out any) (int, error) {
	var body io.Reader
	if in != nil {
		b, _ := json.Marshal(in)
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, a.url+path, body)
	if err != nil {
		return 0, err
	}
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if a.token != "" {
		req.Header.Set("Authorization", "Bearer "+a.token)
	}
	resp, err := a.hc.Do(req)
	if err != nil {
		return 0, fmt.Errorf("admission controller: %v", err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if out != nil && len(b) > 0 && resp.StatusCode < 500 {
		if err := json.Unmarshal(b, out); err != nil && resp.StatusCode < 300 {
			return resp.StatusCode, fmt.Errorf("admission controller: %s %s answered %d with no JSON: %v", method, path, resp.StatusCode, err)
		}
	}
	return resp.StatusCode, nil
}

type admissionLease = admissionapi.Grant

// take asks for room for one VM.
func (a *admission) take(ctx context.Context, vcpu, memoryMiB int, holder string) (admissionLease, error) {
	var out struct {
		admissionapi.Grant
		admissionapi.Refusal
	}
	code, err := a.call(ctx, http.MethodPost, admissionapi.LeasesPath,
		admissionapi.LeaseRequest{VCPU: vcpu, MemoryMiB: memoryMiB, Holder: holder, TTLS: a.ttl}, &out)
	switch {
	case err != nil:
		return admissionLease{}, err
	case admissionapi.NoRoom(code):
		if out.Reason == "" {
			out.Reason = "the controller gave no reason"
		}
		return admissionLease{}, noRoom{out.Reason, out.RetryS}
	case !admissionapi.Granted(code):
		return admissionLease{}, fmt.Errorf("admission controller: POST /leases answered %d", code)
	case out.Lease == "" || out.ExpiresAt.IsZero():
		return admissionLease{}, fmt.Errorf("admission controller: POST /leases answered no lease or expires_at")
	}
	return out.Grant, nil
}

// renew extends a lease: errLeaseGone when the controller took it back.
func (a *admission) renew(ctx context.Context, lease string) (time.Time, error) {
	var out admissionapi.Renewal
	code, err := a.call(ctx, http.MethodPost, admissionapi.RenewPath(lease), admissionapi.RenewRequest{TTLS: a.ttl}, &out)
	switch {
	case err != nil:
		return time.Time{}, err
	case admissionapi.Gone(code):
		return time.Time{}, errLeaseGone
	case !admissionapi.Renewed(code) || out.ExpiresAt.IsZero():
		return time.Time{}, fmt.Errorf("admission controller: renew answered %d", code)
	}
	return out.ExpiresAt, nil
}

// release gives the room back; a lease already gone is fine.
func (a *admission) release(ctx context.Context, lease string) error {
	code, err := a.call(ctx, http.MethodDelete, admissionapi.LeasePath(lease), nil, nil)
	switch {
	case err != nil:
		return err
	case admissionapi.Released(code):
		return nil
	}
	return fmt.Errorf("admission controller: DELETE answered %d", code)
}

// held is a supervisor's lease: renewed at a third of its TTL from its own
// goroutine (keepAlive), so a slow controller never delays the supervisor's
// deadline or reclaim checks, and lost once the controller takes it back or
// it lapses unrenewed.
type held struct {
	a              *admission
	lease          admissionLease
	renewed, tried time.Time
	lost           chan struct{} // closed when the lease is lost; err says why
	err            error
	done           chan struct{}         // closed when keepAlive returns
	confirmed      func(time.Time) error // a host guard may extend only on confirmed renewals
}

// keepAlive renews until ctx ends or the lease is lost.
func (h *held) keepAlive(ctx context.Context) {
	defer close(h.done)
	t := time.NewTicker(250 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if err := h.keep(ctx, now); err != nil {
				h.err = err
				close(h.lost)
				return
			}
		}
	}
}

// gone answers why the lease is lost, nil while it holds.
func (h *held) gone() error {
	if h == nil {
		return nil
	}
	select {
	case <-h.lost:
		return h.err
	default:
		return nil
	}
}

// renewRetry spaces renewals that failed while time is left.
var renewRetry = 5 * time.Second

// due says whether a renewal is due.
func (h *held) due(now time.Time) bool {
	return now.Sub(h.renewed) >= time.Duration(h.a.ttl)*time.Second/3 && now.Sub(h.tried) >= renewRetry
}

// keep renews when due; an error means the VM must end (taken back, or
// lapsed while the controller did not answer).
func (h *held) keep(ctx context.Context, now time.Time) error {
	if !h.due(now) {
		return nil
	}
	h.tried = now
	// A renewal waits at most 5 s, and never past the lease's end.
	wait := min(5*time.Second, time.Until(h.lease.ExpiresAt))
	if wait < time.Second {
		wait = time.Second
	}
	rctx, cancel := context.WithTimeout(ctx, wait)
	exp, err := h.a.renew(rctx, h.lease.Lease)
	cancel()
	switch {
	case err == nil:
		if h.confirmed != nil {
			if err := h.confirmed(exp); err != nil {
				return fmt.Errorf("host deadline renewal: %w", err)
			}
		}
		h.lease.ExpiresAt, h.renewed = exp, now
		return nil
	case errors.Is(err, errLeaseGone):
		return err
	case now.After(h.lease.ExpiresAt):
		return fmt.Errorf("the admission lease lapsed: %v", err)
	}
	return nil // a failed renewal with time left: try again next tick
}
