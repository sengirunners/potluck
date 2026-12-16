package vmhost

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// boxBindingBooting is a box binding over the fake layer whose boots take
// bootMs, so a test can act while an acquire is in flight.
func boxBindingBooting(t *testing.T, bootMs string) (string, map[string]string) {
	t.Helper()
	drv, _, m := fakeBinding(t, "linux-img")
	delete(m, "image")
	m["target"], m["kind"], m["size"], m["cpu"], m["memory"] = "t", "box", "small", "1", "512"
	m["images"] = "fake/linux@sha256:" + strings.Repeat("ab", 32)
	if err := os.WriteFile(filepath.Join(m["state_dir"], fakeBootMs), []byte(bootMs), 0o600); err != nil {
		t.Fatal(err)
	}
	return drv, m
}

// acquireProcess starts an acquire in a driver process of its own, which the
// test may stop or kill; its answer is not read.
func acquireProcess(t *testing.T, drv string, m map[string]string, args map[string]any) *exec.Cmd {
	t.Helper()
	req, _ := json.Marshal(map[string]any{"verb": "acquire", "args": args, "config": m})
	cmd := exec.Command(drv)
	cmd.Stdin = bytes.NewReader(req)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	return cmd
}

// stopUnlocked stops cmd at an instant it holds neither the state lock nor
// the progress lock, so the box's supervisor still goes on.
func stopUnlocked(t *testing.T, cmd *exec.Cmd, state string) {
	t.Helper()
	free := func(name string) bool {
		f, err := os.OpenFile(filepath.Join(state, name), os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			return false
		}
		_ = syscall.Flock(int(f.Fd()), syscall.LOCK_UN)
		return true
	}
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(5 * time.Millisecond) {
		if err := cmd.Process.Signal(syscall.SIGSTOP); err != nil {
			t.Fatal(err)
		}
		if procStopped(cmd.Process.Pid) && free("lock") && free("progress.lock") {
			return
		}
		_ = cmd.Process.Signal(syscall.SIGCONT)
	}
	t.Fatal("the acquire never stopped outside the locks")
}

// procStopped says whether pid is stopped (ps state T), so it can take no lock.
func procStopped(pid int) bool {
	out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
	return err == nil && strings.HasPrefix(strings.TrimSpace(string(out)), "T")
}

// kill ends the acquire's process and reaps it: a zombie still answers kill 0.
func kill(t *testing.T, cmd *exec.Cmd) {
	t.Helper()
	_ = cmd.Process.Signal(syscall.SIGKILL)
	_ = cmd.Wait()
}

func waitPhase(t *testing.T, m map[string]string, key, want string) {
	t.Helper()
	var phase string
	for end := time.Now().Add(15 * time.Second); phase != want; time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("progress never said %s (last %q)", want, phase)
		}
		if p, err := call(t, m, "progress", "", map[string]any{"request_id": key}); err == nil {
			phase, _ = p["phase"].(string)
		}
	}
}

func progressState(t *testing.T, m map[string]string, key string) string {
	t.Helper()
	p, err := call(t, m, "progress", "", map[string]any{"request_id": key})
	if err != nil {
		t.Fatalf("progress: %v", err)
	}
	return p["state"].(string)
}

// keyHandles is list's handles for key.
func keyHandles(t *testing.T, m map[string]string, key string) []string {
	t.Helper()
	l, err := call(t, m, "list", "", nil)
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	var hs []string
	for _, e := range l["handles"].([]any) {
		if e := e.(map[string]any); e["request_id"] == key {
			hs = append(hs, e["handle"].(string))
		}
	}
	return hs
}

// cancelEndsAll cancels key, expects cancelled true, then nothing listed for
// the key and no VM left.
func cancelEndsAll(t *testing.T, m map[string]string, key string) {
	t.Helper()
	c, err := call(t, m, "cancel", "", map[string]any{"request_id": key})
	if err != nil || c["cancelled"] != true {
		t.Fatalf("cancel: %v %v", c, err)
	}
	for end := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		hs := keyHandles(t, m, key)
		vs, _ := (dirLayer{filepath.Join(m["state_dir"], "fakevms")}).List()
		if len(hs) == 0 && len(vs) == 0 {
			return
		}
		if time.Now().After(end) {
			t.Fatalf("after the cancel: list %v, VMs %v", hs, vs)
		}
	}
}

