package tunnel

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sengirunners/potluck/kit/core"
)

// rideHome is a door in front of echo, served on addr only once up is
// called (until then a dial is refused); down stops it again.
type rideHome struct {
	s    *Service
	fp   string
	addr string
	h    http.Handler // what answers once up (the door, by default)
	mu   sync.Mutex
	srv  *http.Server
}

func newRideHome(t *testing.T) *rideHome {
	t.Helper()
	s := newService(t)
	fp, err := s.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	var seen atomic.Pointer[core.Remote]
	r := &rideHome{s: s, fp: fp, addr: addr, h: s.Handler(echo(&seen))}
	t.Cleanup(r.down)
	return r
}

func (r *rideHome) url() string { return "http://" + r.addr }

func (r *rideHome) up(t *testing.T) {
	l, err := net.Listen("tcp", r.addr)
	if err != nil {
		t.Error(err)
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.srv = &http.Server{Handler: r.h}
	go r.srv.Serve(l)
}

func (r *rideHome) down() {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.srv != nil {
		r.srv.Close()
		r.srv = nil
	}
}

// rider is a member's transport that rides out outages of window, with
// short waits so the tests run fast; lines collects what it logs.
func rider(t *testing.T, fp string, window time.Duration) (*http.Client, *[]string) {
	t.Helper()
	m := newService(t)
	tr := m.Transport(fp, time.Second, nil).(*transport)
	var mu sync.Mutex
	lines := new([]string)
	tr.ride = newRideOut(window, func(l string) { mu.Lock(); *lines = append(*lines, l); mu.Unlock() })
	tr.ride.first, tr.ride.most = 20*time.Millisecond, 100*time.Millisecond
	return &http.Client{Transport: tr}, lines
}

func send(c *http.Client, ctx context.Context, method, u, body string) (*http.Response, string, error) {
	req, _ := http.NewRequestWithContext(ctx, method, u, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer zm_tok")
	resp, err := c.Do(req)
	if err != nil {
		return nil, "", err
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b), nil
}

// A write sent while the home is down (its dial refused) goes out once it
// is back, within the window, body and all, logging one line.
func TestRideOutRefusedDialThenUp(t *testing.T) {
	h := newRideHome(t)
	c, lines := rider(t, h.fp, 5*time.Second)
	time.AfterFunc(300*time.Millisecond, func() { h.up(t) })
	resp, body, err := send(c, context.Background(), "POST", h.url()+"/v0/work/x/comment", "hello")
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 201 || !strings.Contains(body, `"body":"hello"`) {
		t.Fatalf("answer %d %s", resp.StatusCode, body)
	}
	if len(*lines) != 1 || !strings.Contains((*lines)[0], "waiting up to 5s") {
		t.Fatalf("logged %q, want one line naming the wait", *lines)
	}
	// The outage is over: the next one logs again.
	h.down()
	time.AfterFunc(200*time.Millisecond, func() { h.up(t) })
	if _, _, err := send(c, context.Background(), "GET", h.url()+"/v0/x", ""); err != nil {
		t.Fatal(err)
	}
	if len(*lines) != 2 {
		t.Fatalf("logged %q, want a line for each outage", *lines)
	}
}

// A home that does not come back within the window: the last error, naming
// the wait.
func TestRideOutWindowExhausted(t *testing.T) {
	h := newRideHome(t)
	c, lines := rider(t, h.fp, 400*time.Millisecond)
	start := time.Now()
	_, _, err := send(c, context.Background(), "GET", h.url()+"/v0/x", "")
	took := time.Since(start)
	var op *net.OpError
	if err == nil || !errors.As(err, &op) || op.Op != "dial" || !strings.Contains(err.Error(), "up to 400ms") || !strings.Contains(err.Error(), "waited") {
		t.Fatalf("error %v, want the dial error naming the wait", err)
	}
	if took < 400*time.Millisecond || took > 3*time.Second {
		t.Fatalf("gave up after %s, want just past the 400ms window", took)
	}
	if len(*lines) != 1 {
		t.Fatalf("logged %q, want one line", *lines)
	}
}

// What a tunnel answers itself while the home is down: a read is sent
// again; a write that was sent is not, as it may have run.
func TestRideOutUnsignedAnswers(t *testing.T) {
	for _, tc := range []struct {
		method string
		status int
		want   int32 // attempts
	}{
		{"GET", 503, 3}, {"GET", 502, 3}, {"GET", 504, 3}, {"GET", 530, 3}, {"GET", 522, 3},
		{"POST", 502, 1}, {"POST", 503, 1}, {"PUT", 530, 1}, {"DELETE", 504, 1},
		{"GET", 500, 1}, {"GET", 200, 1}, // never retried: and an unsigned 200 is still refused
	} {
		t.Run(tc.method+" "+http.StatusText(tc.status), func(t *testing.T) {
			h := newRideHome(t)
			door := h.h
			var attempts atomic.Int32
			h.h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if attempts.Add(1) < 3 || tc.want == 1 {
					w.WriteHeader(tc.status)
					return
				}
				door.ServeHTTP(w, r)
			})
			h.up(t)
			c, _ := rider(t, h.fp, 5*time.Second)
			resp, _, err := send(c, context.Background(), tc.method, h.url()+"/v0/x", "")
			if got := attempts.Load(); got != tc.want {
				t.Fatalf("%d attempts, want %d (error %v)", got, tc.want, err)
			}
			if tc.want == 1 {
				if !errors.Is(err, ErrUnsigned) {
					t.Fatalf("error %v, want ErrUnsigned", err)
				}
				return
			}
			if err != nil || resp.StatusCode != 201 {
				t.Fatalf("answer %v %v", resp, err)
			}
		})
	}
}

