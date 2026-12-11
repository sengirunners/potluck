package e2bgateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
)

var keyHdr = map[string]string{"X-API-Key": testKey}

// testNap is the --pause-nap of a harness that pauses.
const testNap = 60 * time.Second

// pausing is a harness whose gateway runs with --pause-nap.
func pausing(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.pauses(t)
	return h
}

// pauses starts the harness's gateway again, with --pause-nap.
func (h *harness) pauses(t *testing.T) {
	t.Helper()
	h.g.cfg.Pause, h.g.cfg.NapS = true, int(testNap/time.Second)
	h.restart(t)
}

// testClock is a gateway's clock a test moves: the real one, and what forward
// and set have put it ahead by.
type testClock struct{ ahead atomic.Int64 }

func (c *testClock) now() time.Time             { return time.Now().Add(time.Duration(c.ahead.Load())) }
func (c *testClock) forward(d time.Duration)    { c.ahead.Add(int64(d)) }
func (c *testClock) set(t time.Time)            { c.ahead.Store(int64(time.Until(t))) }
func (c *testClock) on(h *harness) *testClock   { h.g.now = c.now; return c }
func (h *harness) clock() *testClock            { return new(testClock).on(h) }
func (h *harness) sweep(check bool)             { h.g.sweep(context.Background(), check)() }
func (h *harness) record(id string) lifeRecord  { r, _ := h.g.life.get(id); return r }
func (h *harness) statePath(name string) string { return filepath.Join(h.g.cfg.StateDir, name) }

// between fails unless lo <= got <= hi.
func between(t *testing.T, what string, got, lo, hi time.Time) {
	t.Helper()
	if got.Before(lo) || got.After(hi) {
		t.Fatalf("%s is %s, want %s to %s", what, stamp(got), stamp(lo), stamp(hi))
	}
}

// detailOf is GET /sandboxes/{id} as key testKey: its status and body.
func (h *harness) detailOf(t *testing.T, id string) (int, map[string]any) {
	t.Helper()
	w := h.do(t, "GET", "/sandboxes/"+id, "", keyHdr, nil)
	var d map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &d)
	return w.Code, d
}

// state is a sandbox's state, or its GET's status when it has none.
func (h *harness) state(t *testing.T, id string) string {
	t.Helper()
	code, d := h.detailOf(t, id)
	if code != 200 {
		return fmt.Sprint(code)
	}
	st, _ := d["state"].(string)
	return st
}

// expires is a sandbox's expiresAt, the zero time when it has none.
func (h *harness) expires(t *testing.T, id string) time.Time {
	t.Helper()
	_, d := h.detailOf(t, id)
	s, _ := d["expiresAt"].(string)
	at, _ := parseAt(s)
	return at
}

// post sends one control-plane POST as key testKey.
func (h *harness) post(t *testing.T, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	return h.do(t, "POST", path, "", keyHdr, []byte(body))
}

// box is the daemon's word on a sandbox's box; a box the daemon does not
// know is in state "gone". A sandbox the gateway has forgotten is one box was
// asked about before.
func (h *harness) box(t *testing.T, id string) computeapi.RunTargetHandle {
	t.Helper()
	handle := h.record(id).Handle
	if handle == "" {
		h.g.mu.Lock()
		if s := h.g.sandboxes[id]; s != nil {
			handle = s.handle
		}
		h.g.mu.Unlock()
	}
	if v, ok := h.handles.Load(id); ok && handle == "" {
		handle = v.(string)
	}
	target, hid, err := computeclient.SplitBoxHandle(handle)
	if err != nil {
		t.Fatalf("sandbox %s: %v", id, err)
	}
	h.handles.Store(id, handle)
	b, err := computeclient.RunTargetStatus(context.Background(), h.owner, target, hid)
	if api.IsCode(err, api.CodeNotFound) {
		return computeapi.RunTargetHandle{Handle: handle, State: "gone"}
	}
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// leaseLeft is how long a sandbox's box has by the daemon.
func (h *harness) leaseLeft(t *testing.T, id string) time.Duration {
	t.Helper()
	exp, ok := parseAt(h.box(t, id).ExpiresAt)
	if !ok {
		t.Fatalf("the box of %s has no lease end", id)
	}
	return time.Until(exp)
}

// start is one command sent to a sandbox without --envd: the HTTP status.
func (h *harness) start(t *testing.T, id, token string) *httptest.ResponseRecorder {
	t.Helper()
	hdr := map[string]string{"E2b-Sandbox-Id": id, "X-Access-Token": token, "Content-Type": "application/connect+json"}
	return h.do(t, "POST", "/process.Process/Start", "", hdr,
		envelope(map[string]any{"process": map[string]any{"cmd": "/bin/sh", "args": []string{"-c", "echo hi"}}}))
}

// endOf is a sandbox's endAt.
func (h *harness) endOf(t *testing.T, id string) time.Time {
	t.Helper()
	_, d := h.detailOf(t, id)
	s, _ := d["endAt"].(string)
	end, ok := parseAt(s)
	if !ok {
		t.Fatalf("sandbox %s has no endAt: %v", id, d)
	}
	return end
}

// meddle puts f between the gateway's first key and the daemon: f answers a
// request and says so, or leaves it to the daemon.
func (h *harness) meddle(f func(w http.ResponseWriter, r *http.Request, daemon http.Handler) bool) {
	daemon := h.dm.SocketHandler()
	c := client.WithHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !f(w, r, daemon) {
			daemon.ServeHTTP(w, r)
		}
	}))
	c.Project, c.ProjectFrom = "acme", "flag"
	h.g.keys[0].c = c
}

func refuse(w http.ResponseWriter) {
	w.Header().Set(api.HeaderProtocol, api.Protocol)
	api.WriteError(w, api.Errorf(api.CodeUnavailable, "no"))
}