// An acquire killed after its box went ready, before it recorded ready: a
// later cancel answers cancelled and the box's supervisor ends the box.
func TestCancelEndsABoxWhoseAcquireDiedAfterReady(t *testing.T) {
	drv, m := boxBindingBooting(t, "3000") // room to stop the acquire while it boots
	cmd := acquireProcess(t, drv, m, map[string]any{"request_id": "k", "ttl_s": 600})
	waitPhase(t, m, "k", "booting")
	stopUnlocked(t, cmd, m["state_dir"]) // it never records ready
	for end := time.Now().Add(15 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if hs := keyHandles(t, m, "k"); len(hs) == 1 {
			if _, err := call(t, m, "exec", hs[0], map[string]any{"argv": []string{"true"}}); err == nil {
				break // ready: it answers exec
			}
		}
		if time.Now().After(end) {
			t.Fatal("the box never went ready")
		}
	}
	kill(t, cmd)
	if s := progressState(t, m, "k"); s != "starting" {
		t.Fatalf("progress %q, want starting: the acquire died before recording ready", s)
	}
	cancelEndsAll(t, m, "k")
	if s := progressState(t, m, "k"); s != "cancelled" {
		t.Errorf("progress after the cancel: %q", s)
	}
}

// An acquire killed while its VM boots: a refused repeat does not make
// progress say failed, which holds nothing, while that VM comes up; a cancel
// then ends the VM: its supervisor fails the start once the boot is done.
func TestKilledAcquireThenRefusedRepeatThenCancel(t *testing.T) {
	drv, m := boxBindingBooting(t, "4000")
	cmd := acquireProcess(t, drv, m, map[string]any{"request_id": "k", "ttl_s": 600})
	waitPhase(t, m, "k", "booting")
	kill(t, cmd)
	if _, err := call(t, m, "acquire", "", map[string]any{"request_id": "k", "ttl_s": 1 << 30}); code(err) != "bad_request" {
		t.Fatalf("a repeat past ttl_max: %v, want bad_request", err)
	}
	if s := progressState(t, m, "k"); s != "starting" {
		t.Fatalf("progress after a refused repeat of a dead acquire whose box boots: %q, want starting", s)
	}
	cancelEndsAll(t, m, "k")
}

// The same refused repeat, the box left to come up: progress says starting
// while it stands, ready or not, and failed once it has ended.
func TestRefusedRepeatSaysFailedOnlyOnceTheBoxEnded(t *testing.T) {
	drv, m := boxBindingBooting(t, "1500")
	cmd := acquireProcess(t, drv, m, map[string]any{"request_id": "k", "ttl_s": 600})
	waitPhase(t, m, "k", "booting")
	kill(t, cmd)
	if _, err := call(t, m, "acquire", "", map[string]any{"request_id": "k", "ttl_s": 1 << 30}); code(err) != "bad_request" {
		t.Fatalf("a repeat past ttl_max: %v, want bad_request", err)
	}
	r := waitRecord(t, m, "k", stReady)
	if s := progressState(t, m, "k"); s != "starting" {
		t.Fatalf("progress while the dead acquire's box is ready: %q, want starting", s)
	}
	if _, err := call(t, m, "release", r.Handle, nil); err != nil {
		t.Fatal(err)
	}
	if s := progressState(t, m, "k"); s != "failed" {
		t.Fatalf("progress once the box ended: %q, want failed", s)
	}
}

// waitRecord waits until key's record is in state.
func waitRecord(t *testing.T, m map[string]string, key, state string) record {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		for _, r := range (store{m["state_dir"]}).all() {
			if r.Key == key && r.State == state {
				return r
			}
		}
	}
	t.Fatalf("no record of %s went %s", key, state)
	return record{}
}

