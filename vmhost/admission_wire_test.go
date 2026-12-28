package vmhost

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// TestAdmissionWire pins the exact request bytes the client sends and its
// reading of each answer: a controller in any language is on the other end.
func TestAdmissionWire(t *testing.T) {
	exp := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	take := func(a *admission) (any, error) { return a.take(t.Context(), 2, 4096, "zm:t/r<1>") }
	renew := func(a *admission) (any, error) { return a.renew(t.Context(), "a/b c") }
	release := func(a *admission) (any, error) { return nil, a.release(t.Context(), "a/b c") }
	const (
		takeReq    = "POST /leases application/json\n" + `{"holder":"zm:t/r\u003c1\u003e","memory_mib":4096,"ttl_s":120,"vcpu":2}`
		renewReq   = "POST /leases/a%2Fb%20c/renew application/json\n" + `{"ttl_s":120}`
		releaseReq = "DELETE /leases/a%2Fb%20c \n"
		lease      = `{"lease": "L1", "expires_at": "2030-01-02T03:04:05Z"}`
	)
	granted := admissionLease{Lease: "L1", ExpiresAt: exp}
	for _, c := range []struct {
		name string
		do   func(*admission) (any, error)
		req  string
		code int
		body string
		want any    // on success
		err  string // or the error
	}{
		{"granted", take, takeReq, 201, lease, granted, ""},
		{"same holder again", take, takeReq, 200, lease, granted, ""},
		{"no room", take, takeReq, 409, `{"reason": "full", "retry_s": 30}`, nil, "no room on this host now: full (retry in 30 s)"},
		{"no room, no retry", take, takeReq, 409, `{"reason": "full"}`, nil, "no room on this host now: full"},
		{"no room, no body", take, takeReq, 409, ``, nil, "no room on this host now: the controller gave no reason"},
		{"no room, a retry that is no whole number", take, takeReq, 409, `{"retry_s": 1.5, "reason": "full"}`, nil, "no room on this host now: full"},
		{"refused request", take, takeReq, 400, `{"reason": "bad"}`, nil, "admission controller: POST /leases answered 400"},
		{"granted without an expiry", take, takeReq, 201, `{"lease": "L1"}`, nil, "admission controller: POST /leases answered no lease or expires_at"},
		{"renewed", renew, renewReq, 200, `{"expires_at": "2030-01-02T03:04:05Z"}`, exp, ""},
		{"renew: unknown", renew, renewReq, 404, `{"reason": "x"}`, nil, errLeaseGone.Error()},
		{"renew: wanted back", renew, renewReq, 410, ``, nil, errLeaseGone.Error()},
		{"renew: created is no renewal", renew, renewReq, 201, `{"expires_at": "2030-01-02T03:04:05Z"}`, nil, "admission controller: renew answered 201"},
		{"released", release, releaseReq, 204, ``, nil, ""},
		{"released with 200", release, releaseReq, 200, ``, nil, ""},
		{"release: gone already", release, releaseReq, 404, ``, nil, ""},
		{"release: 410", release, releaseReq, 410, ``, nil, ""},
		{"release: failed", release, releaseReq, 500, ``, nil, "admission controller: DELETE answered 500"},
	} {
		t.Run(c.name, func(t *testing.T) {
			var got string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				got = r.Method + " " + r.URL.EscapedPath() + " " + r.Header.Get("Content-Type") + "\n" + string(b)
				w.WriteHeader(c.code)
				_, _ = io.WriteString(w, c.body)
			}))
			defer srv.Close()
			a, err := newAdmission(config{AdmissionURL: srv.URL, AdmissionTTL: 120})
			if err != nil {
				t.Fatal(err)
			}
			v, err := c.do(a)
			if got != c.req {
				t.Errorf("sent\n%s\nwant\n%s", got, c.req)
			}
			if c.err != "" {
				if err == nil || err.Error() != c.err {
					t.Fatalf("error %v, want %s", err, c.err)
				}
				var nr noRoom
				if errors.As(err, &nr) != (c.code == http.StatusConflict) {
					t.Errorf("no-room error for %d: %#v", c.code, err)
				}
				return
			}
			if err != nil || v != c.want {
				t.Fatalf("answer %v %v, want %v", v, err, c.want)
			}
		})
	}
}
