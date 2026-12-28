package admitd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/netip"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/sengirunners/potluck/admissionapi"
	"github.com/sengirunners/potluck/kit/api/textclean"
)

// StatementPath is where a tenant states what it holds and needs (PUT), and
// StatusPath where a Status is read (GET).
const (
	StatementPath = "/statement"
	StatusPath    = "/status"
)

// Handler serves package admissionapi's contract, StatementPath and
// StatusPath. Every answer of theirs but 204 is JSON, every refusal an
// admissionapi.Refusal. Besides the contract's statuses: 400 for a request
// that can never be granted, 401 for a token that is not the one the path
// takes, 403 for a call from a web page or by another host name, 413 for a
// body over maxBody, 503 while the controller stops.
//
// The tenants' door is on this server and not on a Unix socket of its own.
// A socket would tell tenants apart by the user they run as, and on a host
// whose services all run as root that is one user for all of them; and a
// tenant may run in a container or VM that no socket path reaches. The token
// names the tenant, so a request cannot state for another: it has nowhere to
// say so.
func (c *Controller) Handler() http.Handler {
	mux := http.NewServeMux()
	lease := func(do func(r *http.Request) (int, any)) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if ts := c.tokens(); ts.guardLeases() {
				if t, ok := ts.who(r.Header.Get("Authorization")); !ok || t.tenant != "" {
					unauthorized(w)
					return
				}
			} else if !hostIsLocal(r.Host) {
				reply(w, http.StatusForbidden, admissionapi.Refusal{Reason: "without a lease token this controller is reached by an IP address or localhost only"})
				return
			}
			code, v := do(r)
			reply(w, code, v)
		}
	}
	mux.HandleFunc("POST "+admissionapi.LeasesPath, lease(func(r *http.Request) (int, any) {
		var req admissionapi.LeaseRequest
		b, a := body(r)
		if a = parse(b, a, &req); a.Status != 0 {
			return a.reply(nil)
		}
		a = c.Grant(req)
		return a.reply(admissionapi.Grant{Lease: a.Lease, ExpiresAt: a.ExpiresAt})
	}))
	mux.HandleFunc("POST "+admissionapi.LeasesPath+"/{lease}/renew", lease(func(r *http.Request) (int, any) {
		var req admissionapi.RenewRequest
		b, a := body(r)
		if len(b) == 0 && a.Status == 0 {
			b = []byte("{}") // the TTL it has
		}
		if a = parse(b, a, &req); a.Status != 0 {
			return a.reply(nil)
		}
		a = c.Renew(r.PathValue("lease"), req)
		return a.reply(admissionapi.Renewal{ExpiresAt: a.ExpiresAt})
	}))
	mux.HandleFunc("DELETE "+admissionapi.LeasesPath+"/{lease}", lease(func(r *http.Request) (int, any) {
		return c.Release(r.PathValue("lease")).reply(nil)
	}))
	mux.HandleFunc("GET "+StatusPath, lease(func(*http.Request) (int, any) { return http.StatusOK, c.Status() }))
	mux.HandleFunc("PUT "+StatementPath, func(w http.ResponseWriter, r *http.Request) {
		t, ok := c.tokens().who(r.Header.Get("Authorization"))
		if !ok || t.tenant == "" {
			unauthorized(w)
			return
		}
		b, a := body(r)
		s, err := parseStatement(b)
		if a.Status == 0 && err != nil {
			a = refused(http.StatusBadRequest, "%v", err)
		}
		if a.Status != 0 {
			code, v := a.reply(nil)
			reply(w, code, v)
			return
		}
		reply(w, http.StatusOK, c.State(t.tenant, s))
	})
	// Without a token a web page open on this host could ask for leases.
	return http.NewCrossOriginProtection().Handler(mux)
}

// hostIsLocal is whether a Host header is an IP address or localhost. A web
// site can point its own name at this host, and its page then counts as of the
// same origin.
func hostIsLocal(host string) bool {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	_, err := netip.ParseAddr(strings.Trim(host, "[]"))
	return err == nil || strings.EqualFold(host, "localhost")
}

const maxBody = 16 << 10

func (c *Controller) tokens() tokens {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.files.tokens
}

// guardLeases is whether the lease calls need their token.
func (ts tokens) guardLeases() bool {
	for _, t := range ts {
		if t.tenant == "" {
			return true
		}
	}
	return false
}

// reply is an Answer on the wire: granted when it is one.
func (a Answer) reply(granted any) (int, any) {
	if a.Reason != "" {
		return a.Status, admissionapi.Refusal{Reason: a.Reason, RetryS: a.RetryS}
	}
	return a.Status, granted
}