// blockSaves makes every write of path (a record or a progress file, each
// written beside itself and renamed) fail until the returned func is called.
func blockSaves(t *testing.T, path string) (unblock func()) {
	t.Helper()
	var err error
	for end := time.Now().Add(5 * time.Second); time.Now().Before(end); time.Sleep(time.Millisecond) {
		if err = os.Mkdir(path+".tmp", 0o700); err == nil { // else a write is at it now
			return func() { _ = os.Remove(path + ".tmp") }
		}
	}
	t.Fatal(err)
	return nil
}

// An acquire that answered its handle but could not record ready: the handle
// is held, so progress says ready and a later cancel changes nothing.
func TestCancelLeavesAnAnsweredBoxWhoseReadyWasNotRecorded(t *testing.T) {
	_, m := boxBindingBooting(t, "1500")
	type answer struct {
		a   map[string]any
		err error
	}
	done := make(chan answer, 1)
	go func() {
		a, err := call(t, m, "acquire", "", map[string]any{"request_id": "k", "ttl_s": 600})
		done <- answer{a, err}
	}()
	waitPhase(t, m, "k", "booting")
	st := store{m["state_dir"]}
	unblock := blockSaves(t, st.progressPath("t", "k"))
	got := <-done
	unblock()
	if got.err != nil {
		t.Fatalf("acquire: %v", got.err)
	}
	if p, _ := st.loadProgress("t", "k"); p.State != "starting" {
		t.Fatalf("the file says %q: the test did not stop ready being recorded", p.State)
	}
	if s := progressState(t, m, "k"); s != "ready" {
		t.Errorf("progress after the acquire answered: %q, want ready", s)
	}
	if c, err := call(t, m, "cancel", "", map[string]any{"request_id": "k"}); err != nil || c["cancelled"] != false || c["state"] != "ready" {
		t.Errorf("cancel of an answered acquire: %v %v, want cancelled false, ready", c, err)
	}
	time.Sleep(1500 * time.Millisecond) // its supervisor looks for a cancel every second
	h, _ := got.a["handle"].(string)
	if _, err := call(t, m, "exec", h, map[string]any{"argv": []string{"true"}}); err != nil {
		t.Errorf("the held box after the cancel: %v", err)
	}
	if _, err := call(t, m, "release", h, nil); err != nil {
		t.Error(err)
	}
}

// A cancelled acquire's box that cannot be released while it starts: the
// cancel stands for as long as endKey waits, whether the start then fails or
// the wait runs out, so its supervisor never sees a ready that was not
// answered (it would stop looking for the cancel) and still ends the box.
func TestEndKeyWaitsWithTheCancelStanding(t *testing.T) {
	for name, fails := range map[string]bool{"the start fails": true, "the wait runs out": false} {
		t.Run(name, func(t *testing.T) {
			st := store{t.TempDir()}
			r := record{ID: "r1", Handle: "box:t/r1", Kind: "box", Target: "t", Key: "k", State: stStarting, Supervisor: os.Getpid(), Start: time.Now().UTC(), Deadline: time.Now().Add(time.Hour)}
			if err := st.locked(func() error { return st.save(r) }); err != nil {
				t.Fatal(err)
			}
			if err := st.progressLocked(func() error {
				return st.saveProgress(progressFile{Target: "t", Key: "k", State: "cancelled"})
			}); err != nil {
				t.Fatal(err)
			}
			unblock := blockSaves(t, st.file("r1"))                                                      // the release fails
			d := &drv{cfg: config{Target: "t", Kind: "box", StateDir: st.dir, BootTimeout: -14}, st: st} // a wait of 1 s
			done := make(chan bool, 1)
			go func() { _, ended := d.endKey("k"); done <- ended }()
			s := &sup{st: st, id: "r1"}
			began := time.Now()
			for waiting := true; waiting; time.Sleep(5 * time.Millisecond) {
				select {
				case ended := <-done:
					if waiting = false; !ended {
						t.Error("endKey answered a handle for a box that never went ready")
					}
				default:
				}
				if !s.endedByCancel(r) {
					t.Fatal("the supervisor no longer sees the cancel")
				}
				if fails && time.Since(began) > 300*time.Millisecond {
					unblock()
					fail(st, r, errAcquireCancelled)
					fails = false
				}
			}
			unblock()
			if p, _ := st.progressState("t", "k"); p != "cancelled" {
				t.Errorf("progress after: %q, want cancelled", p)
			}
		})
	}
}