// journal is the lines of pauses.jsonl that read; a line a crash cut does
// not.
func (h *harness) journal(t *testing.T) (out []lifeEvent) {
	t.Helper()
	f, err := os.Open(h.statePath("pauses.jsonl"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	for sc := bufio.NewScanner(f); sc.Scan(); {
		var e lifeEvent
		if json.Unmarshal(sc.Bytes(), &e) == nil {
			out = append(out, e)
		}
	}
	return out
}

// of are the journal's lines of one sandbox.
func of(es []lifeEvent, id string) (out []lifeEvent) {
	for _, e := range es {
		if e.Sandbox == id {
			out = append(out, e)
		}
	}
	return out
}

func events(es []lifeEvent, id string) string {
	var out []string
	for _, e := range of(es, id) {
		out = append(out, e.Event)
	}
	return strings.Join(out, " ")
}

// TestPauseAndResume: a paused sandbox keeps its box, says it is paused,
// takes no request and has no timeout to set; a second pause is 409; connect
// resumes it (201) for the timeout it names, after which it runs as before;
// connect of a running sandbox is 200 and the older resume route 409. The
// lists tell the two states apart. A pause that is resumed within the nap
// time is no line of the journal; one that lasts is a pause line at the pause
// plus the nap time, and its resume a line at the resume. A connect's timeout
// of 0 leaves a running sandbox's as it is on the older route and is refused
// on /v2; one under 0 is refused, and so is a connect that names autoPause. A
// kill of a sandbox paused past the nap time leaves its pause line, sweep or
// no sweep.
func TestPauseAndResume(t *testing.T) {
	// A nap time no slow machine uses up between the first pause and its resume.
	nap := 20 * time.Minute
	h := newHarness(t)
	h.g.cfg.Pause, h.g.cfg.NapS = true, int(nap/time.Second)
	h.restart(t)
	c := h.clock()
	id, token := h.create(t, `{"timeout":120}`)
	if w := h.start(t, id, token); w.Code != 200 {
		t.Fatalf("a command before the pause: %d %s", w.Code, w.Body)
	}
	if w := h.post(t, "/sandboxes/"+id+"/pause", ""); w.Code != 204 {
		t.Fatalf("pause: %d %s", w.Code, w.Body)
	}
	if st := h.state(t, id); st != "paused" {
		t.Fatalf("a paused sandbox says it is %s", st)
	}
	if _, d := h.detailOf(t, id); d["pauseMode"] != "full" {
		t.Fatalf("a paused sandbox's pauseMode: %v", d["pauseMode"])
	}
	if b := h.box(t, id); b.State != "ready" {
		t.Fatalf("a paused sandbox's box is %s", b.State)
	}
	if w := h.post(t, "/sandboxes/"+id+"/pause", ""); w.Code != 409 {
		t.Fatalf("a second pause: %d %s", w.Code, w.Body)
	}
	if w := h.start(t, id, token); w.Code != 502 || !strings.Contains(w.Body.String(), "is paused") {
		t.Fatalf("a command to a paused sandbox: %d %s", w.Code, w.Body)
	}
	if w := h.post(t, "/sandboxes/"+id+"/timeout", `{"timeout":60}`); w.Code != 404 {
		t.Fatalf("set timeout of a paused sandbox: %d %s", w.Code, w.Body)
	}
	other, _ := h.create(t, `{"timeout":3000}`) // past where this test's clock gets to
	for q, want := range map[string]string{
		"/sandboxes":                         other,
		"/v2/sandboxes":                      other + " " + id,
		"/v2/sandboxes?state=running":        other,
		"/v2/sandboxes?state=paused":         id,
		"/v2/sandboxes?state=paused,running": other + " " + id,
	} {
		if got := strings.Join(ids(t, h.do(t, "GET", q, "", keyHdr, nil)), " "); got != want {
			t.Fatalf("GET %s lists %q, want %q", q, got, want)
		}
	}
	if w := h.do(t, "GET", "/v2/sandboxes?state=paused,asleep", "", keyHdr, nil); w.Code != 400 {
		t.Fatalf("a list of a state there is none of: %d %s", w.Code, w.Body)
	}

	for _, body := range []string{`{"timeout":0}`, `{}`, `{"timeout":-5}`, `{"timeout":300,"memory":false}`, `{"timeout":300,"memoryMB":1024}`,
		`{"timeout":300,"cpuCount":4}`, `{"timeout":3153600001}`, `{"timeout":9300000000}`, `{"timeout":300,"autoPause":true}`,
		`{"timeout":300,"autoPause":false}`} {
		if w := h.post(t, "/sandboxes/"+id+"/connect", body); w.Code != 400 || h.state(t, id) != "paused" {
			t.Fatalf("connect %s of a paused sandbox: %d %s", body, w.Code, w.Body)
		}
	}
	if w := h.post(t, "/v2/sandboxes/"+id+"/connect", `{"timeout":0}`); w.Code != 400 || h.state(t, id) != "paused" {
		t.Fatalf("/v2 connect for 0 s of a paused sandbox: %d %s", w.Code, w.Body)
	}
	lo := c.now()
	w := h.post(t, "/sandboxes/"+id+"/connect", `{"timeout":300}`)
	var sb map[string]any
	if _ = json.Unmarshal(w.Body.Bytes(), &sb); w.Code != 201 || sb["sandboxID"] != id || sb["envdAccessToken"] != token {
		t.Fatalf("connect of a paused sandbox: %d %s", w.Code, w.Body)
	}
	between(t, "the end of a sandbox resumed for 300 s", h.endOf(t, id), lo.Add(300*time.Second), c.now().Add(300*time.Second))
	if st := h.state(t, id); st != "running" {
		t.Fatalf("a resumed sandbox is %s", st)
	}
	if w := h.start(t, id, token); w.Code != 200 {
		t.Fatalf("a command after the resume: %d %s", w.Code, w.Body)
	}
	if w := h.post(t, "/sandboxes/"+id+"/connect", `{"timeout":10}`); w.Code != 200 {
		t.Fatalf("connect of a running sandbox: %d %s", w.Code, w.Body)
	}
	end := h.endOf(t, id)
	if w := h.post(t, "/sandboxes/"+id+"/connect", `{"timeout":0}`); w.Code != 200 || !h.endOf(t, id).Equal(end) {
		t.Fatalf("connect for 0 s of a running sandbox: %d %s, its end moved from %s to %s", w.Code, w.Body, stamp(end), stamp(h.endOf(t, id)))
	}
	for _, c := range [][2]string{{"/sandboxes/", `{"timeout":-5}`}, {"/v2/sandboxes/", `{"timeout":0}`}, {"/sandboxes/", `{"timeout":900,"autoPause":true}`}} {
		if w := h.post(t, c[0]+id+"/connect", c[1]); w.Code != 400 || !h.endOf(t, id).Equal(end) {
			t.Fatalf("POST %s.../connect %s of a running sandbox: %d %s", c[0], c[1], w.Code, w.Body)
		}
	}
	_, d := h.detailOf(t, id)
	if lc, _ := d["lifecycle"].(map[string]any); lc["onTimeout"] != "kill" {
		t.Fatalf("after a refused connect that named autoPause the sandbox's lifecycle is %v", d["lifecycle"])
	}
	if w := h.post(t, "/sandboxes/"+id+"/resume", `{}`); w.Code != 409 {
		t.Fatalf("resume of a running sandbox: %d %s", w.Code, w.Body)
	}
	h.sweep(false)
	if got := events(h.journal(t), id); got != "" {
		t.Fatalf("the journal says %q of a sandbox resumed within the nap time", got)
	}

	// A pause that lasts the nap time is in the journal, at its end.
	lo = c.now()
	if w := h.post(t, "/sandboxes/"+id+"/pause", `{"memory":true}`); w.Code != 204 {
		t.Fatalf("a second pause: %d %s", w.Code, w.Body)
	}
	hi := c.now()
	c.set(lo.Add(nap - 30*time.Second))
	h.sweep(false)
	if got := events(h.journal(t), id); got != "" || h.record(id).Asleep {
		t.Fatalf("before the nap time is over the journal says %q, asleep %v", got, h.record(id).Asleep)
	}
	c.set(hi.Add(nap))
	h.sweep(false)
	h.sweep(false)
	es := of(h.journal(t), id)
	if len(es) != 1 || es[0].Event != "pause" || !h.record(id).Asleep {
		t.Fatalf("after the nap time the journal says %+v, asleep %v", es, h.record(id).Asleep)
	}
	at, _ := parseAt(es[0].At)
	between(t, "the pause line's time", at, lo.Add(nap), hi.Add(nap))

	// The older route resumes too, for 15 s when it names no timeout.
	for _, body := range []string{`{"memory":false}`, `{"memoryMB":1024}`, `{"cpuCount":2}`, `{"timeout":0}`, `{"timeout":-5}`, `{"timeout":3153600001}`,
		`{"timeout":9300000000}`} {
		if w := h.post(t, "/sandboxes/"+id+"/resume", body); w.Code != 400 || h.state(t, id) != "paused" {
			t.Fatalf("resume %s: %d %s", body, w.Code, w.Body)
		}
	}
	lo = c.now()
	if w := h.post(t, "/sandboxes/"+id+"/resume", ""); w.Code != 201 {
		t.Fatalf("resume: %d %s", w.Code, w.Body)
	}
	hi = c.now()
	end = h.endOf(t, id)
	if w := h.post(t, "/sandboxes/"+id+"/pause", ""); w.Code != 204 { // at once: it has 15 s
		t.Fatalf("a third pause: %d %s", w.Code, w.Body)
	}
	between(t, "the end of a sandbox resumed with no timeout", end, lo.Add(15*time.Second), hi.Add(15*time.Second))
	es = of(h.journal(t), id)
	if events(es, id) != "pause resume" {
		t.Fatalf("the journal says %q of the sandbox", events(es, id))
	}
	at, _ = parseAt(es[1].At)
	between(t, "the resume line's time", at, lo, hi)

	// /v2's connect resumes for 300 s when it names no timeout.
	lo = c.now()
	if w := h.post(t, "/v2/sandboxes/"+id+"/connect", `{}`); w.Code != 201 {
		t.Fatalf("/v2 connect with no timeout: %d %s", w.Code, w.Body)
	}
	between(t, "the end of a sandbox /v2 connect resumed", h.endOf(t, id), lo.Add(300*time.Second), c.now().Add(300*time.Second))
	for _, e := range h.journal(t) {
		if e.Sandbox != id || e.Handle != h.box(t, id).Handle || e.Key != h.g.keys[0].name {
			t.Fatalf("journal line %+v", e)
		}
	}

	if w := h.post(t, "/sandboxes/"+other+"/pause", ""); w.Code != 204 {
		t.Fatalf("pause: %d %s", w.Code, w.Body)
	}
	c.forward(nap)
	if w := h.do(t, "DELETE", "/sandboxes/"+other, "", keyHdr, nil); w.Code != 204 {
		t.Fatalf("kill of a paused sandbox: %d %s", w.Code, w.Body)
	}
	if _, kept := h.g.life.get(other); kept || events(h.journal(t), other) != "pause" {
		t.Fatalf("a sandbox killed when it had been paused for the nap time, before a sweep: record kept %v, journal %q, want its pause line",
			kept, events(h.journal(t), other))
	}
}

// TestPausedSandboxOutlivesItsTimeout: a pause raises the box's lease from
// the sandbox's timeout to five seconds short of the end of the binding's
// lifetime cap (3600 s here, from the box's making), so the paused sandbox is
// still there, and paused, when its timeout has gone by; resumed, it is ended
// at the timeout the resume named, by the gateway's clock, and not before.
func TestPausedSandboxOutlivesItsTimeout(t *testing.T) {
	h := pausing(t)
	c := h.clock()
	id, token := h.create(t, `{"timeout":60}`)
	old, _ := h.create(t, `{"timeout":3000}`)
	if left := h.leaseLeft(t, id); left > 61*time.Second {
		t.Fatalf("a new sandbox's box has %v, want its timeout", left)
	}
	if w := h.post(t, "/sandboxes/"+id+"/pause", ""); w.Code != 204 {
		t.Fatalf("pause: %d %s", w.Code, w.Body)
	}
	if left := h.leaseLeft(t, id); left < 3500*time.Second || left > 3595*time.Second {
		t.Fatalf("a paused sandbox's box has %v, want the rest of the 3600 s lifetime cap, less 5 s", left)
	}
	c.forward(10 * time.Minute)
	if w := h.start(t, id, token); w.Code != 502 || !strings.Contains(w.Body.String(), "is paused") {
		t.Fatalf("a command to a paused sandbox, past the timeout it had: %d %s", w.Code, w.Body)
	}
	h.sweep(true)
	if st := h.state(t, id); st != "paused" {
		t.Fatalf("a sandbox paused for ten minutes is %s", st)
	}
	// The cap counts from when the box was made, not from the pause: by the
	// gateway's clock this one is ten minutes old, and gets ten minutes less.
	if w := h.post(t, "/sandboxes/"+old+"/pause", ""); w.Code != 204 {
		t.Fatalf("pause: %d %s", w.Code, w.Body)
	}
	box := h.box(t, old)
	made, ok := parseAt(box.Started)
	if !ok {
		made, _ = parseAt(box.Created)
	}
	if exp, _ := parseAt(box.ExpiresAt); exp.Before(made.Add(2990*time.Second)) || exp.After(made.Add(2996*time.Second)) {
		t.Fatalf("the box of a sandbox paused ten minutes after it was made, at %s, has until %s: want ten minutes less than the 3600 s from its making, less 5 s",
			stamp(made), box.ExpiresAt)
	}
	if w := h.post(t, "/sandboxes/"+id+"/connect", `{"timeout":4000}`); w.Code != 400 || h.state(t, id) != "paused" {
		t.Fatalf("a resume past the lifetime cap: %d %s", w.Code, w.Body)
	}
	if w := h.post(t, "/sandboxes/"+id+"/connect", `{"timeout":120}`); w.Code != 201 {
		t.Fatalf("connect: %d %s", w.Code, w.Body)
	}
	end := h.endOf(t, id)
	c.set(end.Add(-30 * time.Second))
	h.sweep(false)
	if st := h.state(t, id); st != "running" {
		t.Fatalf("before its timeout the resumed sandbox is %s", st)
	}
	c.set(end)
	h.sweep(false)
	if st := h.state(t, id); st != "404" {
		t.Fatalf("at its timeout the resumed sandbox is %s", st)
	}
	if _, kept := h.g.life.get(id); kept || h.box(t, id).State == "ready" {
		t.Fatalf("a sandbox ended at its timeout: record kept %v, box %s", kept, h.box(t, id).State)
	}
	es := of(h.journal(t), id)
	if events(es, id) != "pause resume end" || es[2].At != stamp(end) {
		t.Fatalf("the journal says %+v of the sandbox, want its end at %s", es, stamp(end))
	}
}

// TestAutoPause: a sandbox made with autoPause says so, is paused at its
// timeout and not killed, and takes no request from that instant (before any
// sweep); its pause line is at the timeout plus the nap time. It pauses again
// at the timeout a resume gave it. Its timeout is set like any sandbox's,
// within the lifetime cap. The older resume route turns autoPause off and on,
// and leaves it as it is when it names none.
func TestAutoPause(t *testing.T) {
	h := pausing(t)
	c := h.clock()
	lo := c.now()
	id, token := h.create(t, `{"autoPause":true,"timeout":60}`)
	hi := c.now()
	_, d := h.detailOf(t, id)
	end := h.endOf(t, id)
	if lc, _ := d["lifecycle"].(map[string]any); lc["onTimeout"] != "pause" || lc["autoResume"] != false {
		t.Fatalf("an autoPause sandbox's lifecycle: %v", d["lifecycle"])
	}
	between(t, "the end of an autoPause sandbox made for 60 s", end, lo.Add(59*time.Second), hi.Add(61*time.Second))
	if left := h.leaseLeft(t, id); left < 3500*time.Second {
		t.Fatalf("an autoPause sandbox's box has %v, want the rest of the lifetime cap", left)
	}
	c.set(end.Add(-30 * time.Second))
	h.sweep(false)
	if w := h.start(t, id, token); w.Code != 200 || h.state(t, id) != "running" {
		t.Fatalf("a command before the timeout: %d %s", w.Code, w.Body)
	}
	c.set(end)
	if w := h.start(t, id, token); w.Code != 502 || !strings.Contains(w.Body.String(), "is paused") {
		t.Fatalf("a command at the timeout, before a sweep: %d %s", w.Code, w.Body)
	}
	h.sweep(false)
	if st := h.state(t, id); st != "paused" {
		t.Fatalf("at its timeout an autoPause sandbox is %s", st)
	}
	c.set(end.Add(testNap))
	h.sweep(false)
	if es := h.journal(t); len(es) != 1 || es[0].Event != "pause" || es[0].At != stamp(end.Add(testNap)) {
		t.Fatalf("the journal: %+v, want one pause at the timeout plus the nap time, %s", es, stamp(end.Add(testNap)))
	}

	if w := h.post(t, "/sandboxes/"+id+"/connect", `{"timeout":30}`); w.Code != 201 {
		t.Fatalf("connect: %d %s", w.Code, w.Body)
	}
	for _, body := range []string{`{"timeout":4000}`, `{"timeout":0}`, `{"timeout":3153600001}`, `{"timeout":9300000000}`} {
		if w := h.post(t, "/sandboxes/"+id+"/timeout", body); w.Code != 400 {
			t.Fatalf("set timeout %s: %d %s", body, w.Code, w.Body)
		}
	}
	lo = c.now()
	if w := h.post(t, "/sandboxes/"+id+"/timeout", `{"timeout":90}`); w.Code != 204 {
		t.Fatalf("set timeout: %d %s", w.Code, w.Body)
	}
	end = h.endOf(t, id)
	between(t, "the end of a sandbox given 90 s", end, lo.Add(90*time.Second), c.now().Add(90*time.Second))
	if w := h.post(t, "/sandboxes/"+id+"/connect", `{"timeout":10}`); w.Code != 200 || !h.endOf(t, id).Equal(end) { // not later: the timeout stays
		t.Fatalf("connect for less than is left: %d %s, the end moved from %s to %s", w.Code, w.Body, stamp(end), stamp(h.endOf(t, id)))
	}
	c.set(end.Add(-30 * time.Second))
	h.sweep(false)
	if st := h.state(t, id); st != "running" {
		t.Fatalf("before the timeout it was given the sandbox is %s", st)
	}
	lo = c.now()
	if w := h.post(t, "/sandboxes/"+id+"/connect", `{"timeout":60}`); w.Code != 200 { // later: 60 s from here
		t.Fatalf("connect for more than is left: %d %s", w.Code, w.Body)
	}
	end = h.endOf(t, id)
	between(t, "the end connect raised", end, lo.Add(60*time.Second), c.now().Add(60*time.Second))
	c.set(end)
	h.sweep(false)
	if st := h.state(t, id); st != "paused" {
		t.Fatalf("at its second timeout the autoPause sandbox is %s", st)
	}

	// The older resume route leaves autoPause as it is when it names none.
	if w := h.post(t, "/sandboxes/"+id+"/resume", `{"timeout":30}`); w.Code != 201 {
		t.Fatalf("resume: %d %s", w.Code, w.Body)
	}
	c.set(h.endOf(t, id))
	h.sweep(false)
	if st := h.state(t, id); st != "paused" {
		t.Fatalf("at the timeout of a resume that named no autoPause, the autoPause sandbox is %s", st)
	}
	// It can turn autoPause off: the sandbox is then ended at its timeout.
	if w := h.post(t, "/sandboxes/"+id+"/resume", `{"timeout":30,"autoPause":false}`); w.Code != 201 {
		t.Fatalf("resume: %d %s", w.Code, w.Body)
	}
	c.set(h.endOf(t, id))
	h.sweep(false)
	if st := h.state(t, id); st != "404" {
		t.Fatalf("at its timeout a sandbox whose autoPause was turned off is %s", st)
	}
	// And on: a sandbox made without it pauses at the timeout of such a resume.
	p, _ := h.create(t, `{"timeout":3000}`) // past where this test's clock has got to
	if w := h.post(t, "/sandboxes/"+p+"/pause", ""); w.Code != 204 {
		t.Fatalf("pause: %d %s", w.Code, w.Body)
	}
	if w := h.post(t, "/sandboxes/"+p+"/resume", `{"timeout":30,"autoPause":true}`); w.Code != 201 {
		t.Fatalf("resume: %d %s", w.Code, w.Body)
	}
	c.set(h.endOf(t, p))
	h.sweep(false)
	if st := h.state(t, p); st != "paused" {
		t.Fatalf("at its timeout a sandbox whose autoPause was turned on is %s", st)
	}
}

// TestKilledAtTimeoutTakesNoRequest: a kept sandbox that is killed at its
// timeout takes no request from that instant, before any sweep, and the
// answer is the one for a sandbox that is gone. Another key's request for it
// is not found, does nothing of what is due for it, and does not wait while a
// request of its own key's is at work on it; its own key's request ends it,
// and gives it no more time.
func TestKilledAtTimeoutTakesNoRequest(t *testing.T) {
	setVar(t, &envdDialWait, 5*time.Minute) // the pause below waits for the sandbox's envd as long as this test lets it
	h, f := newEnvdHarness(t, "")
	h.pauses(t)
	h.twoKeys(t)
	c := h.clock()
	id, token := h.create(t, `{"timeout":60,"pausedRetentionSeconds":3600}`)
	end := h.endOf(t, id)
	hold := make(chan struct{})
	var once sync.Once
	free := func() { once.Do(func() { close(hold) }) }
	defer free()
	f.setOn("/health", 0, hold)
	asked := len(f.calls())
	own := make(chan *httptest.ResponseRecorder, 1)
	go func() { own <- h.post(t, "/sandboxes/"+id+"/pause", `{"requireHealthyGuest":true}`) }()
	for wait := time.Now().Add(20 * time.Second); len(f.calls()) == asked; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(wait) {
			t.Fatal("the pause did not ask the sandbox's envd for its health")
		}
	}
	c.set(end)
	if w := h.do(t, "GET", "/envs", "", envdHdr(id, token), nil); w.Code != 502 || !strings.Contains(w.Body.String(), "was not found") {
		t.Fatalf("a request past the timeout that kills: %d %s", w.Code, w.Body)
	}
	if w := h.do(t, "GET", "/sandboxes/"+id+"/metrics", "", keyHdr, nil); w.Code != 404 {
		t.Fatalf("the metrics of a sandbox past the timeout that kills: %d %s", w.Code, w.Body)
	}
	for _, r := range [][2]string{{"POST", "/pause"}, {"POST", "/connect"}, {"POST", "/timeout"}, {"POST", "/resume"}, {"PUT", "/paused-retention"}, {"DELETE", ""}} {
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			done <- h.do(t, r[0], "/sandboxes/"+id+r[1], "", map[string]string{"X-API-Key": testKey2}, []byte(`{"timeout":60,"pausedRetentionSeconds":3600}`))
		}()
		select {
		case w := <-done:
			if w.Code != 404 {
				t.Fatalf("another key's %s %s: %d %s", r[0], r[1], w.Code, w.Body)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("another key's %s %s waits for the request its own key's has at work on the sandbox", r[0], r[1])
		}
	}
	if rec := h.record(id); rec.EndedAt != "" || h.box(t, id).State != "ready" || len(h.journal(t)) != 0 {
		t.Fatalf("another key's requests ended the sandbox: %+v, box %s, journal %+v", rec, h.box(t, id).State, h.journal(t))
	}
	free()
	select {
	case w := <-own:
		if w.Code != 404 || h.box(t, id).State == "ready" {
			t.Fatalf("its key's pause, during which its timeout came: %d %s, box %s", w.Code, w.Body, h.box(t, id).State)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("its key's pause did not answer once the sandbox's envd had")
	}
	f.setOn("/health", 0, nil)
	c.set(time.Now())
	next, _ := h.create(t, `{"timeout":60,"pausedRetentionSeconds":3600}`)
	h.box(t, next)
	c.set(h.endOf(t, next))
	if w := h.post(t, "/sandboxes/"+next+"/timeout", `{"timeout":600}`); w.Code != 404 || h.box(t, next).State == "ready" {
		t.Fatalf("its key's set timeout, past the timeout: %d %s, box %s", w.Code, w.Body, h.box(t, next).State)
	}
}

// TestPauseSurvivesRestart: a gateway that starts again finds its sandboxes
// as it left them: the paused one paused and closed to requests until a
// connect, the autoPause one paused at its timeout. It writes no journal line
// the one before it wrote, and starts its own lines afresh after one a crash
// cut, and its records on disk owe no line that is written. Records that do
// not read, or that no gateway writes, are refused; a file that says null is
// one with no records.
func TestPauseSurvivesRestart(t *testing.T) {
	h := pausing(t)
	c := h.clock()
	paused, token := h.create(t, `{"timeout":120}`)
	auto, _ := h.create(t, `{"autoPause":true,"timeout":600}`)
	autoEnd := h.endOf(t, auto)
	if w := h.post(t, "/sandboxes/"+paused+"/pause", ""); w.Code != 204 {
		t.Fatalf("pause: %d %s", w.Code, w.Body)
	}
	c.forward(testNap)
	h.sweep(false)
	if got := events(h.journal(t), paused); got != "pause" {
		t.Fatalf("the journal says %q of the paused sandbox", got)
	}
	if b, err := os.ReadFile(h.statePath("lifecycle.json")); err != nil || strings.Contains(string(b), `"owed"`) {
		t.Fatalf("the records on disk owe a line that is written: %v %s", err, b)
	}
	f, err := os.OpenFile(h.statePath("pauses.jsonl"), os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString(`{"at":"2026-01-01T00:00:00Z","event":"pau`); err != nil {
		t.Fatal(err)
	}
	f.Close()
	h.restart(t)
	c.on(h)
	if st := h.state(t, paused); st != "paused" {
		t.Fatalf("after a restart the paused sandbox is %s", st)
	}
	if w := h.start(t, paused, token); w.Code != 502 || !strings.Contains(w.Body.String(), "is paused") {
		t.Fatalf("after a restart a command to the paused sandbox: %d %s", w.Code, w.Body)
	}
	if st := h.state(t, auto); st != "running" {
		t.Fatalf("after a restart the autoPause sandbox is %s", st)
	}
	h.sweep(false)
	if got := events(h.journal(t), paused); got != "pause" { // the restart wrote no line of its own
		t.Fatalf("after a restart and a sweep the journal says %q of the paused sandbox", got)
	}
	c.set(autoEnd)
	h.sweep(false)
	if st := h.state(t, auto); st != "paused" {
		t.Fatalf("after a restart, at its timeout, the autoPause sandbox is %s", st)
	}
	if w := h.post(t, "/sandboxes/"+paused+"/connect", `{"timeout":60}`); w.Code != 201 {
		t.Fatalf("connect: %d %s", w.Code, w.Body)
	}
	if w := h.start(t, paused, token); w.Code != 200 {
		t.Fatalf("a command after the resume: %d %s", w.Code, w.Body)
	}
	if got := events(h.journal(t), paused); got != "pause resume" { // the resume's line reads: it did not join the cut one
		t.Fatalf("the journal says %q of the paused sandbox", got)
	}

	good, err := os.ReadFile(h.statePath("lifecycle.json"))
	if err != nil {
		t.Fatal(err)
	}
	handle := h.box(t, paused).Handle
	fine := `{"` + paused + `":{"handle":"` + handle + `","key":"k","on_timeout":"kill","end_at":"2026-01-01T00:00:00Z"}}`
	kept := strings.Replace(fine, `"end_at"`, `"retention_s":3600,"end_at"`, 1)
	for _, bad := range []string{
		"{",
		strings.Replace(fine, "2026-01-01T00:00:00Z", "soon", 1),
		strings.Replace(fine, `"end_at"`, `"paused_at":"soon","end_at"`, 1),
		strings.Replace(fine, `"end_at"`, `"retain_from":"soon","end_at"`, 1),
		strings.Replace(fine, `"end_at"`, `"ended_at":"soon","end_at"`, 1),
		strings.Replace(fine, `,"end_at":"2026-01-01T00:00:00Z"`, "", 1),
		strings.Replace(strings.Replace(fine, handle, "nothing", 1), `"`+paused+`"`, `"`+sandboxID("nothing")+`"`, 1),
		strings.Replace(fine, `"kill"`, `"sleep"`, 1),
		strings.Replace(fine, `"on_timeout":"kill",`, "", 1),
		strings.Replace(fine, `"key":"k"`, `"key":""`, 1),
		strings.Replace(fine, `"`+paused+`"`, `"`+auto+`"`, 1), // another sandbox's handle
		strings.Replace(kept, `"retention_s":3600`, `"retention_s":3599`, 1),
		strings.Replace(kept, `"retention_s":3600`, `"retention_s":3153600001`, 1),
	} {
		if err := os.WriteFile(h.statePath("lifecycle.json"), []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := newGateway(h.g.cfg, h.owner); err == nil {
			t.Fatalf("a gateway started over the records %s", bad)
		}
	}
	longest := strings.Replace(kept, `"retention_s":3600`, `"retention_s":3153600000`, 1)
	for _, recs := range [][]byte{[]byte(fine), []byte(kept), []byte(longest), good, []byte("null")} {
		if err := os.WriteFile(h.statePath("lifecycle.json"), recs, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := newGateway(h.g.cfg, h.owner); err != nil {
			t.Fatalf("a gateway over the records %s: %v", recs, err)
		}
	}
	h.restart(t) // over no records: the file says null
	if w := h.post(t, "/sandboxes/"+auto+"/pause", ""); w.Code != 204 || len(h.g.life.ids()) != 1 {
		t.Fatalf("a pause by a gateway that started over a file that says null: %d %s, records %v", w.Code, w.Body, h.g.life.ids())
	}
}

// TestRecordAndJournalWrites: a pause whose record cannot be saved is
// refused, and the sandbox runs on, kept or not. A journal line that cannot
// be written does not hold the pause back: the line stays owed, through a
// restart and the sandbox's kill, and is written once when the journal can
// be, by the first sweep. A sandbox killed while its line is owed keeps a
// record, which says it ended. An owed line that is in the journal, cut just
// short of its newline, is not written again.
func TestRecordAndJournalWrites(t *testing.T) {
	h := pausing(t)
	c := h.clock()
	id, token := h.create(t, `{"timeout":120}`)
	kept, keptToken := h.create(t, `{"timeout":120,"autoPause":true}`)
	killed, _ := h.create(t, `{"timeout":120}`)
	owing, _ := h.create(t, `{"timeout":120}`)
	if err := os.Mkdir(h.statePath("lifecycle.json.tmp"), 0o700); err != nil {
		t.Fatal(err)
	}
	for s, tok := range map[string]string{id: token, kept: keptToken} {
		if w := h.post(t, "/sandboxes/"+s+"/pause", ""); w.Code/100 == 2 || h.state(t, s) != "running" {
			t.Fatalf("a pause whose record cannot be saved: %d %s, the sandbox is %s", w.Code, w.Body, h.state(t, s))
		}
		if w := h.start(t, s, tok); w.Code != 200 {
			t.Fatalf("a command after a refused pause: %d %s", w.Code, w.Body)
		}
	}
	if _, had := h.g.life.get(id); had {
		t.Fatal("a record that could not be saved is kept")
	}
	if err := os.Remove(h.statePath("lifecycle.json.tmp")); err != nil {
		t.Fatal(err)
	}

	if err := os.Mkdir(h.statePath("pauses.jsonl"), 0o700); err != nil {
		t.Fatal(err)
	}
	for _, s := range []string{id, killed, owing} {
		if w := h.post(t, "/sandboxes/"+s+"/pause", ""); w.Code != 204 {
			t.Fatalf("pause: %d %s", w.Code, w.Body)
		}
	}
	c.forward(testNap)
	h.sweep(false)
	h.sweep(false)
	for _, s := range []string{id, owing} {
		if rec := h.record(s); !rec.Asleep || len(rec.Owed) != 1 || rec.Owed[0].Event != "pause" {
			t.Fatalf("a sandbox whose pause line cannot be written: %+v", rec)
		}
	}
	if w := h.do(t, "DELETE", "/sandboxes/"+killed, "", keyHdr, nil); w.Code != 204 || len(h.record(killed).Owed) != 1 || h.record(killed).EndedAt == "" {
		t.Fatalf("kill of a sandbox whose pause line cannot be written: %d %s, record %+v, want one that owes the line and says it ended",
			w.Code, w.Body, h.record(killed))
	}
	if err := os.Remove(h.statePath("pauses.jsonl")); err != nil {
		t.Fatal(err)
	}
	// The first sandbox's line is in the journal, but for its newline.
	if err := os.WriteFile(h.statePath("pauses.jsonl"), bytes.TrimSuffix(h.record(id).Owed[0].line(), []byte("\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	h.restart(t)
	c.on(h)
	if a, b, o := h.record(id), h.record(killed), h.record(owing); len(a.Owed) != 0 || len(b.Owed) != 1 || len(o.Owed) != 1 {
		t.Fatalf("after a restart the records owe %+v, want nothing (its line is in the journal), and %+v and %+v, want one line each", a.Owed, b.Owed, o.Owed)
	}
	h.sweep(false)
	if got := events(h.journal(t), id); got != "pause" || len(h.record(id).Owed) != 0 {
		t.Fatalf("the journal says %q of the sandbox whose line was in it, and the record owes %+v", got, h.record(id).Owed)
	}
	raw, err := os.ReadFile(h.statePath("pauses.jsonl"))
	if err != nil || !bytes.HasPrefix(raw, []byte("{")) || !bytes.HasSuffix(raw, []byte("}\n")) || bytes.Contains(raw, []byte("\n\n")) {
		t.Fatalf("the journal is not whole lines, one after the other: %v %q", err, raw)
	}
	var fields map[string]any
	first, _, _ := bytes.Cut(raw, []byte("\n"))
	if err := json.Unmarshal(first, &fields); err != nil || len(fields) != 5 {
		t.Fatalf("a journal line has the fields %v (%v), want at, event, sandbox, handle and key", fields, err)
	}
	for _, name := range []string{"at", "event", "sandbox", "handle", "key"} {
		if s, _ := fields[name].(string); s == "" {
			t.Fatalf("a journal line says no %s: %s", name, first)
		}
	}
	if got := events(h.journal(t), owing); got != "pause" || len(h.record(owing).Owed) != 0 {
		t.Fatalf("once the journal can be written, after a sweep it says %q of the sandbox, and the record owes %+v", got, h.record(owing).Owed)
	}
	if _, had := h.g.life.get(killed); had || events(h.journal(t), killed) != "pause" {
		t.Fatalf("the killed sandbox, after a sweep: record kept %v, journal %q, want its pause line and no record", had, events(h.journal(t), killed))
	}
	h.sweep(true)
	for _, s := range []string{id, owing, killed} {
		if got := events(h.journal(t), s); got != "pause" {
			t.Fatalf("after one more sweep the journal says %q of a sandbox", got)
		}
	}
	if w := h.do(t, "DELETE", "/sandboxes/"+id, "", keyHdr, nil); w.Code != 204 {
		t.Fatalf("kill: %d %s", w.Code, w.Body)
	}
	if got := events(h.journal(t), id); got != "pause" { // a kill its key asked for is no line
		t.Fatalf("after a kill the journal says %q", got)
	}
}

// TestPausedRetention: a sandbox with pausedRetentionSeconds is ended when
// it has been paused that long, counted from its pause, and says when; the
// paused-retention route sets and clears it, and set on a paused sandbox it
// counts from that request; values outside E2B's bounds are refused. A
// paused sandbox's endAt and expiresAt are its retention's end or its box's
// lease end, whichever is first. A sandbox found past the timeout that pauses
// it and past that pause's retention is ended at once.
func TestPausedRetention(t *testing.T) {
	h := pausing(t)
	c := h.clock()
	id, _ := h.create(t, `{"timeout":60,"pausedRetentionSeconds":3600}`)
	keep, _ := h.create(t, `{"timeout":60,"pausedRetentionSeconds":3600}`)
	late, _ := h.create(t, `{"timeout":60,"pausedRetentionSeconds":7200}`)
	plain, _ := h.create(t, `{"timeout":60}`)
	_, d := h.detailOf(t, id)
	if d["pausedRetentionSeconds"] != float64(3600) || d["expiresAt"] != nil {
		t.Fatalf("a running sandbox with a retention: %v, expiresAt %v", d["pausedRetentionSeconds"], d["expiresAt"])
	}
	_, d = h.detailOf(t, plain)
	if lc, _ := d["lifecycle"].(map[string]any); d["pausedRetentionSeconds"] != nil || d["expiresAt"] != nil || lc["onTimeout"] != "kill" {
		t.Fatalf("a sandbox with no retention: %v, expiresAt %v, lifecycle %v", d["pausedRetentionSeconds"], d["expiresAt"], d["lifecycle"])
	}
	put := func(id, body string) int {
		t.Helper()
		return h.do(t, "PUT", "/sandboxes/"+id+"/paused-retention", "", keyHdr, []byte(body)).Code
	}
	for _, bad := range []string{`{}`, `{"pausedRetentionSeconds":3599}`, `{"pausedRetentionSeconds":3153600001}`, `{"pausedRetentionSeconds":"x"}`} {
		if code := put(plain, bad); code != 400 {
			t.Fatalf("paused-retention %s: %d", bad, code)
		}
	}
	if w := h.post(t, "/sandboxes", `{"pausedRetentionSeconds":60}`); w.Code != 400 {
		t.Fatalf("a create with a retention of a minute: %d %s", w.Code, w.Body)
	}
	if code := put(plain, `{"pausedRetentionSeconds":7200}`); code != 204 {
		t.Fatalf("paused-retention on a sandbox with none: %d", code)
	}
	if code := put(keep, `{"pausedRetentionSeconds":null}`); code != 204 {
		t.Fatalf("paused-retention null: %d", code)
	}
	bare, _ := h.create(t, `{"timeout":60}`)
	if code := put(bare, `{"pausedRetentionSeconds":null}`); code != 204 || h.leaseLeft(t, bare) > 61*time.Second {
		t.Fatalf("paused-retention null on a sandbox the gateway keeps no record of: %d, and its box has %v, want its timeout", code, h.leaseLeft(t, bare))
	}
	// The boxes' leases are held to the binding's lifetime cap, an hour from
	// now by the daemon's clock. The gateway's clock goes back forty minutes,
	// so that an hour's retention, and one set half an hour on, end before
	// those leases do.
	c.forward(-40 * time.Minute)
	lo := c.now()
	for _, s := range []string{id, keep, late, plain} {
		if w := h.post(t, "/sandboxes/"+s+"/pause", ""); w.Code != 204 {
			t.Fatalf("pause: %d %s", w.Code, w.Body)
		}
	}
	hi := c.now()
	_, d = h.detailOf(t, id)
	between(t, "the expiresAt of a sandbox paused with an hour's retention", h.expires(t, id), lo.Add(time.Hour), hi.Add(time.Hour))
	if d["endAt"] != d["expiresAt"] {
		t.Fatalf("a paused sandbox with a retention: endAt %v, expiresAt %v", d["endAt"], d["expiresAt"])
	}
	for what, s := range map[string]string{"with no retention": keep, "whose retention outlasts its box's lease": plain} {
		if _, d := h.detailOf(t, s); d["expiresAt"] != h.box(t, s).ExpiresAt || d["endAt"] != d["expiresAt"] {
			t.Fatalf("a paused sandbox %s: expiresAt %v, endAt %v, want its box's lease end %s", what, d["expiresAt"], d["endAt"], h.box(t, s).ExpiresAt)
		}
	}

	// Half an hour on, a retention set on a paused sandbox counts from there.
	c.set(hi.Add(30 * time.Minute))
	lo2 := c.now()
	if code := put(late, `{"pausedRetentionSeconds":3600}`); code != 204 {
		t.Fatalf("paused-retention on a paused sandbox: %d", code)
	}
	hi2 := c.now()
	between(t, "the expiresAt of a retention set while paused", h.expires(t, late), lo2.Add(time.Hour), hi2.Add(time.Hour))

	c.set(lo.Add(time.Hour - 30*time.Second))
	h.sweep(false)
	if st := h.state(t, id); st != "paused" {
		t.Fatalf("before its retention ends the sandbox is %s", st)
	}
	c.set(hi.Add(time.Hour))
	h.sweep(false)
	if a, b, l, p := h.state(t, id), h.state(t, keep), h.state(t, late), h.state(t, plain); a != "404" || b != "paused" || l != "paused" || p != "paused" {
		t.Fatalf("an hour paused: retention 3600 is %s, cleared is %s, 3600 set half an hour in is %s, 7200 is %s", a, b, l, p)
	}
	es := of(h.journal(t), id)
	if events(es, id) != "pause end" {
		t.Fatalf("the journal says %+v of the sandbox its retention ended", es)
	}
	ended, _ := parseAt(es[1].At)
	between(t, "the end line of the sandbox its retention ended", ended, lo.Add(time.Hour), hi.Add(time.Hour))
	c.set(hi2.Add(time.Hour))
	h.sweep(false)
	if l, p := h.state(t, late), h.state(t, plain); l != "404" || p != "paused" {
		t.Fatalf("an hour and a half paused: 3600 set half an hour in is %s, 7200 is %s", l, p)
	}
	c.set(hi.Add(2 * time.Hour))
	h.sweep(false)
	if b, p := h.state(t, keep), h.state(t, plain); b != "paused" || p != "404" {
		t.Fatalf("two hours paused: retention cleared is %s, retention 7200 is %s", b, p)
	}

	// A sandbox the gateway finds past the timeout that pauses it, and past
	// that pause's retention too, is ended in that one look: a request has
	// nothing to give a new retention to.
	c.set(time.Now())
	auto, _ := h.create(t, `{"timeout":60,"autoPause":true,"pausedRetentionSeconds":3600}`)
	end := h.endOf(t, auto)
	h.box(t, auto)
	c.set(end.Add(time.Hour))
	if code := put(auto, `{"pausedRetentionSeconds":7200}`); code != 404 || h.box(t, auto).State == "ready" {
		t.Fatalf("paused-retention on a sandbox past its timeout and the retention of the pause that began there: %d, box %s", code, h.box(t, auto).State)
	}
	es = of(h.journal(t), auto)
	if events(es, auto) != "pause end" || es[0].At != stamp(end.Add(testNap)) || es[1].At != stamp(end.Add(time.Hour)) {
		t.Fatalf("the journal says %+v of it, want its pause at %s and its end at %s", es, stamp(end.Add(testNap)), stamp(end.Add(time.Hour)))
	}
}

// TestPauseKeyLimits: --key-sandboxes counts the sandboxes a key runs. A
// paused one runs on until the nap time is over; asleep, it leaves its place
// to a create, and its resume needs a place (429 without, and it stays
// paused). --key-kept counts the sandboxes that are asleep too. A create
// that repeats a sleeping sandbox's Idempotency-Key is that sandbox, not one
// more, and a resume in flight is one the key runs.
func TestPauseKeyLimits(t *testing.T) {
	h := pausing(t)
	h.g.cfg.KeyMax, h.g.cfg.KeyKept = 1, 2
	c := h.clock()
	full := func(what, says string) {
		t.Helper()
		if w := h.post(t, "/sandboxes", `{}`); w.Code != 429 || !strings.Contains(w.Body.String(), says) {
			t.Fatalf("a create with %s: %d %s", what, w.Code, w.Body)
		}
	}
	pause := func(id string) {
		t.Helper()
		if w := h.post(t, "/sandboxes/"+id+"/pause", ""); w.Code != 204 {
			t.Fatalf("pause: %d %s", w.Code, w.Body)
		}
	}
	sleep := func() { c.forward(testNap); h.sweep(false) }
	w, a, _ := h.createAs(t, testKey, "a")
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	full("the key's one place taken", "runs 1 sandboxes")
	pause(a)
	full("the key's one sandbox paused a moment ago", "runs 1 sandboxes, the most it may at once (a paused one is one of them for 60 seconds)")
	if w := h.post(t, "/sandboxes/"+a+"/connect", `{"timeout":900}`); w.Code != 201 {
		t.Fatalf("a resume of the key's one sandbox, paused a moment ago: %d %s", w.Code, w.Body)
	}
	pause(a)
	sleep()
	b, _ := h.create(t, `{}`)
	if w := h.post(t, "/sandboxes/"+a+"/connect", `{"timeout":900}`); w.Code != 429 || h.state(t, a) != "paused" {
		t.Fatalf("a resume with the key's one place taken: %d %s, the sandbox is %s", w.Code, w.Body, h.state(t, a))
	}
	pause(b)
	full("one asleep and one paused a moment ago", "runs 1 sandboxes")
	sleep()
	full("two asleep, for a key that keeps two", "running and paused")
	if w := h.post(t, "/sandboxes/"+a+"/connect", `{"timeout":900}`); w.Code != 201 {
		t.Fatalf("a resume with a place free: %d %s", w.Code, w.Body)
	}
	if w := h.do(t, "DELETE", "/sandboxes/"+b, "", keyHdr, nil); w.Code != 204 {
		t.Fatalf("kill of a paused sandbox: %d %s", w.Code, w.Body)
	}
	if _, kept := h.g.life.get(b); kept || h.box(t, a).State != "ready" {
		t.Fatalf("after the kill of a paused sandbox: its record kept %v, and the key's other sandbox's box is %s", kept, h.box(t, a).State)
	}
	pause(a)
	sleep()
	third, _ := h.create(t, `{}`) // one asleep, one running: two kept
	full("one asleep and one running", "runs 1 sandboxes")
	if w, again, _ := h.createAs(t, testKey, "a"); w.Code != 201 || again != a || h.state(t, a) != "paused" {
		t.Fatalf("a create that repeats the sleeping sandbox's Idempotency-Key: %d %s, the sandbox is %s", w.Code, w.Body, h.state(t, a))
	}
	if w := h.do(t, "DELETE", "/sandboxes/"+third, "", keyHdr, nil); w.Code != 204 {
		t.Fatalf("kill: %d %s", w.Code, w.Body)
	}
	done, err := h.g.admit(context.Background(), h.g.keys[0], resumeID(a), false)
	if err != nil {
		t.Fatalf("a place for the resume of the key's one sandbox: %v", err)
	}
	full("the key's one sandbox being resumed", "runs 1 sandboxes")
	done()
	h.create(t, `{}`)

	cfg := h.g.cfg
	cfg.KeyMax, cfg.KeyKept = 3, 2
	if _, err := newGateway(cfg, h.owner); err == nil {
		t.Fatal("a gateway started with --key-kept under --key-sandboxes")
	}
	cfg.KeyKept = 0
	g, err := newGateway(cfg, h.owner)
	if err != nil {
		t.Fatalf("a gateway with --pause-nap, --key-sandboxes 3 and no --key-kept: %v", err)
	}
	if g.cfg.KeyKept != 3 {
		t.Fatalf("a gateway with --pause-nap, --key-sandboxes 3 and no --key-kept keeps %d, want 3", g.cfg.KeyKept)
	}
	for _, nap := range []int{0, -1, 3601} {
		cfg.NapS = nap
		if _, err := newGateway(cfg, h.owner); err == nil {
			t.Fatalf("a gateway that pauses started with --pause-nap %d", nap)
		}
	}
	for _, nap := range []int{1, 3600} {
		cfg.NapS = nap
		if _, err := newGateway(cfg, h.owner); err != nil {
			t.Fatalf("a gateway with --pause-nap %d: %v", nap, err)
		}
	}
}

// TestKeyKeptAlone: --key-kept with no --key-sandboxes bounds what a key
// keeps: running, paused, or asleep.
func TestKeyKeptAlone(t *testing.T) {
	h := pausing(t)
	h.g.cfg.KeyKept = 1
	c := h.clock()
	id, _ := h.create(t, `{}`)
	full := func(when string) {
		t.Helper()
		if w := h.post(t, "/sandboxes", `{}`); w.Code != 429 || !strings.Contains(w.Body.String(), "running and paused") {
			t.Fatalf("a second sandbox for a key that keeps one, %s: %d %s", when, w.Code, w.Body)
		}
	}
	full("running")
	if w := h.post(t, "/sandboxes/"+id+"/pause", ""); w.Code != 204 {
		t.Fatalf("pause: %d %s", w.Code, w.Body)
	}
	full("paused a moment ago")
	c.forward(testNap)
	h.sweep(false)
	if !h.record(id).Asleep {
		t.Fatal("a sandbox paused for the nap time is not asleep")
	}
	full("asleep")
}

// TestPauseRefusals: without --pause-nap nothing pauses: the routes are not
// served, a create or a resume that asks for a pause is refused, and the
// gateway does not start over the records of one that ran with it. With it, what the gateway
// cannot do is refused, not dropped: a pause without memory, a resume on
// traffic, and without --envd a pause that requires a healthy guest. A
// timeout too long to count is refused. Another key's sandbox is not found.
func TestPauseRefusals(t *testing.T) {
	h := newHarness(t)
	id, _ := h.create(t, `{}`)
	short, _ := h.create(t, `{"timeout":60}`)
	if w := h.post(t, "/v2/sandboxes/"+short+"/connect", `{}`); w.Code != 200 || h.leaseLeft(t, short) < 290*time.Second || h.leaseLeft(t, short) > 301*time.Second {
		t.Fatalf("a /v2 connect that names no timeout, of a running sandbox with a minute left: %d %s, its box has %v, want 300 s",
			w.Code, w.Body, h.leaseLeft(t, short))
	}
	if w := h.post(t, "/sandboxes/"+id+"/pause", ""); w.Code != 501 {
		t.Fatalf("pause without --pause-nap: %d %s", w.Code, w.Body)
	}
	if w := h.do(t, "PUT", "/sandboxes/"+id+"/paused-retention", "", keyHdr, []byte(`{"pausedRetentionSeconds":3600}`)); w.Code != 501 {
		t.Fatalf("paused-retention without --pause-nap: %d %s", w.Code, w.Body)
	}
	for _, body := range []string{`{"autoPause":true}`, `{"pausedRetentionSeconds":3600}`} {
		if w := h.post(t, "/sandboxes", body); w.Code != 400 || !strings.Contains(w.Body.String(), "--pause-nap") {
			t.Fatalf("create %s without --pause-nap: %d %s", body, w.Code, w.Body)
		}
	}
	if w := h.post(t, "/sandboxes/"+id+"/resume", `{"timeout":60,"autoPause":true}`); w.Code != 400 || !strings.Contains(w.Body.String(), "--pause-nap") {
		t.Fatalf("a resume that turns autoPause on without --pause-nap: %d %s", w.Code, w.Body)
	}
	off := h.g.cfg
	if _, err := newGateway(off, h.owner); err != nil {
		t.Fatalf("a gateway without --pause-nap, with no records to keep: %v", err)
	}
	h.pauses(t)
	if w := h.post(t, "/sandboxes/"+id+"/pause", ""); w.Code != 204 {
		t.Fatalf("pause: %d %s", w.Code, w.Body)
	}
	if _, err := newGateway(off, h.owner); err == nil || !strings.Contains(err.Error(), "--pause-nap") {
		t.Fatalf("a gateway without --pause-nap started over a paused sandbox's record: %v", err)
	}
	if w := h.post(t, "/sandboxes/"+id+"/connect", `{"timeout":60}`); w.Code != 201 {
		t.Fatalf("connect: %d %s", w.Code, w.Body)
	}

	for _, body := range []string{`{"autoPause":true,"autoPauseMemory":false}`, `{"autoResume":{"enabled":true}}`,
		`{"autoPause":true,"autoResume":{"enabled":true}}`} {
		if w := h.post(t, "/sandboxes", body); w.Code != 400 {
			t.Fatalf("create %s: %d %s", body, w.Code, w.Body)
		}
	}
	for _, body := range []string{`{"timeout":3153600001}`, `{"timeout":9300000000}`} {
		if w := h.post(t, "/sandboxes", body); w.Code != 400 || !strings.Contains(w.Body.String(), badTimeout) {
			t.Fatalf("create %s: %d %s", body, w.Code, w.Body)
		}
	}
	// The longest timeout a request may name is the daemon's to refuse: it passes the binding's cap.
	if w := h.post(t, "/sandboxes", `{"timeout":3153600000}`); w.Code/100 == 2 || strings.Contains(w.Body.String(), badTimeout) {
		t.Fatalf("create with a timeout of 100 years: %d %s", w.Code, w.Body)
	}
	if w := h.post(t, "/sandboxes", `{"autoPause":true,"autoPauseMemory":true,"autoResume":{"enabled":false}}`); w.Code != 201 {
		t.Fatalf("a create that asks for what the gateway does: %d %s", w.Code, w.Body)
	}
	for _, body := range []string{`{"memory":false}`, `{"requireHealthyGuest":true}`} { // no --envd: no guest to ask
		if w := h.post(t, "/sandboxes/"+id+"/pause", body); w.Code != 400 || h.state(t, id) != "running" {
			t.Fatalf("pause %s: %d %s", body, w.Code, w.Body)
		}
	}
	for _, body := range []string{`{"timeout":3153600001}`, `{"timeout":9300000000}`, `{"timeout":-1}`} {
		if w := h.post(t, "/sandboxes/"+id+"/connect", body); w.Code != 400 {
			t.Fatalf("connect %s of a running sandbox: %d %s", body, w.Code, w.Body)
		}
	}
	if w := h.post(t, "/sandboxes/"+id+"/pause", ""); w.Code != 204 {
		t.Fatalf("pause: %d %s", w.Code, w.Body)
	}

	h.twoKeys(t)
	other := map[string]string{"X-API-Key": testKey2}
	for _, c := range [][2]string{{"POST", "/pause"}, {"POST", "/resume"}, {"POST", "/connect"}, {"PUT", "/paused-retention"}} {
		w := h.do(t, c[0], "/sandboxes/"+id+c[1], "", other, []byte(`{"timeout":60,"pausedRetentionSeconds":3600}`))
		if w.Code != 404 {
			t.Fatalf("%s %s of another key's sandbox: %d %s", c[0], c[1], w.Code, w.Body)
		}
	}
	if st := h.state(t, id); st != "paused" {
		t.Fatalf("after another key's tries the sandbox is %s", st)
	}
}

// TestRecordsFollowTheBox: a kept sandbox whose box has ended is gone at the
// next request for it, and its record at the sweep's next check; and a check
// holds the lease of a box whose record was kept by a gateway that stopped
// before it held it. A sandbox at its timeout whose box has ended already is
// ended, and its record dropped, though the daemon refuses the release.
func TestRecordsFollowTheBox(t *testing.T) {
	h := pausing(t)
	ctx := context.Background()
	a, _ := h.create(t, `{}`)
	b, _ := h.create(t, `{}`)
	for _, id := range []string{a, b} {
		if w := h.post(t, "/sandboxes/"+id+"/pause", ""); w.Code != 204 {
			t.Fatalf("pause: %d %s", w.Code, w.Body)
		}
		target, hid, _ := computeclient.SplitBoxHandle(h.box(t, id).Handle)
		if _, err := computeclient.ReleaseRunTarget(ctx, h.owner, target, hid); err != nil {
			t.Fatal(err)
		}
	}
	if st := h.state(t, a); st != "404" {
		t.Fatalf("a paused sandbox whose box ended is %s", st)
	}
	h.sweep(false)
	if got := h.g.life.ids(); len(got) != 2 {
		t.Fatalf("after a request and a sweep with no check the records are %v, want both sandboxes'", got)
	}
	h.sweep(true)
	if got := h.g.life.ids(); len(got) != 0 {
		t.Fatalf("after a check the records of sandboxes whose boxes ended are kept: %v", got)
	}

	c, _ := h.create(t, `{"timeout":60}`)
	box := h.box(t, c)
	recs, err := json.Marshal(map[string]lifeRecord{c: {Handle: box.Handle, Key: h.g.keys[0].name, OnTimeout: onPause, EndAt: box.ExpiresAt}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(h.statePath("lifecycle.json"), recs, 0o600); err != nil {
		t.Fatal(err)
	}
	h.restart(t)
	h.sweep(false)
	if left := h.leaseLeft(t, c); left > 61*time.Second {
		t.Fatalf("a sweep with no check raised a lease to %v", left)
	}
	h.sweep(true)
	if left := h.leaseLeft(t, c); left < 3500*time.Second {
		t.Fatalf("after a check the kept sandbox's box has %v, want the rest of the lifetime cap", left)
	}

	d, _ := h.create(t, `{"timeout":60,"pausedRetentionSeconds":3600}`)
	end := h.endOf(t, d)
	target, hid, _ := computeclient.SplitBoxHandle(h.box(t, d).Handle)
	if _, err := computeclient.ReleaseRunTarget(ctx, h.owner, target, hid); err != nil {
		t.Fatal(err)
	}
	h.meddle(func(w http.ResponseWriter, r *http.Request, _ http.Handler) bool {
		if strings.HasSuffix(r.URL.Path, "/release") {
			refuse(w)
			return true
		}
		return false
	})
	h.clock().set(end)
	h.sweep(false)
	if _, kept := h.g.life.get(d); kept || events(h.journal(t), d) != "end" {
		t.Fatalf("a sandbox at its timeout whose box had ended, with a daemon that refuses releases: record kept %v, journal %q", kept, events(h.journal(t), d))
	}
}

// TestRepeatCreateAndTheRecord: a create that repeats the Idempotency-Key of
// a sandbox the gateway keeps a record of is that sandbox as it is: the
// repeat's autoPause and pausedRetentionSeconds change nothing. One that
// repeats the key of a sandbox with no record starts the record it asks for.
func TestRepeatCreateAndTheRecord(t *testing.T) {
	h := pausing(t)
	create := func(idem, body string) string {
		t.Helper()
		w := h.do(t, "POST", "/sandboxes", "", map[string]string{"X-API-Key": testKey, "Idempotency-Key": idem}, []byte(body))
		var sb map[string]any
		if _ = json.Unmarshal(w.Body.Bytes(), &sb); w.Code != 201 {
			t.Fatalf("create %s: %d %s", body, w.Code, w.Body)
		}
		id, _ := sb["sandboxID"].(string)
		return id
	}
	asked := func(id string) (onTimeout, retention any) {
		t.Helper()
		_, d := h.detailOf(t, id)
		lc, _ := d["lifecycle"].(map[string]any)
		return lc["onTimeout"], d["pausedRetentionSeconds"]
	}
	kept := create("kept", `{"timeout":60,"pausedRetentionSeconds":3600}`)
	end := h.endOf(t, kept)
	if again := create("kept", `{"timeout":60,"autoPause":true,"pausedRetentionSeconds":7200}`); again != kept {
		t.Fatalf("a create that repeats an Idempotency-Key made %s, want the first's sandbox %s", again, kept)
	}
	if on, keep := asked(kept); on != "kill" || keep != float64(3600) || !h.endOf(t, kept).Equal(end) {
		t.Fatalf("after a repeat that asked for other things the kept sandbox has onTimeout %v, retention %v, end %s; want kill, 3600 and %s",
			on, keep, stamp(h.endOf(t, kept)), stamp(end))
	}
	plain := create("plain", `{"timeout":60}`)
	if again := create("plain", `{"timeout":60,"autoPause":true,"pausedRetentionSeconds":7200}`); again != plain {
		t.Fatalf("a create that repeats an Idempotency-Key made %s, want the first's sandbox %s", again, plain)
	}
	if on, keep := asked(plain); on != "pause" || keep != float64(7200) {
		t.Fatalf("after a repeat that asked for a pause at its timeout, a sandbox with no record has onTimeout %v, retention %v", on, keep)
	}
}

// TestEndAtTimeoutTriedAgain: a sandbox at the timeout that kills it is
// ended from that instant, whatever the daemon says to the release: its
// requests in flight end, its key does not find it and cannot give it more
// time, and its end is one line of the journal. The release is tried again
// by every sweep, and the record stays while the daemon does not say that the
// box has ended. A create that repeats its Idempotency-Key is refused.
func TestEndAtTimeoutTriedAgain(t *testing.T) {
	h := pausing(t)
	c := h.clock()
	idem := map[string]string{"X-API-Key": testKey, "Idempotency-Key": "one"}
	w := h.do(t, "POST", "/sandboxes", "", idem, []byte(`{"timeout":60,"pausedRetentionSeconds":3600}`))
	var sb map[string]any
	if _ = json.Unmarshal(w.Body.Bytes(), &sb); w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	id, _ := sb["sandboxID"].(string)
	end := h.endOf(t, id)
	var refusing, deaf atomic.Bool // deaf: the daemon does not say how a box is, either
	refusing.Store(true)
	h.meddle(func(w http.ResponseWriter, r *http.Request, _ http.Handler) bool {
		status := r.Method == "GET" && strings.Contains(r.URL.Path, "/handles/")
		if refusing.Load() && (strings.HasSuffix(r.URL.Path, "/release") || deaf.Load() && status) {
			refuse(w)
			return true
		}
		return false
	})
	var cut atomic.Bool
	if _, why := h.g.life.enter(id, c.now(), func() { cut.Store(true) }); why != gateOpen {
		t.Fatalf("a request before the timeout: gate %v", why)
	}
	c.set(end)
	for range 3 {
		h.sweep(false)
	}
	if rec := h.record(id); rec.EndedAt != stamp(end) || h.box(t, id).State != "ready" {
		t.Fatalf("after a release the daemon refused: record %+v, box %s", rec, h.box(t, id).State)
	}
	if !cut.Load() {
		t.Fatal("the request in flight went on past the sandbox's end")
	}
	deaf.Store(true)
	h.sweep(false)
	if rec := h.record(id); rec.EndedAt != stamp(end) {
		t.Fatalf("after a release the daemon refused, of a box it did not say the state of: record %+v", rec)
	}
	deaf.Store(false)
	if st := h.state(t, id); st != "404" {
		t.Fatalf("an ended sandbox whose box is not released is %s", st)
	}
	if got := ids(t, h.do(t, "GET", "/v2/sandboxes", "", keyHdr, nil)); len(got) != 0 {
		t.Fatalf("the key's sandboxes list the ended one: %v", got)
	}
	for _, route := range []string{"/timeout", "/connect", "/pause"} {
		if w := h.post(t, "/sandboxes/"+id+route, `{"timeout":600}`); w.Code != 404 {
			t.Fatalf("%s of an ended sandbox: %d %s", route, w.Code, w.Body)
		}
	}
	if w := h.do(t, "POST", "/sandboxes", "", idem, []byte(`{"timeout":60,"pausedRetentionSeconds":3600}`)); w.Code != 409 {
		t.Fatalf("a create that repeats the ended sandbox's Idempotency-Key: %d %s", w.Code, w.Body)
	}
	if es := of(h.journal(t), id); events(es, id) != "end" || es[0].At != stamp(end) {
		t.Fatalf("the journal says %+v of a sandbox whose release was tried three times", es)
	}
	refusing.Store(false)
	h.sweep(false)
	if _, kept := h.g.life.get(id); kept || h.box(t, id).State == "ready" {
		t.Fatalf("after the release went through: record kept %v, box %s", kept, h.box(t, id).State)
	}
	if got := events(h.journal(t), id); got != "end" {
		t.Fatalf("the journal says %q of the ended sandbox", got)
	}
}

// TestSweepWaitsForNoSandbox: the sweep sees to each sandbox by itself and
// waits for none: with two sandboxes' releases hanging at the daemon, both in
// flight at once, a later look still ends a third at its timeout.
func TestSweepWaitsForNoSandbox(t *testing.T) {
	setVar(t, &sweepEvery, 10*time.Millisecond)
	h := pausing(t)
	c := h.clock()
	a, _ := h.create(t, `{"timeout":60,"pausedRetentionSeconds":3600}`)
	b, _ := h.create(t, `{"timeout":60,"pausedRetentionSeconds":3600}`)
	third, _ := h.create(t, `{"timeout":120,"pausedRetentionSeconds":3600}`)
	end, last := h.endOf(t, b), h.endOf(t, third)
	h.box(t, third)
	var hanging atomic.Int32
	let := make(chan struct{})
	h.meddle(func(w http.ResponseWriter, r *http.Request, _ http.Handler) bool {
		if strings.HasSuffix(r.URL.Path, "/release") && hanging.Add(1) <= 2 {
			<-let
		}
		return false
	})
	c.set(end)
	ctx, stop := context.WithCancel(context.Background())
	ran := make(chan struct{})
	go func() { h.g.run(ctx); close(ran) }()
	var once sync.Once
	free := func() { once.Do(func() { close(let) }); stop(); <-ran }
	defer free()
	until := func(what string, ok func() bool) {
		t.Helper()
		for wait := time.Now().Add(20 * time.Second); !ok(); time.Sleep(10 * time.Millisecond) {
			if time.Now().After(wait) {
				t.Fatalf("after 20 s it is not so: %s", what)
			}
		}
	}
	until("both sandboxes' releases are in flight at once", func() bool { return hanging.Load() >= 2 })
	c.set(last)
	until("the third sandbox is ended while those two releases hang", func() bool { return h.box(t, third).State != "ready" })
	once.Do(func() { close(let) })
	until("every record is dropped", func() bool { return len(h.g.life.ids()) == 0 })
	free()
	if x, y := h.state(t, a), h.state(t, b); x != "404" || y != "404" {
		t.Fatalf("after the sweeps the sandboxes are %s and %s", x, y)
	}
}

// TestSweepLeavesAHungCall: a look works on one sandbox for sweepWait at
// most: while the daemon is silent on a sandbox's release, a request for the
// sandbox is answered.
func TestSweepLeavesAHungCall(t *testing.T) {
	setVar(t, &sweepWait, 200*time.Millisecond)
	h := pausing(t)
	id, _ := h.create(t, `{"timeout":60,"pausedRetentionSeconds":3600}`)
	end := h.endOf(t, id)
	let := make(chan struct{})
	var once sync.Once
	var asked atomic.Int32
	h.meddle(func(w http.ResponseWriter, r *http.Request, _ http.Handler) bool {
		if !strings.HasSuffix(r.URL.Path, "/release") {
			return false
		}
		asked.Add(1)
		select {
		case <-let:
		case <-r.Context().Done():
		}
		refuse(w)
		return true
	})
	h.clock().set(end)
	defer h.g.sweep(context.Background(), false)() // the look has the sandbox's lock when sweep returns
	defer once.Do(func() { close(let) })
	answer := make(chan *httptest.ResponseRecorder, 1)
	go func() { answer <- h.post(t, "/sandboxes/"+id+"/timeout", `{"timeout":600}`) }()
	select {
	case w := <-answer:
		if w.Code != 404 {
			t.Fatalf("set timeout of a sandbox past its timeout, whose release hangs: %d %s", w.Code, w.Body)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("a request for a sandbox waits for the look whose release of it hangs at the daemon")
	}
	if rec := h.record(id); asked.Load() == 0 || rec.EndedAt != stamp(end) || h.box(t, id).State != "ready" {
		t.Fatalf("the look asked for %d releases; record %+v, box %s", asked.Load(), rec, h.box(t, id).State)
	}
}

// TestPauseNeedsAHeldLease: on a binding whose boxes' leases cannot be
// raised, nothing is paused: a pause is refused, the first and the next, and
// the sandbox runs on, to the timeout it had; a create with autoPause is
// refused and leaves no box. Such a create's box, when the daemon refuses
// its release, is kept as an ended sandbox, which a later sweep releases; it
// is no line of the journal. One
// that repeats the Idempotency-Key of a sandbox handed out before is refused
// too, and that sandbox runs on.
func TestPauseNeedsAHeldLease(t *testing.T) {
	h := newHarnessBug(t, "no-renew")
	h.pauses(t)
	id, token := h.create(t, `{"timeout":60}`)
	lease, _ := parseAt(h.box(t, id).ExpiresAt)
	for _, n := range []string{"a pause", "a second pause"} {
		if w := h.post(t, "/sandboxes/"+id+"/pause", ""); w.Code/100 == 2 || h.state(t, id) != "running" {
			t.Fatalf("%s on a binding that does not renew: %d %s, the sandbox is %s", n, w.Code, w.Body, h.state(t, id))
		}
	}
	if end := h.endOf(t, id); !end.Equal(lease) {
		t.Fatalf("after a refused pause the sandbox ends at %s, want its lease's end %s", stamp(end), stamp(lease))
	}
	if w := h.start(t, id, token); w.Code != 200 {
		t.Fatalf("a command after a refused pause: %d %s", w.Code, w.Body)
	}
	if w := h.post(t, "/sandboxes", `{"autoPause":true,"timeout":60}`); w.Code/100 == 2 {
		t.Fatalf("an autoPause create on a binding that does not renew: %d %s", w.Code, w.Body)
	}
	if got := ids(t, h.do(t, "GET", "/v2/sandboxes", "", keyHdr, nil)); len(got) != 1 || got[0] != id {
		t.Fatalf("after a refused autoPause create the key's sandboxes are %v, want the first only", got)
	}
	if got := h.g.life.ids(); len(got) != 1 || got[0] != id {
		t.Fatalf("the records after the refusals: %v, want the first sandbox's only", got)
	}

	var refusing atomic.Bool
	refusing.Store(true)
	h.meddle(func(w http.ResponseWriter, r *http.Request, _ http.Handler) bool {
		if refusing.Load() && strings.HasSuffix(r.URL.Path, "/release") {
			refuse(w)
			return true
		}
		return false
	})
	if w := h.post(t, "/sandboxes", `{"autoPause":true,"timeout":60}`); w.Code/100 == 2 {
		t.Fatalf("an autoPause create on a binding that does not renew: %d %s", w.Code, w.Body)
	}
	var left string
	for _, s := range h.g.life.ids() {
		if s != id {
			left = s
		}
	}
	if rec := h.record(left); left == "" || rec.EndedAt == "" || h.box(t, left).State != "ready" {
		t.Fatalf("a refused create whose box the daemon would not release: record %+v, want one that says it ended, of a box that is there", rec)
	}
	if got := ids(t, h.do(t, "GET", "/v2/sandboxes", "", keyHdr, nil)); len(got) != 1 || got[0] != id {
		t.Fatalf("the key's sandboxes are %v, want the first only", got)
	}
	refusing.Store(false)
	h.sweep(false)
	if _, kept := h.g.life.get(left); kept || h.box(t, left).State == "ready" {
		t.Fatalf("after a sweep whose release went through: record kept %v, box %s", kept, h.box(t, left).State)
	}
	if es := h.journal(t); len(es) != 0 {
		t.Fatalf("the journal has lines of sandboxes that were not paused or not handed out: %+v", es)
	}

	idem := map[string]string{"X-API-Key": testKey, "Idempotency-Key": "one"}
	w := h.do(t, "POST", "/sandboxes", "", idem, []byte(`{"timeout":60}`))
	var sb map[string]any
	if _ = json.Unmarshal(w.Body.Bytes(), &sb); w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	first, _ := sb["sandboxID"].(string)
	if w := h.do(t, "POST", "/sandboxes", "", idem, []byte(`{"timeout":60,"autoPause":true}`)); w.Code/100 == 2 || h.box(t, first).State != "ready" || h.state(t, first) != "running" {
		t.Fatalf("an autoPause create that repeats the Idempotency-Key of a sandbox handed out before: %d %s; that sandbox is %s, its box %s",
			w.Code, w.Body, h.state(t, first), h.box(t, first).State)
	}
}

// TestTimeoutAfterARefusedPause: a sandbox whose pause was refused, because
// its box's lease could not be raised, is kept with the lease it had. A
// timeout within that lease is set all the same; a longer one raises the
// lease first, and is refused while that fails.
func TestTimeoutAfterARefusedPause(t *testing.T) {
	h := pausing(t)
	c := h.clock()
	id, _ := h.create(t, `{"timeout":60}`)
	var refusing atomic.Bool
	refusing.Store(true)
	h.meddle(func(w http.ResponseWriter, r *http.Request, _ http.Handler) bool {
		if refusing.Load() && strings.HasSuffix(r.URL.Path, "/renew") {
			refuse(w)
			return true
		}
		return false
	})
	if w := h.post(t, "/sandboxes/"+id+"/pause", ""); w.Code/100 == 2 || h.state(t, id) != "running" {
		t.Fatalf("a pause whose raise of the lease is refused: %d %s, the sandbox is %s", w.Code, w.Body, h.state(t, id))
	}
	if left := h.leaseLeft(t, id); left > 61*time.Second {
		t.Fatalf("the box has %v: this test wants the lease as it was", left)
	}
	set := func(secs int) (int, time.Time, time.Time) {
		t.Helper()
		lo := c.now()
		w := h.post(t, "/sandboxes/"+id+"/timeout", fmt.Sprintf(`{"timeout":%d}`, secs))
		return w.Code, lo.Add(time.Duration(secs) * time.Second), c.now().Add(time.Duration(secs) * time.Second)
	}
	code, lo, hi := set(30)
	if code != 204 {
		t.Fatalf("a timeout within the lease, while the lease cannot be raised: %d", code)
	}
	between(t, "the end of the sandbox given 30 s", h.endOf(t, id), lo, hi)
	end := h.endOf(t, id)
	if code, _, _ := set(300); code/100 == 2 || !h.endOf(t, id).Equal(end) {
		t.Fatalf("a timeout past the lease, while the lease cannot be raised: %d, the end moved from %s to %s", code, stamp(end), stamp(h.endOf(t, id)))
	}
	refusing.Store(false)
	if code, lo, hi = set(300); code != 204 {
		t.Fatalf("a timeout past the lease the sandbox was left with: %d", code)
	}
	between(t, "the end of the sandbox given 300 s", h.endOf(t, id), lo, hi)
	if left := h.leaseLeft(t, id); left < 3500*time.Second {
		t.Fatalf("the box has %v, want the rest of the lifetime cap", left)
	}
}

// TestPauseWhoseHoldFailedMidway: a pause is refused when the daemon's
// answer to the raise of the lease is an error, and if the daemon raised the
// lease all the same, the sandbox still ends at the timeout it had.
func TestPauseWhoseHoldFailedMidway(t *testing.T) {
	h := pausing(t)
	c := h.clock()
	id, _ := h.create(t, `{"timeout":60}`)
	end := h.endOf(t, id)
	h.meddle(func(w http.ResponseWriter, r *http.Request, daemon http.Handler) bool {
		if !strings.HasSuffix(r.URL.Path, "/renew") {
			return false
		}
		daemon.ServeHTTP(httptest.NewRecorder(), r)
		refuse(w)
		return true
	})
	if w := h.post(t, "/sandboxes/"+id+"/pause", ""); w.Code/100 == 2 || h.state(t, id) != "running" {
		t.Fatalf("a pause whose raise of the lease answered an error: %d %s, the sandbox is %s", w.Code, w.Body, h.state(t, id))
	}
	if left := h.leaseLeft(t, id); left < 3500*time.Second {
		t.Fatalf("the box has %v: this test wants the lease raised behind the error", left)
	}
	c.set(end)
	h.sweep(false)
	if st := h.state(t, id); st != "404" || h.box(t, id).State == "ready" {
		t.Fatalf("at the timeout it had, the sandbox is %s and its box %s", st, h.box(t, id).State)
	}
}

// TestKeyGone: a kept sandbox whose key has left the keys file is closed at
// its timeout, or at its retention's end when it is paused, and its box and
// record are left. Such records hold back no gateway that starts without
// --pause-nap; with no nap time it counts no pause, and the paused one's
// pause line is written by the gateway that has one, before its end, though
// no sweep of that gateway saw it between its nap time and its end.
func TestKeyGone(t *testing.T) {
	h := pausing(t)
	id, _ := h.create(t, `{"timeout":60,"pausedRetentionSeconds":3600}`)
	end := h.endOf(t, id)
	box := h.box(t, id)
	p, _ := h.create(t, `{"timeout":60,"pausedRetentionSeconds":3600}`)
	if w := h.post(t, "/sandboxes/"+p+"/pause", ""); w.Code != 204 {
		t.Fatalf("pause: %d %s", w.Code, w.Body)
	}
	pausedAt, _ := parseAt(h.record(p).PausedAt)
	h.box(t, p)
	if err := os.WriteFile(h.g.cfg.KeysFile, []byte(testKey2+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	h.g.cfg.Pause, h.g.cfg.NapS = false, 0
	h.restart(t)
	c := h.clock()
	c.set(pausedAt.Add(testNap))
	h.sweep(true)
	target, hid, _ := computeclient.SplitBoxHandle(box.Handle)
	b, err := computeclient.RunTargetStatus(context.Background(), h.owner, target, hid)
	if rec := h.record(id); rec.EndedAt != stamp(end) || err != nil || b.State != "ready" {
		t.Fatalf("a sandbox whose key is gone, past its timeout: record %+v, box %s (%v)", rec, b.State, err)
	}
	if _, why := h.g.life.enter(id, c.now(), func() {}); why != gateEnded {
		t.Fatalf("a request for it: gate %v, want ended", why)
	}
	if rec := h.record(p); rec.Asleep || events(h.journal(t), p) != "" {
		t.Fatalf("a gateway with no nap time counted a pause: asleep %v, journal %q", rec.Asleep, events(h.journal(t), p))
	}
	if _, why := h.g.life.enter(p, c.now(), func() {}); why != gatePaused {
		t.Fatalf("a request for the paused one, before its retention's end: gate %v, want paused", why)
	}
	h.pauses(t)
	c.on(h)
	c.set(pausedAt.Add(time.Hour))
	h.sweep(false)
	if rec := h.record(p); rec.EndedAt != stamp(pausedAt.Add(time.Hour)) || h.box(t, p).State != "ready" {
		t.Fatalf("the paused sandbox whose key is gone, at its retention's end: record %+v, box %s", rec, h.box(t, p).State)
	}
	if es := of(h.journal(t), p); events(es, p) != "pause end" || es[0].At != stamp(pausedAt.Add(testNap)) {
		t.Fatalf("the journal says %+v of it, want its pause at %s and its end", es, stamp(pausedAt.Add(testNap)))
	}
	if _, why := h.g.life.enter(p, c.now(), func() {}); why != gateEnded {
		t.Fatalf("a request for the paused one, past its retention's end: gate %v, want ended", why)
	}
}

// TestPauseWithEnvd: with --envd a pause ends the sandbox's requests in
// flight and closes the gateway's connections to its envd, and nothing asks
// that envd anything while the sandbox is paused: not a request for it, a
// get, its metrics, or a create that repeats its Idempotency-Key. A resume
// asks the envd for its health first, and one whose envd does not answer
// leaves the sandbox paused (503): as of that resume and not asleep, since
// the ask may have woken its box, with a resume line if it was asleep and its
// retention counted on from its first pause. A pause that requires a healthy
// guest is refused when the envd does not answer.
func TestPauseWithEnvd(t *testing.T) {
	setVar(t, &envdIdle, time.Minute) // a connection the pause does not close stays open past this test's waits
	setVar(t, &envdInitWait, envdInitWait)
	h, f := newEnvdHarness(t, "")
	h.pauses(t)
	w := h.do(t, "POST", "/v2/sandboxes", "", map[string]string{"X-API-Key": testKey, "Idempotency-Key": "one"}, []byte(`{"timeout":900}`))
	var sb map[string]any
	if _ = json.Unmarshal(w.Body.Bytes(), &sb); w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	id, token := sb["sandboxID"].(string), sb["envdAccessToken"].(string)

	f.setOn("/health", 500, nil)
	if w := h.post(t, "/sandboxes/"+id+"/pause", `{"requireHealthyGuest":true}`); w.Code != 503 || h.state(t, id) != "running" {
		t.Fatalf("a pause that requires a healthy guest, of one that is not: %d %s", w.Code, w.Body)
	}
	f.setOn("/health", 0, nil)

	lines, cancel := h.stream(t, id, token, "/process.Process/Start", bytes.NewReader(nil))
	line(t, lines, cancel, "one")
	if w := h.do(t, "PUT", "/sandboxes/"+id+"/paused-retention", "", keyHdr, []byte(`{"pausedRetentionSeconds":3600}`)); w.Code != 204 {
		t.Fatalf("paused-retention: %d %s", w.Code, w.Body)
	}
	if w := h.post(t, "/sandboxes/"+id+"/timeout", `{"timeout":900}`); w.Code != 204 {
		t.Fatalf("set timeout: %d %s", w.Code, w.Body)
	}
	select { // a change of the record that is no pause and no end leaves the command be
	case l, open := <-lines:
		t.Fatalf("a paused retention and a timeout, set for a kept sandbox, ended its command in flight: %q, open %v", l, open)
	case <-time.After(time.Second):
	}
	if w := h.post(t, "/sandboxes/"+id+"/pause", `{"requireHealthyGuest":true}`); w.Code != 204 {
		t.Fatalf("pause: %d %s", w.Code, w.Body)
	}
	select {
	case l, open := <-lines:
		if open {
			t.Fatalf("the command in flight went on past the pause: %q", l)
		}
	case <-time.After(10 * time.Second):
		cancel()
		t.Fatal("the command in flight did not end at the pause")
	}
	f.closed(t, "after the pause")

	asked := len(f.seen())
	if w := h.do(t, "GET", "/envs", "", envdHdr(id, token), nil); w.Code != 502 || !strings.Contains(w.Body.String(), "is paused") {
		t.Fatalf("a request for a paused sandbox: %d %s", w.Code, w.Body)
	}
	if w := h.do(t, "GET", "/sandboxes/"+id+"/metrics", "", keyHdr, nil); w.Code != 200 || strings.TrimSpace(w.Body.String()) != "[]" {
		t.Fatalf("a paused sandbox's metrics: %d %s", w.Code, w.Body)
	}
	w = h.do(t, "POST", "/v2/sandboxes", "", map[string]string{"X-API-Key": testKey, "Idempotency-Key": "one"}, []byte(`{"timeout":900}`))
	if _ = json.Unmarshal(w.Body.Bytes(), &sb); w.Code != 201 || sb["sandboxID"] != id {
		t.Fatalf("a create that repeats the paused sandbox's Idempotency-Key: %d %s", w.Code, w.Body)
	}
	h.restart(t) // a gateway that does not know the envd's version would ask for it
	if st := h.state(t, id); st != "paused" {
		t.Fatalf("after a restart the sandbox is %s", st)
	}
	if n := len(f.seen()); n != asked {
		t.Fatalf("the paused sandbox's envd was asked %d things: %+v", n-asked, f.seen()[asked:])
	}

	c := h.clock()
	first := h.record(id).PausedAt
	c.forward(testNap)
	h.sweep(false)
	if got := events(h.journal(t), id); got != "pause" || !h.record(id).Asleep {
		t.Fatalf("paused for the nap time, the journal says %q of the sandbox, asleep %v", got, h.record(id).Asleep)
	}
	f.setOn("/health", 500, nil)
	envdInitWait = 300 * time.Millisecond
	lo := c.now()
	if w := h.post(t, "/sandboxes/"+id+"/connect", `{"timeout":60}`); w.Code != 503 || h.state(t, id) != "paused" {
		t.Fatalf("a resume of a sandbox whose envd does not answer: %d %s", w.Code, w.Body)
	}
	hi := c.now()
	rec := h.record(id)
	at, _ := parseAt(rec.PausedAt)
	between(t, "the pause of a sandbox whose resume failed", at, lo, hi)
	from, _ := parseAt(first)
	if over, _ := rec.retentionEnd(); rec.Asleep || !over.Equal(from.Add(time.Hour)) {
		t.Fatalf("a sandbox whose resume failed: asleep %v, retention over at %s, want not asleep and an hour from its first pause, %s",
			rec.Asleep, stamp(over), stamp(from.Add(time.Hour)))
	}
	es := of(h.journal(t), id)
	if events(es, id) != "pause resume" {
		t.Fatalf("the journal says %q of a sleeping sandbox whose resume failed", events(es, id))
	}
	at, _ = parseAt(es[1].At)
	between(t, "the resume line of a resume that failed", at, lo, hi)
	if w := h.post(t, "/sandboxes/"+id+"/connect", `{"timeout":60}`); w.Code != 503 {
		t.Fatalf("a second resume of a sandbox whose envd does not answer: %d %s", w.Code, w.Body)
	}
	if over, _ := h.record(id).retentionEnd(); !over.Equal(from.Add(time.Hour)) {
		t.Fatalf("after a second resume that failed the retention is over at %s, want an hour from the first pause, %s", stamp(over), stamp(from.Add(time.Hour)))
	}
	f.setOn("/health", 0, nil)
	asked = len(f.calls())
	if w := h.post(t, "/sandboxes/"+id+"/connect", `{"timeout":60}`); w.Code != 201 {
		t.Fatalf("connect: %d %s", w.Code, w.Body)
	}
	if got := f.calls()[asked:]; len(got) == 0 || got[0].uri != "/health" {
		t.Fatalf("a resume asked the envd %+v, want its health first", got)
	}
	if got := events(h.journal(t), id); got != "pause resume" || h.record(id).RetainFrom != "" {
		t.Fatalf("after the resume of a sandbox that was not asleep the journal says %q, and its retention counts from %q", got, h.record(id).RetainFrom)
	}
	if w := h.do(t, "GET", "/envs", "", envdHdr(id, token), nil); w.Code != 200 {
		t.Fatalf("a request after the resume: %d %s", w.Code, w.Body)
	}

	// A resume that fails within the nap time of the retention's end: the
	// sandbox is not asleep again before it ends, so no pause line follows its
	// end. The clock goes back first, so that the retention ends within the
	// box's lease.
	c.forward(-50 * time.Minute)
	if w := h.post(t, "/sandboxes/"+id+"/pause", ""); w.Code != 204 {
		t.Fatalf("a second pause: %d %s", w.Code, w.Body)
	}
	from, _ = parseAt(h.record(id).PausedAt)
	c.set(from.Add(time.Hour - 10*time.Second))
	f.setOn("/health", 500, nil)
	if w := h.post(t, "/sandboxes/"+id+"/connect", `{"timeout":60}`); w.Code != 503 {
		t.Fatalf("a resume of a sandbox whose envd does not answer, 10 s before its retention's end: %d %s", w.Code, w.Body)
	}
	c.set(from.Add(time.Hour + 2*testNap))
	h.sweep(false)
	es = of(h.journal(t), id)
	if events(es, id) != "pause resume pause resume end" || es[4].At != stamp(from.Add(time.Hour)) {
		t.Fatalf("the journal says %+v of it, want its last line to be its end at %s", es, stamp(from.Add(time.Hour)))
	}
}

// TestDueWhileARouteWaits: what comes due while a pause or a resume waits
// for the sandbox's envd is done before the route's own change. A sandbox at
// the timeout that kills it is ended (404), not paused; one at the timeout
// that pauses it is paused as of that timeout; a paused one whose retention
// ended is ended, not resumed. A resume's journal line says when the resume
// began, not when the sandbox's envd answered.
func TestDueWhileARouteWaits(t *testing.T) {
	h, f := newEnvdHarness(t, "")
	h.pauses(t)
	c := h.clock()
	kill, _ := h.create(t, `{"timeout":60,"pausedRetentionSeconds":3600}`)
	auto, _ := h.create(t, `{"timeout":120,"autoPause":true}`)
	kept, _ := h.create(t, `{"timeout":180,"pausedRetentionSeconds":3600}`)
	h.box(t, kill)
	h.box(t, kept)
	if w := h.post(t, "/sandboxes/"+kept+"/pause", ""); w.Code != 204 {
		t.Fatalf("pause: %d %s", w.Code, w.Body)
	}
	pausedAt, _ := parseAt(h.record(kept).PausedAt)
	// slow sends one POST whose ask of envd's health waits, moves the clock
	// to at while it does, and lets envd answer.
	slow := func(path, body string, at time.Time) *httptest.ResponseRecorder {
		t.Helper()
		hold := make(chan struct{})
		f.setOn("/health", 0, hold)
		asked := len(f.calls())
		done := make(chan *httptest.ResponseRecorder, 1)
		go func() { done <- h.post(t, path, body) }()
		for wait := time.Now().Add(20 * time.Second); len(f.calls()) == asked; time.Sleep(10 * time.Millisecond) {
			if time.Now().After(wait) {
				close(hold)
				t.Fatalf("POST %s did not ask the sandbox's envd for its health", path)
			}
		}
		c.set(at)
		close(hold)
		select {
		case w := <-done:
			f.setOn("/health", 0, nil)
			return w
		case <-time.After(20 * time.Second):
			t.Fatalf("POST %s did not answer once the sandbox's envd had", path)
			return nil
		}
	}
	end := h.endOf(t, kill)
	if w := slow("/sandboxes/"+kill+"/pause", `{"requireHealthyGuest":true}`, end); w.Code != 404 || h.box(t, kill).State == "ready" {
		t.Fatalf("a pause during which the sandbox came to the timeout that kills it: %d %s, box %s", w.Code, w.Body, h.box(t, kill).State)
	}
	if es := of(h.journal(t), kill); events(es, kill) != "end" || es[0].At != stamp(end) {
		t.Fatalf("the journal says %+v of it, want its end at %s", es, stamp(end))
	}
	end = h.endOf(t, auto)
	if w := slow("/sandboxes/"+auto+"/pause", `{"requireHealthyGuest":true}`, end); w.Code != 204 || h.record(auto).PausedAt != stamp(end) {
		t.Fatalf("a pause during which the sandbox came to the timeout that pauses it: %d %s, paused at %s, want %s",
			w.Code, w.Body, h.record(auto).PausedAt, stamp(end))
	}
	woke := end.Add(testNap)
	c.set(woke)
	if w := slow("/sandboxes/"+auto+"/connect", `{"timeout":60}`, woke.Add(10*time.Minute)); w.Code != 201 {
		t.Fatalf("a resume whose envd answered ten minutes on: %d %s", w.Code, w.Body)
	}
	es := of(h.journal(t), auto)
	if events(es, auto) != "pause resume" {
		t.Fatalf("the journal says %+v of the sandbox resumed past the nap time", es)
	}
	at, _ := parseAt(es[1].At)
	between(t, "the resume line's time, of a resume that began at the first and ended ten minutes on", at, woke, woke.Add(5*time.Minute))
	between(t, "the timeout of a resume for 60 s whose envd answered ten minutes on", h.endOf(t, auto), woke.Add(11*time.Minute), woke.Add(16*time.Minute))
	over := pausedAt.Add(time.Hour)
	if w := slow("/sandboxes/"+kept+"/connect", `{"timeout":60}`, over); w.Code != 404 || h.box(t, kept).State == "ready" {
		t.Fatalf("a resume during which the sandbox's retention ended: %d %s, box %s", w.Code, w.Body, h.box(t, kept).State)
	}
	if es := of(h.journal(t), kept); events(es, kept) != "pause end" || es[1].At != stamp(over) {
		t.Fatalf("the journal says %+v of it, want its pause and its end at %s", es, stamp(over))
	}
}

// TestServePauseFlags: the serving command hands --pause-nap and --key-kept
// to the gateway, which refuses what it cannot serve. A certificate that is
// not there ends the run whose flags the gateway takes, before it listens.
func TestServePauseFlags(t *testing.T) {
	h := newHarness(t)
	for _, c := range []struct {
		says  string
		flags []string
	}{
		{"--pause-nap is", []string{"--pause-nap", "3601"}},
		{"--key-kept is", []string{"--pause-nap", "60", "--key-sandboxes", "2", "--key-kept", "1"}},
		{"--key-kept is", []string{"--pause-nap", "60", "--key-kept", "500"}},
		{"--key-kept is", []string{"--pause-nap", "60", "--key-kept", "-1"}},
		{"no-cert", []string{"--pause-nap", "60", "--key-kept", "499"}},
		{"no-cert", []string{"--pause-nap", "60", "--key-sandboxes", "2", "--key-kept", "3"}},
		{"no-cert", []string{"--pause-nap", "60", "--key-sandboxes", "2", "--key-kept", "2"}},
		{"no-cert", []string{"--pause-nap", "3600"}},
	} {
		var code int
		said := stderrOf(t, func() {
			code = serve(append(c.flags, "--tls-cert", filepath.Join(h.home, "no-cert"), "--tls-key", filepath.Join(h.home, "no-key")), h.dial)
		})
		if code != 1 || !strings.Contains(said, c.says) {
			t.Fatalf("%v: exit %d, %q, want it to say %q", c.flags, code, said, c.says)
		}
	}
}

// TestServeSweeps: the serving command's gateway looks for what is due by
// itself: with no request for either, a kept sandbox past its timeout is
// ended, and the record of one whose box has ended is dropped.
func TestServeSweeps(t *testing.T) {
	setVar(t, &sweepEvery, 10*time.Millisecond)
	h := pausing(t)
	id, _ := h.create(t, `{"timeout":60}`)
	gone, _ := h.create(t, `{"timeout":60}`)
	box, left := h.box(t, id), h.box(t, gone)
	target, hid, _ := computeclient.SplitBoxHandle(left.Handle)
	if _, err := computeclient.ReleaseRunTarget(context.Background(), h.owner, target, hid); err != nil {
		t.Fatal(err)
	}
	key := h.g.keys[0].name
	recs, err := json.Marshal(map[string]lifeRecord{
		id:   {Handle: box.Handle, Key: key, OnTimeout: onKill, EndAt: stamp(time.Now().Add(-time.Second))},
		gone: {Handle: left.Handle, Key: key, OnTimeout: onKill, EndAt: stamp(time.Now().Add(time.Hour))},
	})
	if err != nil {
		t.Fatal(err)
	}
	// records is how many the file on disk holds, -1 when it does not read.
	records := func() int {
		var m map[string]lifeRecord
		if b, err := os.ReadFile(h.statePath("lifecycle.json")); err != nil || json.Unmarshal(b, &m) != nil {
			return -1
		}
		return len(m)
	}
	if err := os.WriteFile(h.statePath("lifecycle.json"), recs, 0o600); err != nil {
		t.Fatal(err)
	}
	// The command stops at a SIGTERM, which this test takes too: one sent
	// before the command listens for it ends nothing.
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	defer signal.Stop(sig)
	self, err := os.FindProcess(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	var ended bool
	var code int
	said := stderrOf(t, func() {
		go func() { done <- serve([]string{"--addr", "127.0.0.1:0", "--pause-nap", "60"}, h.dial) }()
		for wait := time.Now().Add(20 * time.Second); !ended && time.Now().Before(wait); time.Sleep(10 * time.Millisecond) {
			select {
			case code = <-done:
				done <- code
				return
			default:
			}
			ended = h.box(t, id).State != "ready" && records() == 0
		}
		code = -1 // the command did not return
		for wait := time.Now().Add(20 * time.Second); time.Now().Before(wait); {
			_ = self.Signal(syscall.SIGTERM)
			select { // this test's copy: no signal is on its way when the test stops taking them
			case <-sig:
			case <-time.After(5 * time.Second):
			}
			select {
			case code = <-done:
				return
			case <-time.After(50 * time.Millisecond):
			}
		}
	})
	if !ended || code != 0 {
		t.Fatalf("the serving gateway ended the sandbox past its timeout and dropped both records: %v (box %s, %d records), exit %d, %q",
			ended, h.box(t, id).State, records(), code, said)
	}
}