// The door's signed refusal of a write before dispatch is answered with
// its challenge each time it is given within the window, not only once.
func TestRideOutRepeatsSignedRefusal(t *testing.T) {
	h := newRideHome(t)
	door := h.h
	challenge, err := h.s.recoveryChallenge()
	if err != nil {
		t.Fatal(err)
	}
	var attempts atomic.Int32
	var echoed atomic.Int32
	h.h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := attempts.Add(1)
		if n > 1 && get(r.Header, HeaderRecovery) == challenge {
			echoed.Add(1)
		}
		if n < 4 {
			signedRecoveryReply(t, h.s, r, w, http.Header{HeaderRecovery: {challenge}})
			return
		}
		door.ServeHTTP(w, r)
	})
	h.up(t)
	c, _ := rider(t, h.fp, 5*time.Second)
	resp, body, err := send(c, context.Background(), "POST", h.url()+"/v0/work/x/comment", "hello")
	if err != nil || resp.StatusCode != 201 || !strings.Contains(body, "hello") {
		t.Fatalf("answer %v %s %v", resp, body, err)
	}
	if attempts.Load() != 4 || echoed.Load() != 3 {
		t.Fatalf("%d attempts, %d with the challenge; want 4 and 3", attempts.Load(), echoed.Load())
	}

	// Past the window the refusal comes back as the home gave it.
	attempts.Store(-1000)
	c, _ = rider(t, h.fp, 150*time.Millisecond)
	resp, _, err = send(c, context.Background(), "POST", h.url()+"/v0/work/x/comment", "hello")
	if err != nil || resp.StatusCode != 503 {
		t.Fatalf("past the window: %v %v, want the signed 503", resp, err)
	}
}

// The request's context bounds the wait.
func TestRideOutStopsOnContext(t *testing.T) {
	h := newRideHome(t)
	c, _ := rider(t, h.fp, time.Minute)
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, _, err := send(c, ctx, "GET", h.url()+"/v0/x", "")
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("error %v, want the context's", err)
	}
	if took := time.Since(start); took > 2*time.Second {
		t.Fatalf("stopped after %s", took)
	}
}

