package tunnel

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// DefaultRideOut is how long a box credential's client waits for its
// authority to come back (RideOutRestarts): a restart takes about a minute.
const DefaultRideOut = 90 * time.Second

// rideOut is a transport's wait for its home across a short outage (a
// restart): it sends a request again, for up to window, only when the
// earlier attempt cannot have run on the home:
//
//   - a dial error, nothing of the request written (any method);
//   - an unsigned 502, 503, 504 or 52x/530 (the tunnel's own page while
//     the home is down) to a GET or HEAD, which change nothing;
//   - the door's signed refusal of a write before dispatch (its recovery
//     challenge), each time it is given within the window.
//
// A write whose bytes may have reached the home is never sent again
// without that signed refusal. Every attempt is signed and verified anew,
// so the answer handed back is verified as any other. The body is held
// whole by RoundTrip, so every attempt replays it exactly.
type rideOut struct {
	window      time.Duration
	first, most time.Duration // backoff: first wait, longest wait
	logf        func(string)  // one line per outage; nil: none
	down        atomic.Bool   // an outage is logged and not yet over
}

func newRideOut(window time.Duration, logf func(string)) *rideOut {
	if window <= 0 {
		window = DefaultRideOut
	}
	return &rideOut{window: window, first: 500 * time.Millisecond, most: 8 * time.Second, logf: logf}
}

func (r *rideOut) roundTrip(t *transport, req *http.Request, body []byte) (*http.Response, error) {
	ctx := req.Context()
	start := time.Now()
	deadline := start.Add(r.window)
	wait := r.first
	recovery := ""
	// One line per outage: whatever ends this ride (an answer, an error,
	// the window, the context) ends the outage it logged.
	defer r.down.Store(false)
	for {
		var wrote atomic.Bool
		resp, err := t.send(req, body, recovery, &wrote)
		why, again := r.retryable(req, resp, err, wrote.Load())
		if !again || ctx.Err() != nil {
			return resp, err
		}
		recovery = ""
		if resp != nil {
			recovery = recoveryValue(resp.Header)
		}
		left := time.Until(deadline)
		if left <= 0 {
			if err != nil {
				return nil, fmt.Errorf("%w (waited %s for %s, up to %s)", err, time.Since(start).Round(100*time.Millisecond), req.URL.Host, r.window)
			}
			return resp, nil // the home's own refusal, as it gave it
		}
		if r.logf != nil && r.down.CompareAndSwap(false, true) {
			r.logf(fmt.Sprintf("%s: %s; waiting up to %s for it to come back", req.URL.Host, why, r.window))
		}
		sleep := wait/2 + rand.N(wait/2+1)
		sleep = min(sleep, left)
		wait = min(2*wait, r.most)
		timer := time.NewTimer(sleep)
		select {
		case <-ctx.Done():
			timer.Stop()
			if resp != nil {
				resp.Body.Close()
			}
			return nil, fmt.Errorf("%w (waited %s for %s: %s)", ctx.Err(), time.Since(start).Round(100*time.Millisecond), req.URL.Host, why)
		case <-timer.C:
		}
		if resp != nil {
			resp.Body.Close()
		}
	}
}

// retryable says whether one attempt's outcome may be sent again, and why.
func (r *rideOut) retryable(req *http.Request, resp *http.Response, err error, wrote bool) (string, bool) {
	if err != nil {
		if !wrote && dialFailed(err) {
			return "cannot connect (" + err.Error() + ")", true
		}
		var ua unsignedAnswer
		if errors.As(err, &ua) && idempotent(req.Method) && downStatus(ua.status) {
			return fmt.Sprintf("the tunnel answers HTTP %d (the home is down)", ua.status), true
		}
		return "", false
	}
	if refusedBeforeDispatch(req, resp) != "" {
		return "the home is just starting (it refused the write before running it)", true
	}
	return "", false
}

// dialFailed is an error from making the connection: refused or reset
// while dialling, a dial timeout, or a temporary DNS failure, to the home
// or to the proxy in front of it. Nothing of the request was sent. A dial
// timeout matches context.DeadlineExceeded (since Go 1.23), so the request's
// own context is the caller's check (roundTrip's ctx.Err), not this one's.
func dialFailed(err error) bool {
	var dns *net.DNSError
	if errors.As(err, &dns) {
		return dns.IsTemporary || dns.IsTimeout
	}
	var op *net.OpError
	if !errors.As(err, &op) {
		return false
	}
	switch op.Op {
	case "dial":
		return true
	case "proxyconnect":
		// net/http's wrapping of a failure to reach the proxy: only its
		// dial counts (a proxy that answered the CONNECT is not down).
		return op.Err != nil && dialFailed(op.Err)
	}
	return false
}

func idempotent(method string) bool { return method == http.MethodGet || method == http.MethodHead }

// downStatus is a status a tunnel or proxy answers itself while the origin
// behind it is down: 502, 503, 504, or Cloudflare's 520 to 530.
func downStatus(code int) bool {
	switch {
	case code == http.StatusBadGateway, code == http.StatusServiceUnavailable, code == http.StatusGatewayTimeout:
		return true
	case code >= 520 && code <= 530:
		return true
	}
	return false
}
