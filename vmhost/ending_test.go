package vmhost

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// endingBox is a binding with one slot whose deletes fail until works is
// called, and a ready box on it.
func endingBox(t *testing.T, args map[string]any) (m map[string]string, handle string, works func()) {
	t.Helper()
	oldRelease, oldPace := releaseFor, sweepEndPace
	releaseFor, sweepEndPace = time.Second, 0
	t.Cleanup(func() { releaseFor, sweepEndPace = oldRelease, oldPace })
	m = fakePersistBox(t) // one Linux slot
	fails := filepath.Join(m["state_dir"], fakeDeleteFails)
	t.Cleanup(func() { os.Remove(fails) }) // before the binding's own cleanup waits for the supervisors
	if args["request_id"] == nil {
		args["request_id"] = "k1"
	}
	a, err := call(t, m, "acquire", "", args)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(fails, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	return m, a["handle"].(string), func() { os.Remove(fails) }
}

func boxRecord(t *testing.T, m map[string]string, handle string) record {
	t.Helper()
	r, err := (store{m["state_dir"]}).load(handle[strings.LastIndex(handle, "/")+1:])
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func stateOf(t *testing.T, m map[string]string, handle string) string {
	t.Helper()
	s, err := call(t, m, "status", handle, nil)
	if err != nil {
		t.Fatal(err)
	}
	return s["state"].(string)
}

func waitEnd(t *testing.T, m map[string]string, handle, want string) {
	t.Helper()
	got := ""
	for by := time.Now().Add(20 * time.Second); time.Now().Before(by); time.Sleep(50 * time.Millisecond) {
		if got = stateOf(t, m, handle); got == want {
			return
		}
	}
	t.Fatalf("%s is %q, never %s", handle, got, want)
}

func fakeVMUp(m map[string]string, r record) bool {
	return dirLayer{filepath.Join(m["state_dir"], "fakevms")}.running(r.VM)
}

// While the delete fails, release fails (retryable), no verb reports the end,
// and the slot stays taken; repeated once the delete works it succeeds, its
// spend counted to the first request.
func TestReleaseFailsUntilTheBoxIsGone(t *testing.T) {
	m, h, works := endingBox(t, map[string]any{"ttl_s": 120})
	for range 2 {
		if rel, err := call(t, m, "release", h, nil); code(err) != "unavailable" {
			t.Fatalf("release while the box cannot be deleted: %v %v, want unavailable", rel, err)
		}
	}
	r := boxRecord(t, m, h)
	if !fakeVMUp(m, r) {
		t.Fatal("the fake box is down: the test proves nothing")
	}
	if s := stateOf(t, m, h); s != stReady {
		t.Errorf("status of a box still running: %s", s)
	}
	if l, err := call(t, m, "list", "", nil); err != nil || l["handles"].([]any)[0].(map[string]any)["state"] != stReady {
		t.Errorf("list: %v %v", l, err)
	}
	if _, err := call(t, m, "exec", h, map[string]any{"argv": []string{"true"}}); code(err) != "conflict" {
		t.Errorf("exec in a box being ended: %v", err)
	}
	if _, err := call(t, m, "renew", h, map[string]any{"ttl_s": 60}); code(err) != "conflict" { // what the daemon's sweep reads as ended
		t.Errorf("renew of a box being ended: %v", err)
	}
	if _, err := call(t, m, "acquire", "", map[string]any{"request_id": "k2", "ttl_s": 60}); code(err) != "unavailable" {
		t.Errorf("an acquire in the slot of a box still running: %v", err)
	}
	time.Sleep(1500 * time.Millisecond)
	works()
	rel, err := call(t, m, "release", h, nil)
	if err != nil || rel["released"] != true {
		t.Fatalf("release once the delete works: %v %v", rel, err)
	}
	if fakeVMUp(m, r) {
		t.Error("released, and the box still runs")
	}
	if s := stateOf(t, m, h); s != stReleased {
		t.Errorf("status after the release: %s", s)
	}
	if got := boxRecord(t, m, h); !got.End.Equal(r.End) {
		t.Errorf("the end moved from %s to %s while the delete was slow", r.End, got.End)
	}
	if rel, err := call(t, m, "release", h, nil); err != nil || rel["released"] != false {
		t.Errorf("release of a box already gone: %v %v", rel, err)
	}
	if _, err := call(t, m, "acquire", "", map[string]any{"request_id": "k3", "ttl_s": 5}); err != nil {
		t.Errorf("an acquire once the slot is free: %v", err)
	}
}

// With no second call, the supervisor deletes the box once it can.
func TestSupervisorKeepsDeletingAReleasedBox(t *testing.T) {
	m, h, works := endingBox(t, map[string]any{"ttl_s": 120})
	if _, err := call(t, m, "release", h, nil); code(err) != "unavailable" {
		t.Fatalf("release: %v", err)
	}
	works()
	r := boxRecord(t, m, h)
	for by := time.Now().Add(20 * time.Second); boxRecord(t, m, h).Ending; time.Sleep(50 * time.Millisecond) { // no verb: nothing sweeps
		if time.Now().After(by) {
			t.Fatal("the supervisor did not delete the box")
		}
	}
	if fakeVMUp(m, r) {
		t.Error("recorded gone, and it runs")
	}
}

// The supervisor dies between the mark and the delete: the sweep takes over.
func TestSweepDeletesWhatACrashLeft(t *testing.T) {
	m, h, works := endingBox(t, map[string]any{"ttl_s": 120})
	if _, err := call(t, m, "release", h, nil); code(err) != "unavailable" {
		t.Fatalf("release: %v", err)
	}
	r := boxRecord(t, m, h)
	_ = syscall.Kill(r.Supervisor, syscall.SIGKILL)
	_, _ = syscall.Wait4(r.Supervisor, nil, 0, nil)
	if s := stateOf(t, m, h); s != stReady {
		t.Fatalf("a sweep that could not delete the box: %s", s)
	}
	works()
	waitEnd(t, m, h, stReleased)
	if fakeVMUp(m, r) {
		t.Error("released, and it runs")
	}
}

// An expired box is not reported expired while it runs, and its end is its deadline's.
func TestExpiryWaitsForTheBoxToGo(t *testing.T) {
	m, h, works := endingBox(t, map[string]any{"ttl_s": 2})
	time.Sleep(4 * time.Second)
	if s := stateOf(t, m, h); s != stReady {
		t.Fatalf("a box past its lease that still runs: %s", s)
	}
	works()
	waitEnd(t, m, h, stExpired)
	if r := boxRecord(t, m, h); r.End.Sub(r.Deadline) > time.Second+500*time.Millisecond {
		t.Errorf("ended %s after its deadline: the slow delete counted", r.End.Sub(r.Deadline))
	}
}

// Released while it boots: release waits for the supervisor, which may still
// be making the VM, and leaves none.
func TestReleaseWhileStarting(t *testing.T) {
	m := fakePersistBox(t)
	if err := os.WriteFile(filepath.Join(m["state_dir"], fakeBootMs), []byte("1500"), 0o600); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = call(t, m, "acquire", "", map[string]any{"request_id": "k1", "ttl_s": 60})
	}()
	var r record
	for by := time.Now().Add(10 * time.Second); r.Supervisor == 0; time.Sleep(10 * time.Millisecond) {
		if rs := (store{m["state_dir"]}).all(); len(rs) == 1 {
			r = rs[0]
		}
		if time.Now().After(by) {
			t.Fatal("no box is starting")
		}
	}
	if rel, err := call(t, m, "release", r.Handle, nil); err != nil || rel["released"] != true {
		t.Fatalf("release: %v %v", rel, err)
	}
	if _, err := os.Stat(filepath.Join(m["state_dir"], "fakevms", r.VM)); !os.IsNotExist(err) {
		t.Errorf("a VM is left: %v", err)
	}
	<-done
}

// The box went by hand: nothing to delete is a release.
func TestReleaseOfABoxAlreadyGone(t *testing.T) {
	m, h, works := endingBox(t, map[string]any{"ttl_s": 120})
	works()
	r := boxRecord(t, m, h)
	dirLayer{filepath.Join(m["state_dir"], "fakevms")}.Destroy(r.VM, 0, time.Now().Add(destroyFor))
	if _, err := call(t, m, "release", h, nil); err != nil {
		t.Fatal(err)
	}
	if s := stateOf(t, m, h); s != stReleased && s != stLost {
		t.Errorf("state %s", s)
	}
}

// crashedRelease is endingBox's box released with its delete failing, its
// supervisor killed: only sweeps are left to delete it.
func crashedRelease(t *testing.T) (m map[string]string, handle string, works func()) {
	t.Helper()
	m, h, works := endingBox(t, map[string]any{"ttl_s": 120})
	if _, err := call(t, m, "release", h, nil); code(err) != "unavailable" {
		t.Fatalf("release: %v", err)
	}
	r := boxRecord(t, m, h)
	_ = syscall.Kill(r.Supervisor, syscall.SIGKILL)
	_, _ = syscall.Wait4(r.Supervisor, nil, 0, nil)
	return m, h, works
}

// A runtime that never comes back does not hold a record for ever, and the
// time is counted from the first try that failed: a box that ended long ago
// is still tried first.
func TestEndingGivesUpAfterTheRecordsKeep(t *testing.T) {
	m, h, _ := crashedRelease(t)
	st, id := store{m["state_dir"]}, boxRecord(t, m, h).ID
	set := func(f func(*record)) {
		if _, err := st.update(id, func(r *record) error { f(r); return nil }); err != nil {
			t.Fatal(err)
		}
	}
	long := time.Now().Add(-keepFor - time.Hour)
	set(func(r *record) { r.End, r.EndTried = long, time.Time{} })
	if s := stateOf(t, m, h); s != stReady {
		t.Fatalf("a running box that ended long ago is %s with no try that failed for so long", s)
	}
	set(func(r *record) { r.EndFails = long })
	if s, err := call(t, m, "status", h, nil); err == nil && s["state"] != stReleased {
		t.Errorf("still held after a week of tries: %v", s)
	}
}

// A kept box that cannot be powered off is being stopped, not deleted: the
// lender's list says so, and offers to give it up only once the tries have
// failed for long.
func TestStoppingBoxIsNotOneToGiveUp(t *testing.T) {
	m, h, works := endingBox(t, map[string]any{"ttl_s": 120, "persist": true})
	if _, err := call(t, m, "stop", h, nil); code(err) != "unavailable" {
		t.Fatalf("stop: %v", err)
	}
	r := boxRecord(t, m, h)
	for _, c := range []struct {
		after  time.Duration
		offers bool
	}{{0, false}, {movedFor + time.Minute, true}} {
		if c.after > 0 { // what the list counts its time to stands still at its supervisor's death
			_ = syscall.Kill(r.Supervisor, syscall.SIGKILL)
			_, _ = syscall.Wait4(r.Supervisor, nil, 0, nil)
		}
		if _, err := (store{m["state_dir"]}).update(r.ID, func(r *record) error {
			r.Deadline = r.Deadline.Add(-c.after)
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		js, err := StuckJobs(m["state_dir"], time.Now())
		if err != nil || len(js) != 1 || !strings.Contains(js[0].Stuck, "is not off yet") || strings.Contains(js[0].Stuck, "deleted") ||
			strings.Contains(js[0].Stuck, "host gone --state-dir "+m["state_dir"]+" "+h) != c.offers {
			t.Errorf("the lender's list after %s: %+v %v", c.after, js, err)
		}
	}
	works()
	waitEnd(t, m, h, stStopped)
}

// The lender gives up by hand a box that has ended, never one that has not,
// and is told that this stopped nothing; its supervisor then ends too.
func TestHostGoneGivesUpAnEndingBox(t *testing.T) {
	m, h, _ := endingBox(t, map[string]any{"ttl_s": 120})
	if n, out := hostGone(m, h); n != 1 || !strings.Contains(out, "is ready") {
		t.Fatalf("a live box: %d %s", n, out)
	}
	if n, out := hostGone(m, "box:t/r00000000dead"); n != 1 || !strings.Contains(out, "no box") {
		t.Errorf("an unknown box: %d %s", n, out)
	}
	if _, err := call(t, m, "release", h, nil); code(err) != "unavailable" {
		t.Fatalf("release: %v", err)
	}
	r := boxRecord(t, m, h)
	if n, out := hostGone(m, h); n != 0 || !strings.Contains(out, "stopped nothing") || !strings.Contains(out, r.VM) {
		t.Fatalf("an ending box: %d %s", n, out)
	}
	if s := stateOf(t, m, h); s != stReleased {
		t.Errorf("state %s", s)
	}
	for by := time.Now().Add(20 * time.Second); boxRecord(t, m, h).Finished != r.Starts+1; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(by) {
			t.Fatal("its supervisor tries on")
		}
	}
}

// hostGone is `potluck-driver-tart host gone` on m's state directory: its exit and output.
func hostGone(m map[string]string, handle string) (int, string) {
	var out, errs strings.Builder
	n := hostCmd([]string{"gone", "--state-dir", m["state_dir"], handle}, nil, &out, &errs)
	return n, out.String() + errs.String()
}

// A cancelled acquire stays cancelled while its box is being deleted: no
// handle to a box already ended is answered.
func TestCancelStandsWhileItsBoxIsDeleted(t *testing.T) {
	m := fakePersistBox(t)
	old := releaseFor
	releaseFor = time.Second
	t.Cleanup(func() { releaseFor = old })
	if err := os.WriteFile(filepath.Join(m["state_dir"], fakeBootMs), []byte("1500"), 0o600); err != nil {
		t.Fatal(err)
	}
	fails := filepath.Join(m["state_dir"], fakeDeleteFails)
	if err := os.WriteFile(fails, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(fails) })
	type ans struct {
		a   map[string]any
		err error
	}
	done := make(chan ans, 1)
	go func() {
		a, err := call(t, m, "acquire", "", map[string]any{"request_id": "k1", "ttl_s": 60})
		done <- ans{a, err}
	}()
	for by := time.Now().Add(10 * time.Second); len((store{m["state_dir"]}).all()) == 0; time.Sleep(10 * time.Millisecond) {
		if time.Now().After(by) {
			t.Fatal("no box is starting")
		}
	}
	if c, err := call(t, m, "cancel", "", map[string]any{"request_id": "k1"}); err != nil || c["cancelled"] != true {
		t.Fatalf("cancel: %v %v", c, err)
	}
	if got := <-done; code(got.err) != "conflict" {
		t.Fatalf("the cancelled acquire answered %v %v, want conflict", got.a, got.err)
	}
	if p, err := call(t, m, "progress", "", map[string]any{"request_id": "k1"}); err != nil || p["state"] != "cancelled" {
		t.Errorf("progress: %v %v", p, err)
	}
	os.Remove(fails)
	for by := time.Now().Add(20 * time.Second); ; time.Sleep(50 * time.Millisecond) { // no verb: its supervisor
		if vs, _ := (dirLayer{filepath.Join(m["state_dir"], "fakevms")}).List(); len(vs) == 0 {
			return
		}
		if time.Now().After(by) {
			t.Fatal("the cancelled box was never deleted")
		}
	}
}

// A run that finished says so with its exit though its VM is not deleted yet;
// the VM still holds its slot, and release waits for it.
func TestFinishedRunAnswersItsExitBeforeItsVMIsGone(t *testing.T) {
	_, repo, m := fakeBinding(t, "img")
	m["target"], m["linux_slots"] = "t", "1"
	old := releaseFor
	releaseFor = time.Second
	t.Cleanup(func() { releaseFor = old })
	fails := filepath.Join(m["state_dir"], fakeDeleteFails)
	if err := os.WriteFile(fails, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(fails) })
	args := map[string]any{"request_id": "a", "ttl_s": 60, "ref": "main", "commit": repo.Commit, "script": "probe.sh", "args": []string{"exit", "3"}}
	a, err := call(t, m, "acquire", "", args)
	if err != nil {
		t.Fatal(err)
	}
	h := a["handle"].(string)
	if s := waitState(t, m, h, stEnded); s["exit"] != 3.0 {
		t.Errorf("status of the finished run: %v, want exit 3", s)
	}
	if !boxRecord(t, m, h).Ending {
		t.Fatal("its VM is gone: the test proves nothing")
	}
	if js, err := Jobs(m["state_dir"], time.Now()); err != nil || len(js) != 1 || js[0].State != stEnded || js[0].Exit == nil || js[0].Running() {
		t.Errorf("jobs: %+v %v", js, err)
	}
	args["request_id"] = "b"
	if _, err := call(t, m, "acquire", "", args); code(err) != "unavailable" {
		t.Errorf("an acquire in the slot of a VM still there: %v", err)
	}
	if rel, err := call(t, m, "release", h, nil); code(err) != "unavailable" {
		t.Errorf("release: %v %v", rel, err)
	}
	os.Remove(fails)
	if rel, err := call(t, m, "release", h, nil); err != nil || rel["released"] != false || rel["exit"] != 3.0 {
		t.Errorf("release once it is gone: %v %v", rel, err)
	}
}