// A client without it (a member's, a person's) fails at once, as before.
func TestNoRideOutFailsFast(t *testing.T) {
	h := newRideHome(t)
	_, c := member(t, h.fp)
	start := time.Now()
	if _, _, err := send(c, context.Background(), "GET", h.url()+"/v0/x", ""); err == nil {
		t.Fatal("a refused dial succeeded")
	}
	var attempts atomic.Int32
	h.h = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.WriteHeader(503)
	})
	h.up(t)
	if _, _, err := send(c, context.Background(), "GET", h.url()+"/v0/x", ""); !errors.Is(err, ErrUnsigned) || attempts.Load() != 1 {
		t.Fatalf("unsigned 503: %v after %d attempts, want ErrUnsigned after 1", err, attempts.Load())
	}
	if took := time.Since(start); took > time.Second {
		t.Fatalf("took %s", took)
	}
}

// flakyDial fails the first n dials of tr with fail, then dials for real.
func flakyDial(tr *transport, n int32, fail func(ctx context.Context, network, addr string) (net.Conn, error)) *atomic.Int32 {
	var dials atomic.Int32
	real := tr.base.DialContext
	tr.base.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if dials.Add(1) <= n {
			return fail(ctx, network, addr)
		}
		return real(ctx, network, addr)
	}
	return &dials
}

// A dial that times out (an i/o timeout, which matches
// context.DeadlineExceeded) is ridden out like a refused one.
func TestRideOutDialTimeout(t *testing.T) {
	h := newRideHome(t)
	h.up(t)
	c, _ := rider(t, h.fp, 5*time.Second)
	dials := flakyDial(c.Transport.(*transport), 2, func(ctx context.Context, network, addr string) (net.Conn, error) {
		return (&net.Dialer{Timeout: time.Nanosecond}).DialContext(ctx, network, addr)
	})
	resp, _, err := send(c, context.Background(), "POST", h.url()+"/v0/work/x/comment", "hello")
	if err != nil || resp.StatusCode != 201 {
		t.Fatalf("answer %v %v after %d dials", resp, err, dials.Load())
	}
	if dials.Load() != 3 {
		t.Fatalf("%d dials, want 3", dials.Load())
	}
}

// An outage that ends in an error ends too: the next one logs its line.
func TestRideOutLogsEachOutageEvenAfterAFailure(t *testing.T) {
	h := newRideHome(t)
	c, lines := rider(t, h.fp, 100*time.Millisecond)
	for i := 1; i <= 2; i++ {
		if _, _, err := send(c, context.Background(), "GET", h.url()+"/v0/x", ""); err == nil {
			t.Fatal("reached a stopped home")
		}
		if len(*lines) != i {
			t.Fatalf("after outage %d logged %q", i, *lines)
		}
	}
}

// A refused dial to the proxy in front of the home is ridden out too.
func TestRideOutProxyDialRefused(t *testing.T) {
	h := newRideHome(t)
	h.up(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy, _ := url.Parse("http://" + l.Addr().String())
	l.Close() // nothing listens: the proxy's dial is refused
	c, _ := rider(t, h.fp, 5*time.Second)
	tr := c.Transport.(*transport)
	var asked atomic.Int32
	tr.base.Proxy = func(*http.Request) (*url.URL, error) {
		if asked.Add(1) <= 2 {
			return proxy, nil
		}
		return nil, nil // the proxy is back (here: none)
	}
	resp, _, err := send(c, context.Background(), "GET", h.url()+"/v0/x", "")
	if err != nil || resp.StatusCode != 201 {
		t.Fatalf("answer %v %v", resp, err)
	}
	if asked.Load() != 3 {
		t.Fatalf("%d attempts, want 3", asked.Load())
	}
	// What the transport says of that proxy is a dial failure, nothing sent.
	if !dialFailed(&net.OpError{Op: "proxyconnect", Err: &net.OpError{Op: "dial", Err: errors.New("connection refused")}}) ||
		dialFailed(&net.OpError{Op: "proxyconnect", Err: errors.New("proxy refused CONNECT")}) {
		t.Fatal("proxyconnect classification")
	}
}
