package runtarget_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
)

// tunnel stands in front of a daemon as Cloudflare does: a request whose
// answer has not begun within limit is cut off with its own 524 page. The
// daemon may still be working.
type tunnel struct {
	h     http.Handler
	limit time.Duration
}

func (u tunnel) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithCancel(r.Context())
	rec, done := httptest.NewRecorder(), make(chan struct{})
	go func() { defer close(done); u.h.ServeHTTP(rec, r.WithContext(ctx)) }()
	select {
	case <-done:
		cancel()
		for k, v := range rec.Header() {
			w.Header()[k] = v
		}
		w.WriteHeader(rec.Code)
		_, _ = w.Write(rec.Body.Bytes())
	case <-time.After(u.limit):
		cancel()
		w.Header().Set(api.HeaderProtocol, api.WireProtocol) // the member's own daemon relays the page
		w.WriteHeader(524)
		_, _ = w.Write([]byte("error code: 524"))
	}
}

// counting is a driver script that counts every acquire it is sent in
// DIR/calls, its request_id in DIR/ids. Files in DIR steer it: slow (seconds before it answers), lose
// (it makes the box and answers garbage), full (its retry_s, 30), blank and nolist (its list),
// amnesia (a cancel stands though the box was made).
const counting = `*'"verb":"acquire"'*) slow=$(cat DIR/slow 2>/dev/null) # before the call shows: a test may then change it for the next
  echo acquire >>DIR/calls
  printf '%s\n' "$in" | sed 's/.*"request_id":"[0-9a-f]*-\([^"]*\)".*/\1/' >>DIR/ids
  sleep "${slow:-0}"
  if [ -e DIR/full ]; then retry=$(cat DIR/full); echo '{"ok":false,"error":{"code":"unavailable","message":"no room","data":{"reason":"no_room","why":"every slot is in use","retry_s":'"${retry:-30}"'}}}'; exit 0; fi
  if [ -e DIR/lose ]; then printf %s "$in" | REF >/dev/null; echo garbage; exit 1; fi
  printf %s "$in" | exec REF ;;
*'"verb":"list"'*) if [ -e DIR/nolist ]; then echo garbage; exit 1; fi
  if [ -e DIR/blank ]; then echo '{"ok":true,"result":{"handles":[]}}'; exit 0; fi; printf %s "$in" | exec REF ;;
*'"verb":"cancel"'*) if [ -e DIR/amnesia ]; then echo '{"ok":true,"result":{"cancelled":true,"state":"cancelled"}}'; exit 0; fi; printf %s "$in" | exec REF ;;`

func (r *cancelRig) set(target, name, v string) {
	r.t.Helper()
	if err := os.WriteFile(filepath.Join(r.fix, target, name), []byte(v), 0o600); err != nil {
		r.t.Fatal(err)
	}
}

func (r *cancelRig) creates(target string) int {
	b, _ := os.ReadFile(filepath.Join(r.fix, target, "calls"))
	return strings.Count(string(b), "acquire")
}

// through is member as's client behind a tunnel of limit.
func (r *cancelRig) through(as string, limit time.Duration) *client.Client {
	m := r.member(as)
	c := client.WithHandler(tunnel{r.handler(), limit})
	c.Token, c.Project, c.ProjectFrom = m.Token, m.Project, m.ProjectFrom
	return c
}

// TestPlainAcquireBehindTunnel is what the plain acquire does today, before
// and after the detached one: a start past the tunnel's limit is a 524, and
// reading the request afterwards does not settle it in every case.
func TestPlainAcquireBehindTunnel(t *testing.T) {
	req := computeapi.AcquireRunTargetRequest{RequestID: "k", TTLS: 600}
	setup := func(t *testing.T) (*cancelRig, *client.Client, func() (computeapi.RunTargetAcquireProgress, error)) {
		r := newCancelRig(t, map[string]rigDriver{"a": {wrap: counting}})
		r.svc.SetAcquireLimit(20 * time.Second)
		c := r.through("ana", 2*time.Second)
		return r, c, func() (computeapi.RunTargetAcquireProgress, error) {
			return computeclient.RunTargetAcquireProgress(r.ctx, c, "a", "k", "")
		}
	}
	lost := func(t *testing.T, c *client.Client) {
		t.Helper()
		_, err := computeclient.AcquireRunTarget(context.Background(), c, "a", req)
		if err == nil || !strings.Contains(err.Error(), "524") {
			t.Fatalf("want a 524: %v", err)
		}
	}
	t.Run("slow grant", func(t *testing.T) { // settled by reading: the narrower mechanism is enough here
		r, c, read := setup(t)
		r.set("a", "slow", "3")
		lost(t, c)
		time.Sleep(4 * time.Second)
		p, err := read()
		if err != nil || p.State != "ready" || p.Handle == "" || r.creates("a") != 1 {
			t.Errorf("%+v %v, %d creates", p, err, r.creates("a"))
		}
	})
	t.Run("full machine", func(t *testing.T) { // its refusal is gone: read as never asked
		r, c, read := setup(t)
		r.set("a", "slow", "3")
		r.set("a", "full", "")
		lost(t, c)
		time.Sleep(4 * time.Second)
		if p, err := read(); !api.IsCode(err, api.CodeNotFound) {
			t.Errorf("%+v %v", p, err)
		}
	})
	t.Run("false ready", func(t *testing.T) { // made, its answer lost, never checked: read as ready
		r, c, read := setup(t)
		r.set("a", "lose", "")
		if _, err := computeclient.AcquireRunTarget(r.ctx, c, "a", req); err == nil {
			t.Fatal("want its answer lost")
		}
		if p, err := read(); err != nil || p.State != "ready" {
			t.Errorf("%+v %v", p, err)
		}
	})
	t.Run("driver timeout", func(t *testing.T) { // one request, two driver acquires
		r, c, _ := setup(t)
		r.svc.SetAcquireLimit(time.Second)
		r.set("a", "slow", "3")
		r.set("a", "blank", "")
		lost(t, c)
		time.Sleep(2 * time.Second)
		if r.creates("a") != 2 {
			t.Errorf("%d creates", r.creates("a"))
		}
	})
	t.Run("no such route", func(t *testing.T) {
		r, _, _ := setup(t)
		err := r.member("ana").Do(r.ctx, http.MethodPost, "/v0/run_targets/a/nosuch", req, nil)
		t.Logf("%v %#v", err, err)
		if !api.IsCode(err, api.CodeNotFound) && !api.IsCode(err, api.CodeNotImplemented) || r.creates("a") != 0 {
			t.Errorf("%v, %d creates", err, r.creates("a"))
		}
	})
}