func reply(w http.ResponseWriter, code int, v any) {
	if code == http.StatusNoContent {
		w.WriteHeader(code)
		return
	}
	b, err := json.Marshal(v)
	if err != nil {
		code, b = http.StatusInternalServerError, []byte(`{"reason": "the answer does not encode"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = w.Write(append(b, '\n'))
}

func unauthorized(w http.ResponseWriter) {
	w.Header().Set("WWW-Authenticate", "Bearer")
	reply(w, http.StatusUnauthorized, admissionapi.Refusal{Reason: "a valid bearer token is required"})
}

// body reads a request's body, or answers why not.
func body(r *http.Request) ([]byte, Answer) {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxBody+1))
	switch {
	case err != nil:
		return nil, refused(http.StatusBadRequest, "the body did not arrive whole")
	case len(b) > maxBody:
		return nil, refused(http.StatusRequestEntityTooLarge, "the body is over %d bytes", maxBody)
	}
	return b, Answer{}
}

// parse reads the body's JSON into v, unless a refuses it already. A key it
// does not know is ignored: the holder may be newer.
func parse(b []byte, a Answer, v any) Answer {
	if a.Status != 0 {
		return a
	}
	if err := json.Unmarshal(b, v); err != nil {
		return refused(http.StatusBadRequest, "the body is not the JSON object this path takes: %v", err)
	}
	return a
}

// maxPause is the longest reason of a pause, in bytes.
const maxPause = 200

// parseStatement reads a tenant's Statement. Every key but pause is required
// and no other is taken: one misspelt would read as 0, and grants would go
// ahead on it.
func parseStatement(b []byte) (Statement, error) {
	type amount struct {
		MemoryMiB *int `json:"memory_mib"`
		VCPU      *int `json:"vcpu"`
	}
	var in struct {
		Held    amount  `json:"held"`
		Need    amount  `json:"need"`
		Spare   amount  `json:"spare"`
		Room    amount  `json:"room"`
		GrowMiB *int    `json:"grow_mib"`
		Pause   *string `json:"pause"`
	}
	if err := strict(b, &in); err != nil {
		return Statement{}, fmt.Errorf("the body is no statement: %w", err)
	}
	var errs []error
	value := func(key string, v *int) int {
		switch {
		case v == nil:
			errs = append(errs, fmt.Errorf("%s is required", key))
			return 0
		case *v < 0 || *v > maxCount:
			errs = append(errs, fmt.Errorf("%s must be 0 to %d", key, maxCount))
		}
		return *v
	}
	both := func(key string, a amount) Amount {
		return Amount{MemoryMiB: value(key+".memory_mib", a.MemoryMiB), VCPU: value(key+".vcpu", a.VCPU)}
	}
	s := Statement{Held: both("held", in.Held), Need: both("need", in.Need), Spare: both("spare", in.Spare),
		Room: both("room", in.Room), GrowMiB: value("grow_mib", in.GrowMiB)}
	if p := in.Pause; p != nil {
		// Without what cannot be seen, so that no pause looks like none.
		if s.Pause = textclean.Clean(*p); textclean.Blank(s.Pause) || len(s.Pause) > maxPause || strings.ContainsFunc(s.Pause, unicode.IsControl) {
			errs = append(errs, fmt.Errorf("pause must be the reason on one line, at most %d bytes; leave it out for none", maxPause))
		}
	}
	return s, errors.Join(errs...)
}

// strict reads exactly one JSON value into v, with no key v does not have.
func strict(b []byte, v any) error {
	d := json.NewDecoder(bytes.NewReader(b))
	d.DisallowUnknownFields()
	if err := d.Decode(v); err != nil {
		return err
	}
	if _, err := d.Token(); err != io.EOF {
		return errors.New("more than one JSON value")
	}
	return nil
}

// The server's limits. A client waits 5 to 15 s for an answer, and no answer
// waits for anything but a write of the lease file.
const (
	requestWait = 10 * time.Second
	idleWait    = 2 * time.Minute
	stopWait    = 5 * time.Second
)

// Serve answers on l and looks at the host every readings.look_every_s until
// ctx ends, then stops: no request is cut off, and the leases stay in the
// lease file for the next controller. A value on reload reads the config
// again at once; a config that changed is noticed without one. It closes l
// and c.
func (c *Controller) Serve(ctx context.Context, l net.Listener, reload <-chan os.Signal) error {
	srv := &http.Server{Handler: c.Handler(), ReadHeaderTimeout: requestWait, ReadTimeout: requestWait, WriteTimeout: requestWait,
		IdleTimeout: idleWait, MaxHeaderBytes: maxBody, ErrorLog: log.New(logWriter(c.opts.Logf), "", 0)}
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	failed := make(chan error, 1)
	go func() {
		failed <- srv.Serve(l)
		stop()
	}()
	c.look(ctx, reload)

	wait, cancel := context.WithTimeout(context.Background(), stopWait)
	defer cancel()
	if srv.Shutdown(wait) != nil {
		srv.Close()
	}
	c.Close()
	if err := <-failed; !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// look takes looks until ctx ends. One under way then is left to end by
// itself: Close makes it change nothing.
func (c *Controller) look(ctx context.Context, reload <-chan os.Signal) {
	failing := ""
	for {
		done := make(chan error, 1)
		go func() {
			c.Poll()
			done <- c.Tick()
		}()
		select {
		case <-ctx.Done():
			return
		case err := <-done:
			now := ""
			if err != nil {
				now = err.Error()
			}
			if now != failing && now != "" {
				c.opts.Logf("no new leases, the lease file does not save: %v", err)
			}
			failing = now
		}
		select {
		case <-ctx.Done():
			return
		case <-reload:
			_ = c.Reload() // logged, and in Status
		case <-time.After(c.lookEvery()):
		}
	}
}

func (c *Controller) lookEvery() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.core.Config.LookEvery
}

type logWriter func(format string, args ...any)

func (w logWriter) Write(b []byte) (int, error) {
	w("%s", bytes.TrimSpace(b))
	return len(b), nil
}