// A refused repeat while the first acquire is in flight leaves that acquire's
// progress: starting, then ready when it answers.
func TestRefusedRepeatWhileInFlight(t *testing.T) {
	_, m := boxBindingBooting(t, "1500")
	done := make(chan map[string]any, 1)
	go func() {
		a, err := call(t, m, "acquire", "", map[string]any{"request_id": "k", "ttl_s": 600})
		if err != nil {
			t.Errorf("acquire: %v", err)
		}
		done <- a
	}()
	waitPhase(t, m, "k", "booting")
	if _, err := call(t, m, "acquire", "", map[string]any{"request_id": "k", "ttl_s": 1 << 30}); code(err) != "bad_request" {
		t.Fatalf("a repeat past ttl_max: %v, want bad_request", err)
	}
	if s := progressState(t, m, "k"); s != "starting" {
		t.Fatalf("progress after the refused repeat: %q, want starting", s)
	}
	var a map[string]any
	select {
	case a = <-done:
	case <-time.After(20 * time.Second):
		t.Fatal("the first acquire did not answer")
	}
	if s := progressState(t, m, "k"); s != "ready" {
		t.Fatalf("progress after the first acquire answered: %q, want ready", s)
	}
	if h, ok := a["handle"].(string); ok {
		_, _ = call(t, m, "release", h, nil)
	}
}

// A driver that died between saving a box's record and saving its
// supervisor's pid leaves a live record nothing runs: progress, told failed
// by the dead acquire's file, says starting while that record stands, and the
// sweep must end it once the acquire's own wait is past (and not before).
func TestSweepEndsARecordWhoseSupervisorNeverStarted(t *testing.T) {
	_, m := boxBindingBooting(t, "0")
	st := store{m["state_dir"]}
	old := time.Now().UTC().Add(-10 * time.Minute)
	stuck := put(t, m, record{ID: "r0000000stuck", Kind: "box", Key: "stuck", State: stStarting, Start: old, Deadline: old.Add(time.Hour)})
	fresh := put(t, m, record{ID: "r000000fresh", Kind: "box", Key: "fresh", State: stStarting, Start: time.Now().UTC(), Deadline: time.Now().Add(time.Hour)})
	// Written before supervisors recorded their own pid: held, so never ended for want of one.
	oldReady := put(t, m, record{ID: "r0000oldready", Kind: "box", Key: "oldready", State: stReady, Start: old, Deadline: old.Add(time.Hour)})
	answered := put(t, m, record{ID: "r000answered", Kind: "box", Key: "answered", State: stStarting, Answered: true, Start: old, Deadline: old.Add(time.Hour)})
	// A kept box starting again, its driver killed before the spawn.
	resumed := put(t, m, record{ID: "r00000resumed", Kind: "box", Key: "resumed", State: stStarting, Persist: true, Starts: 1, Start: old, Deadline: time.Now().Add(time.Hour)})
	for _, k := range []string{"stuck", "fresh"} {
		if err := st.progressLocked(func() error {
			return st.saveProgress(progressFile{Target: "t", Key: k, State: "failed"})
		}); err != nil {
			t.Fatal(err)
		}
	}
	if s := progressState(t, m, "stuck"); s != "starting" {
		t.Fatalf("progress with the record standing: %q, want starting", s)
	}
	if _, err := call(t, m, "list", "", nil); err != nil { // list sweeps
		t.Fatal(err)
	}
	if r, err := st.read(stuck.ID); err != nil || r.State != stLost || r.End.IsZero() {
		t.Errorf("the record with no supervisor: %+v %v, want lost and ended", r, err)
	}
	if s := progressState(t, m, "stuck"); s != "failed" {
		t.Errorf("progress after the sweep: %q, want failed", s)
	}
	if r, err := st.read(fresh.ID); err != nil || r.State != stStarting {
		t.Errorf("a record still within the boot wait: %+v %v, want left starting", r, err)
	}
	for _, o := range []record{oldReady, answered, resumed} {
		if r, err := st.read(o.ID); err != nil || r.State != o.State {
			t.Errorf("%s with no supervisor pid: %+v %v, want left %s", o.Key, r, err, o.State)
		}
	}
}