// Every box still ending gives the time it ended as expires_at, so a daemon
// asks how it ended, and is told a spend that stands still.
func TestEndingBoxTellsItsEndAndAStandingSpend(t *testing.T) {
	m, h, works := endingBox(t, map[string]any{"ttl_s": 3600})
	if _, err := call(t, m, "release", h, nil); code(err) != "unavailable" {
		t.Fatalf("release: %v", err)
	}
	spend := func() (string, map[string]any) {
		s, err := call(t, m, "status", h, nil)
		if err != nil {
			t.Fatal(err)
		}
		return fmt.Sprint(s["spend"]), s
	}
	was, s := spend()
	if exp, err := time.Parse(time.RFC3339Nano, s["expires_at"].(string)); err != nil || !exp.Equal(boxRecord(t, m, h).End) {
		t.Errorf("expires_at %v, want its end %s", s["expires_at"], boxRecord(t, m, h).End)
	}
	time.Sleep(1200 * time.Millisecond)
	if now, _ := spend(); now != was {
		t.Errorf("the spend went from %s to %s during the delete", was, now)
	}
	works()
	rel, err := call(t, m, "release", h, nil)
	if err != nil {
		t.Fatal(err)
	}
	if now, _ := spend(); now != was || fmt.Sprint(rel["spend"]) != was {
		t.Errorf("after the delete: release %v, status %s, want %s", rel["spend"], now, was)
	}
}

