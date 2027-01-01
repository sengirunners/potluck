package cli

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
)

// detachedDaemon is prepDaemon with the detached route: the nth POST is
// answered the nth of answers (an error), and one past them a 524 with no
// JSON, as a tunnel's. Each read is the next of reads, about the attempt of
// the last POST, or about an earlier one when stale.
type detachedDaemon struct {
	prepDaemon
	answers  []error
	attempts []string
	reads    []computeapi.RunTargetAcquireProgress
	stale    bool
}

func (d *detachedDaemon) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set(api.HeaderProtocol, api.WireProtocol)
	switch {
	case strings.HasSuffix(r.URL.Path, "/acquires"):
		var req struct{ Attempt string }
		_ = json.NewDecoder(r.Body).Decode(&req)
		d.attempts = append(d.attempts, req.Attempt)
		if n := len(d.attempts); n <= len(d.answers) {
			api.WriteError(w, d.answers[n-1])
			return
		}
		w.WriteHeader(524)
		_, _ = io.WriteString(w, "error code: 524")
	case strings.Contains(r.URL.Path, "/acquires/"):
		p := d.reads[0]
		if len(d.reads) > 1 {
			d.reads = d.reads[1:]
		}
		b, _ := json.Marshal(p)
		m := map[string]any{}
		_ = json.Unmarshal(b, &m)
		if m["attempt"] = d.attempts[len(d.attempts)-1]; d.stale {
			m["attempt"] = "earlier"
		}
		api.WriteJSON(w, 200, m)
	default:
		d.prepDaemon.ServeHTTP(w, r)
	}
}

func queuedOn(on string) error {
	return api.Errorf(api.CodeUnavailable, "still queued").WithData(computeapi.AcquireRefused{Reason: computeapi.AcquireNotRecorded, On: on})
}

// sandbox create --detached: a full machine and its queue are waited for, each
// ask a new attempt; a 524 is read and not asked again; what stays unknown,
// or is answered only for an earlier attempt, offers no retry.
func TestSandboxCreateDetached(t *testing.T) {
	fakeRoomClock(t)
	h := computeapi.RunTargetHandle{Handle: "box:small/h1", State: "ready"}
	ans := func(outcome string) computeapi.RunTargetAcquireProgress {
		return computeapi.RunTargetAcquireProgress{RequestID: "cli-1", Target: "small", Outcome: outcome}
	}
	ready := ans("ready")
	ready.Handle, ready.Result = h.Handle, &h
	refused := ans("refused")
	refused.Refusal = noRoomOn("small")
	create := func(ctx context.Context, d *detachedDaemon, wait time.Duration) (computeapi.RunTargetHandle, error) {
		d.onlySmall = true
		a := &app{host: Host{Prefix: "zm", Stdout: io.Discard, Stderr: io.Discard}}
		c := client.WithHandler(d)
		c.Project, c.ProjectFrom = "pool", "flag"
		got, _, err := a.sandboxCreate(ctx, c, computeclient.BoxWant{Detached: true},
			computeapi.AcquireRunTargetRequest{RequestID: "cli-1"}, pushFlags{}, roomWait(wait, io.Discard, "zm"))
		return got, err
	}
	ctx := context.Background()
	d := &detachedDaemon{answers: []error{noRoomOn("small"), queuedOn("small")}, reads: []computeapi.RunTargetAcquireProgress{ans("pending"), ready}}
	got, err := create(ctx, d, 90*time.Minute)
	if err != nil || got.Handle != h.Handle || len(d.attempts) != 3 || d.attempts[0] == d.attempts[1] || d.attempts[1] == d.attempts[2] || len(d.seen()) > 0 {
		t.Errorf("%+v %v, attempts %q, asked %q", got, err, d.attempts, d.seen())
	}
	// --wait 0: one ask, and its answer.
	for _, no := range []error{noRoomOn("small"), queuedOn("small")} {
		d = &detachedDaemon{answers: []error{no}}
		if _, err = create(ctx, d, 0); err == nil || len(d.attempts) != 1 || strings.Contains(err.Error(), "may exist") {
			t.Errorf("--wait 0: %v, %d posts", err, len(d.attempts))
		}
	}
	unresolved := func(what string, err error) {
		t.Helper()
		if err == nil || computeclient.MadeNothing(err) || len(d.attempts) != 1 || len(d.seen()) > 0 || strings.Contains(err.Error(), "--request-id") ||
			!strings.Contains(err.Error(), "zm sandbox request cli-1 --on small --attempt "+d.attempts[0]+" -P pool") {
			t.Errorf("%s: %v, %d posts, asked %q", what, err, len(d.attempts), d.seen())
		}
	}
	d = &detachedDaemon{reads: []computeapi.RunTargetAcquireProgress{ans("unknown")}}
	_, err = create(ctx, d, 90*time.Minute)
	unresolved("unknown", err)
	short, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	d = &detachedDaemon{reads: []computeapi.RunTargetAcquireProgress{refused}, stale: true}
	_, err = create(short, d, 90*time.Minute)
	unresolved("an earlier attempt's refusal", err)
}