// A driver killed after spawning a box's supervisor but before saving its pid
// leaves the box to that supervisor, which records its pid itself: a sweep
// past the acquire's boot wait must leave the box it is still starting, and
// the box goes ready and stays usable.
func TestSweepKeepsABoxWhoseDriverDiedBeforeSavingItsSupervisor(t *testing.T) {
	_, m := boxBindingBooting(t, "0")
	st := store{m["state_dir"]}
	a, err := call(t, m, "acquire", "", map[string]any{"request_id": "a", "ttl_s": 600})
	if err != nil {
		t.Fatal(err)
	}
	tmpl, err := st.read(strings.TrimPrefix(a["handle"].(string), "box:t/"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := call(t, m, "release", a["handle"].(string), nil); err != nil {
		t.Fatal(err)
	}
	// The record as acquire saves it before spawning (acquire.go), started
	// long enough ago that its acquire's wait is over; its boot takes a while.
	if err := os.WriteFile(filepath.Join(m["state_dir"], fakeBootMs), []byte("2000"), 0o600); err != nil {
		t.Fatal(err)
	}
	id, old := "r00000000b0b0", time.Now().UTC().Add(-10*time.Minute)
	r := tmpl
	r.ID, r.Handle, r.Key, r.VM, r.Log = id, "box:t/"+id, "b", st.vmPrefixNew()+id, filepath.Join(st.dir, "logs", id+".log")
	r.State, r.Start, r.Supervisor, r.RunPID, r.RunStart, r.Deadline, r.End, r.Why = stStarting, old, 0, 0, time.Time{}, time.Time{}, time.Time{}, ""
	if err := st.locked(func() error { return st.save(r) }); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	sup := exec.Command(self, flagSupervise, st.dir, id) // as spawnSupervisor does; the driver then dies
	sup.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := sup.Start(); err != nil {
		t.Fatal(err)
	}
	go func() { _ = sup.Wait() }()
	for end := time.Now().Add(time.Second); time.Now().Before(end); time.Sleep(10 * time.Millisecond) {
		if got, err := st.read(id); err == nil && got.Supervisor != 0 {
			break
		}
	}
	if _, err := call(t, m, "list", "", nil); err != nil { // list sweeps
		t.Fatal(err)
	}
	got, err := st.read(id)
	if err != nil || got.State != stStarting || got.Supervisor != sup.Process.Pid {
		t.Fatalf("after the sweep: %+v %v, want still starting with supervisor %d", got, err, sup.Process.Pid)
	}
	waitRecord(t, m, "b", stReady)
	if _, err := call(t, m, "exec", r.Handle, map[string]any{"argv": []string{"true"}}); err != nil {
		t.Errorf("the box after the sweep: %v", err)
	}
	if _, err := call(t, m, "release", r.Handle, nil); err != nil {
		t.Error(err)
	}
}

// withKey reads only the records of its key, whatever the key holds.
func TestWithKeyFindsOnlyItsKeysRecords(t *testing.T) {
	_, m := boxBindingBooting(t, "0")
	st := store{m["state_dir"]}
	for i, k := range []string{`a"b<c>`, "a", "ab", `x","Key":"a`} {
		put(t, m, record{ID: "r00000000000" + strconv.Itoa(i), Key: k, State: stReleased})
	}
	for _, k := range []string{`a"b<c>`, "a", "ab", `x","Key":"a`, "none"} {
		got := st.withKey(k)
		want := 1
		if k == "none" {
			want = 0
		}
		if len(got) != want || want == 1 && got[0].Key != k {
			t.Errorf("withKey(%q): %d records %+v", k, len(got), got)
		}
	}
}