// hangLayer's deletes hang for the time they are given, but for one VM's.
type hangLayer struct {
	vmLayer
	good  string
	tried map[string]int
}

func (l hangLayer) List() ([]vmInfo, error) { return nil, nil }
func (l hangLayer) Destroy(vm string, _ int, until time.Time) error {
	l.tried[vm]++
	if vm == l.good {
		return nil
	}
	time.Sleep(time.Until(until))
	return errors.New("no answer")
}

// Many boxes whose deletes hang bound a sweep, and do not keep it from a box
// that can be deleted.
func TestSweepIsBoundedOverManyEndingBoxes(t *testing.T) {
	st := store{t.TempDir()} // no supervisor starts here
	if err := os.MkdirAll(filepath.Join(st.dir, "runs"), 0o700); err != nil {
		t.Fatal(err)
	}
	const n = 20
	l := hangLayer{good: fmt.Sprintf("vm%02d", n-1), tried: map[string]int{}}
	oldPace, oldFor, oldTry := sweepEndPace, sweepEndFor, sweepTryFor
	sweepEndPace, sweepEndFor, sweepTryFor = time.Minute, 500*time.Millisecond, 200*time.Millisecond
	t.Cleanup(func() { sweepEndPace, sweepEndFor, sweepTryFor = oldPace, oldFor, oldTry })
	for i := range n {
		r := record{ID: fmt.Sprintf("r%012d", i), Handle: fmt.Sprintf("box:t/r%012d", i), Kind: "box", Target: "t", VM: fmt.Sprintf("vm%02d", i),
			State: stReleased, Ending: true, Start: time.Now().Add(-time.Hour), End: time.Now().Add(-time.Minute)}
		if err := st.save(r); err != nil {
			t.Fatal(err)
		}
	}
	d := &drv{cfg: config{Target: "t", Kind: "box", StateDir: st.dir}, st: st, vm: l, began: time.Now()}
	passes := 0
	for ; passes < n && l.tried[l.good] == 0; passes++ {
		began := time.Now()
		if err := d.sweep(); err != nil {
			t.Fatal(err)
		}
		if took := time.Since(began); took > 2*time.Second {
			t.Fatalf("a sweep took %s", took)
		}
	}
	if r, err := st.load(fmt.Sprintf("r%012d", n-1)); err != nil || r.Ending {
		t.Errorf("after %d sweeps the box that can be deleted is still ending: %v", passes, err)
	}
	if passes > n/2 {
		t.Errorf("it took %d sweeps to reach it", passes)
	}
	for vm, k := range l.tried {
		if k > 1 {
			t.Errorf("%s was tried %d times before the others had a turn", vm, k)
		}
	}
}

// A supervisor's time to delete is one time, though finish runs twice.
func TestFinishStopsAtItsTime(t *testing.T) {
	old := finishFor
	finishFor = 1500 * time.Millisecond
	t.Cleanup(func() { finishFor = old })
	st := store{t.TempDir()} // no supervisor starts here
	if err := os.MkdirAll(filepath.Join(st.dir, "runs"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := record{ID: "r0123456789ab", VM: "vm", State: stReleased, Ending: true, End: time.Now()}
	if err := st.save(r); err != nil {
		t.Fatal(err)
	}
	s := &sup{st: st, vm: failLayer{}, id: r.ID, name: "vm", made: true, log: io.Discard}
	began := time.Now()
	s.finish(false)
	first := time.Since(began)
	s.finish(true)
	if again := time.Since(began) - first; s.ended || again > time.Second {
		t.Errorf("the second finish went on for %s after the first's %s", again, first)
	}
}

type failLayer struct{ vmLayer }

func (failLayer) Destroy(string, int, time.Time) error { return errors.New("no") }

// movedEngine is a box that ended on an engine whose socket is gone, its
// binding's CLI now selecting another engine.
func movedEngine(t *testing.T, engineID string) (m map[string]string, st store, r record) {
	t.Helper()
	m, dir, h, _ := ociBox(t)
	_ = dir
	st = store{m["state_dir"]}
	r = boxRecord(t, m, h)
	_ = syscall.Kill(r.Supervisor, syscall.SIGKILL)
	_, _ = syscall.Wait4(r.Supervisor, nil, 0, nil)
	// The CLI reaches only the engine at the endpoint the test serves.
	b, err := os.ReadFile(m["oci_cli"])
	if err != nil {
		t.Fatal(err)
	}
	gate := "#!/bin/sh\n[ -S \"${DOCKER_HOST#unix://}\" ] || { echo 'Cannot connect to the Docker daemon' >&2; exit 1; }\n"
	if err := writeProgram(m["oci_cli"], []byte(strings.Replace(string(b), "#!/bin/sh\n", gate, 1)), 0o700); err != nil {
		t.Fatal(err)
	}
	r, err = st.update(r.ID, func(r *record) error {
		r.ends(stReleased, time.Now().UTC(), cause{})
		e := *r.Engine
		e.Endpoint, e.EngineID = "unix:///tmp/pl-engine-gone/docker.sock", engineID
		r.Engine = &e
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return m, st, r
}

// The same engine at another socket is asked there.
func TestEndingBoxFollowsItsEngineToAnotherSocket(t *testing.T) {
	m, st, r := movedEngine(t, "test-engine")
	if _, err := call(t, m, "list", "", nil); err != nil {
		t.Fatal(err)
	}
	if got, err := st.load(r.ID); err != nil || got.Ending {
		t.Errorf("still ending: its engine was not asked at its new socket (%v)", err)
	}
	if _, err := os.Stat(filepath.Join(os.Getenv("FAKE_OCI"), "c", r.VM)); !os.IsNotExist(err) {
		t.Errorf("its container is still there: %v", err)
	}
}

// An engine that is gone, another serving its binding, holds a box for
// minutes, not a week.
func TestEndingBoxOfAGoneEngineIsGivenUpSoon(t *testing.T) {
	m, st, r := movedEngine(t, "another-engine")
	ending := func(failing time.Duration) bool {
		t.Helper()
		if _, err := st.update(r.ID, func(r *record) error {
			r.EndTried = time.Time{}
			if failing > 0 {
				r.EndFails = time.Now().Add(-failing)
			}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		if _, err := call(t, m, "list", "", nil); err != nil {
			t.Fatal(err)
		}
		got, err := st.load(r.ID)
		if err != nil {
			t.Fatal(err)
		}
		return got.Ending
	}
	if !ending(0) {
		t.Fatal("given up at the first failure")
	}
	if ending(time.Hour) {
		t.Error("still held an hour after its engine went")
	}
}

// stop answers once the box is off, and start waits for it.
func TestStopFailsUntilTheBoxIsOff(t *testing.T) {
	m, h, works := endingBox(t, map[string]any{"ttl_s": 120, "persist": true})
	if s, err := call(t, m, "stop", h, nil); code(err) != "unavailable" {
		t.Fatalf("stop of a box that stays up: %v %v", s, err)
	}
	s, err := call(t, m, "status", h, nil)
	if err != nil || s["state"] != stReady {
		t.Fatalf("status: %v %v", s, err)
	}
	if exp, err := time.Parse(time.RFC3339Nano, s["expires_at"].(string)); err != nil || time.Until(exp) > 0 {
		t.Errorf("expires_at of a box still stopping is %v: a daemon would not ask again until then", s["expires_at"])
	}
	works()
	if _, err := call(t, m, "stop", h, nil); err != nil {
		t.Fatal(err)
	}
	if fakeVMUp(m, boxRecord(t, m, h)) {
		t.Error("stopped, and it runs")
	}
	if _, err := call(t, m, "start", h, nil); err != nil {
		t.Errorf("start after the stop: %v", err)
	}
}

// The host's admitted room is not given back while the box runs, and is once it is gone.
func TestAdmissionLeaseLastsUntilTheBoxIsGone(t *testing.T) {
	ctl, srv := newController(4)
	defer srv.Close()
	m := fakePersistBox(t)
	m["admission_url"] = srv.URL
	a, err := call(t, m, "acquire", "", map[string]any{"request_id": "k1", "ttl_s": 120})
	if err != nil {
		t.Fatal(err)
	}
	old := releaseFor
	releaseFor = time.Second
	defer func() { releaseFor = old }()
	fails := filepath.Join(m["state_dir"], fakeDeleteFails)
	if err := os.WriteFile(fails, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(fails) })
	leases := func() int { ctl.mu.Lock(); defer ctl.mu.Unlock(); return len(ctl.leases) }
	if _, err := call(t, m, "release", a["handle"].(string), nil); code(err) != "unavailable" || leases() != 1 {
		t.Fatalf("release: %v, %d leases held, want unavailable and 1", err, leases())
	}
	os.Remove(fails)
	for by := time.Now().Add(20 * time.Second); leases() != 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(by) {
			t.Fatal("the lease outlived the box")
		}
	}
}

// A start that failed frees its slot, and its request_id, only with its VM.
func TestFailedStartHoldsItsSlotUntilItsVMIsGone(t *testing.T) {
	m := fakePersistBox(t)
	fails, boot := filepath.Join(m["state_dir"], fakeDeleteFails), filepath.Join(m["state_dir"], fakeBootFail)
	for _, p := range []string{fails, boot} {
		if err := os.WriteFile(p, []byte("no\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { os.Remove(p) })
	}
	for _, k := range []string{"k1", "k1", "k2"} {
		if _, err := call(t, m, "acquire", "", map[string]any{"request_id": k, "ttl_s": 60}); code(err) != "unavailable" {
			t.Fatalf("acquire %s: %v", k, err)
		}
	}
	if rs := (store{m["state_dir"]}).all(); len(rs) != 1 || rs[0].State != stFailed || !rs[0].Ending {
		t.Fatalf("records: %+v, want the one failed start", rs)
	}
	os.Remove(fails)
	os.Remove(boot)
	var err error
	for by := time.Now().Add(20 * time.Second); time.Now().Before(by); time.Sleep(100 * time.Millisecond) {
		if _, err = call(t, m, "acquire", "", map[string]any{"request_id": "k1", "ttl_s": 5}); err == nil {
			return
		}
	}
	t.Fatalf("acquire once the VM is gone: %v", err)
}

// A cold acquire waits for the warm box it preempts to be gone.
func TestPreemptedWarmBoxLeavesItsSlotWhenGone(t *testing.T) {
	m := fakeVolumeBox(t)
	m["warm"], m["linux_slots"] = "1", "1"
	waitWarm(t, m, 1)
	warm := (store{m["state_dir"]}).all()[0]
	fails := filepath.Join(m["state_dir"], fakeDeleteFails)
	if err := os.WriteFile(fails, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Remove(fails) })
	early := make(chan bool, 1)
	time.AfterFunc(2*time.Second, func() {
		early <- len((store{m["state_dir"]}).all()) > 1
		os.Remove(fails)
	})
	c, err := call(t, m, "acquire", "", map[string]any{"request_id": "p", "ttl_s": 60, "persist": true})
	if err != nil {
		t.Fatal(err)
	}
	if <-early {
		t.Error("the cold box was made beside the warm one, in its slot")
	}
	if fakeVMUp(m, warm) {
		t.Error("the preempted warm box still runs")
	}
	release(t, m, c["handle"].(string))
}

// Another layer's "no such VM" is no proof: the sweep of a tart binding asks
// the layer the record's VM was made with.
func TestSweepAsksTheRecordsOwnLayer(t *testing.T) {
	m, h, works := endingBox(t, map[string]any{"ttl_s": 120})
	if _, err := call(t, m, "release", h, nil); code(err) != "unavailable" {
		t.Fatal(err)
	}
	r := boxRecord(t, m, h)
	_ = syscall.Kill(r.Supervisor, syscall.SIGKILL)
	_, _ = syscall.Wait4(r.Supervisor, nil, 0, nil)
	other := cfg(t)
	other["target"], other["state_dir"] = "other", m["state_dir"]
	if _, err := call(t, other, "list", "", nil); err != nil {
		t.Fatal(err)
	}
	if !boxRecord(t, m, h).Ending {
		t.Fatal("a tart binding's sweep called the fake layer's running box gone")
	}
	works()
	if _, err := call(t, other, "list", "", nil); err != nil {
		t.Fatal(err)
	}
	if r := boxRecord(t, m, h); r.Ending || fakeVMUp(m, r) {
		t.Error("the other binding's sweep did not delete it")
	}
}

// scriptCLI writes a CLI that runs body, and answers its path.
func scriptCLI(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := writeProgram(p, []byte("#!/bin/sh\n"+body), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}

// Each CLI layer's Destroy: gone or never there is nil; a delete that fails
// for a while is tried again; one that keeps failing, hangs, or has no
// runtime to answer is an error, in the time given.
func TestDestroySaysWhetherTheVMIsGone(t *testing.T) {
	count := func() string { return `n=$(cat "$0.n" 2>/dev/null || echo 0); echo $((n+1)) >"$0.n"; ` }
	tartList := func(running string) string {
		return `case $1 in list) if [ -e "$0.gone" ]; then echo '[]'; else echo '[{"Name":"vm","Source":"local","Running":` + running + `}]'; fi; exit 0;; stop) exit 0;; esac` + "\n"
	}
	for _, c := range []struct {
		name, body string
		layer      func(bin string) vmLayer
		gone       bool
	}{
		{"oci deleted", `exit 0`, ociLayer, true},
		{"oci never there", `[ $1 != volume ] || exit 0; echo "Error response from daemon: No such container: vm" >&2; exit 1`, ociLayer, true},
		{"oci fails, then works", count() + `[ $n -ge 2 ] || { echo "removal already in progress" >&2; exit 1; }`, ociLayer, true},
		{"oci keeps failing", `echo "could not kill container: tried to kill container, but did not receive an exit event" >&2; exit 1`, ociLayer, false},
		{"oci unreachable", `echo "Cannot connect to the Docker daemon" >&2; exit 1`, ociLayer, false},
		{"oci hangs", `sleep 30`, ociLayer, false},
		{"incus deleted", `exit 0`, incusLayer, true},
		{"incus never there", `echo "Error: Failed checking instance exists: Instance not found" >&2; exit 1`, incusLayer, true},
		{"incus fails, then works", count() + `[ $n -ge 1 ] || { echo "Error: busy" >&2; exit 1; }`, incusLayer, true},
		{"incus project missing", `echo "Error: Failed to fetch instance: Project not found" >&2; exit 1`, incusLayer, false},
		{"incus unreachable", `echo "Error: Get http://unix.socket/1.0: connection refused" >&2; exit 1`, incusLayer, false},
		{"incus hangs", `sleep 30`, incusLayer, false},
		{"tart deleted", tartList("false") + `touch "$0.gone"`, tartLayer, true},
		{"tart never there", `echo '[]'`, tartLayer, true},
		{"tart delete fails, then works", tartList("false") + count() + `[ $n -ge 1 ] || exit 1; touch "$0.gone"`, tartLayer, true},
		{"tart delete keeps failing", tartList("false") + `exit 1`, tartLayer, false},
		{"tart VM keeps running", tartList("true"), tartLayer, false},
		{"tart list and delete fail", `exit 1`, tartLayer, false},
		{"tart list fails, the VM still runs", `case $1 in stop) touch "$0.off";; delete) [ -e "$0.off" ];; *) exit 1; esac`, tartLayer, true},
		{"tart list fails, delete works", `[ $1 = delete ]`, tartLayer, true},
		{"tart list fails, never there", `echo 'Error: the specified VM "vm" does not exist' >&2; exit 1`, tartLayer, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Parallel()
			began := time.Now()
			err := c.layer(scriptCLI(t, "cli", c.body)).Destroy("vm", 0, began.Add(2*time.Second))
			if (err == nil) != c.gone {
				t.Errorf("Destroy: %v, want gone %v", err, c.gone)
			}
			if took := time.Since(began); took > 6*time.Second {
				t.Errorf("took %s of the 2 s given", took)
			}
		})
	}
	if err := tartLayer(filepath.Join(t.TempDir(), "no-tart")).Destroy("vm", 0, time.Now()); err != nil {
		t.Errorf("tart itself is gone: %v", err)
	}
	if err := ociLayer(filepath.Join(t.TempDir(), "no-docker")).Destroy("vm", 0, time.Now()); err == nil {
		t.Error("a missing docker CLI says nothing of dockerd's containers")
	}
}

// A list slower than a sweep's try still answers.
func TestTartPowerOffWithASlowList(t *testing.T) {
	bin := scriptCLI(t, "cli", `case $1 in list) sleep 3; r=true; [ ! -e "$0.off" ] || r=false; echo '[{"Name":"vm","Source":"local","Running":'$r'}]';; stop) touch "$0.off";; esac`)
	if err := (tartCLI{bin: bin}).PowerOff("vm", 0, time.Now().Add(sweepTryFor)); err != nil {
		t.Error(err)
	}
}

func ociLayer(bin string) vmLayer   { return ociCLI{bin: bin, runtime: "runsc"} }
func incusLayer(bin string) vmLayer { return incusCLI{bin: bin, project: "p"} }
func tartLayer(bin string) vmLayer  { return tartCLI{bin: bin} }

// A Cloud Hypervisor VM whose monitor outlives the kill keeps the directory
// that names it, so the next try can find it.
func TestCloudHVDestroyKeepsWhatStillRuns(t *testing.T) {
	c := cloudhvFixture(t, 0)
	if err := c.l.Clone("img", "vm1", 0, 0); err != nil {
		t.Fatal(err)
	}
	dir := c.l.dir("vm1")
	mon, err := os.OpenFile(filepath.Join(dir, "mon.lock"), os.O_CREATE|os.O_RDWR, 0o600) // what a live monitor holds
	if err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(mon.Fd()), syscall.LOCK_EX); err != nil {
		t.Fatal(err)
	}
	until := time.Now().Add(destroyFor)
	if c.l.Destroy("vm1", 0, until) == nil || c.l.PowerOff("vm1", 0, until) == nil {
		t.Error("a VM whose monitor runs is called gone or off")
	}
	if _, err := cloudhvLoad(dir); err != nil {
		t.Errorf("its record went: %v", err)
	}
	mon.Close()
	if err := c.l.Destroy("vm1", 0, until); err != nil {
		t.Error(err)
	}
	if err := c.l.Destroy("vm1", 0, until); err != nil {
		t.Errorf("once more: %v", err)
	}
}

// A kept Cloud Hypervisor VM's monitor gets its whole grace to write the disk
// out, however short each try is; past it the VM is killed.
func TestCloudHVPowerOffKeepsItsGraceOverShortTries(t *testing.T) {
	c := cloudhvFixture(t, 0)
	cmd, _ := c.boot("vm1", true)
	dir := c.l.dir("vm1")
	mon, _ := cloudhvPids(dir)
	if err := syscall.Kill(mon, syscall.SIGSTOP); err != nil { // a shutdown that takes long
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(mon, syscall.SIGCONT) })
	for range 2 {
		began := time.Now()
		if err := c.l.PowerOff("vm1", cmd.Process.Pid, began.Add(300*time.Millisecond)); err == nil {
			t.Fatal("called off while it shuts down")
		}
		if took := time.Since(began); took > 2*time.Second || !cloudhvMonAlive(dir) {
			t.Fatalf("a try of 0.3 s took %s, or killed the VM within its grace", took)
		}
	}
	past := time.Now().Add(-cloudhvStopFor)
	if err := os.Chtimes(filepath.Join(dir, cloudhvStopAsked), past, past); err != nil {
		t.Fatal(err)
	}
	if err := c.l.PowerOff("vm1", cmd.Process.Pid, time.Now().Add(destroyFor)); err != nil || cloudhvMonAlive(dir) {
		t.Fatalf("past its grace: %v", err)
	}
	if c.has("vm1", cloudhvStopAsked) || !c.has("vm1", "disk.qcow2") {
		t.Error("the mark stays for the next stop, or the disk went")
	}
}

// endedElsewhere is a layer whose delete fails, while a supervisor's own
// succeeds and is on record.
type endedElsewhere struct {
	vmLayer
	st store
	id string
}

func (l endedElsewhere) Destroy(string, int, time.Time) error {
	_, _ = l.st.update(l.id, func(r *record) error { r.Ending = false; return nil })
	return errors.New("no answer")
}

// A release whose last try gets no answer still says the box is gone when its
// supervisor ended it meanwhile.
func TestWaitGoneSeesTheSupervisorsEnd(t *testing.T) {
	st := store{t.TempDir()} // no supervisor starts here
	if err := os.MkdirAll(filepath.Join(st.dir, "runs"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := record{ID: "r0123456789ab", VM: "v", State: stReleased, Ending: true, End: time.Now()}
	if err := st.save(r); err != nil {
		t.Fatal(err)
	}
	d := &drv{st: st, vm: endedElsewhere{st: st, id: r.ID}}
	if err := d.waitGone(r.ID, 0, time.Now()); err != nil {
		t.Errorf("waitGone: %v", err)
	}
}
