package vmhost

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// fakeInspect writes the state container inspect answers for box vm.
func fakeInspect(t *testing.T, dir, vm string, running, oom bool, exit int, memory int64) {
	t.Helper()
	j := fmt.Sprintf(`[{"State":{"Running":%v,"OOMKilled":%v,"ExitCode":%d,"Pid":0},"HostConfig":{"Memory":%d}}]`, running, oom, exit, memory)
	if err := os.WriteFile(filepath.Join(dir, "c", vm, "inspect"), []byte(j+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Why a box ended is read from the container's state, and for a box under an
// owned host parent from that cgroup's memory.events, and said in one set of
// words.
func TestOCIEndOf(t *testing.T) {
	o, dir := newFakeOCI(t, "none")
	if err := os.MkdirAll(filepath.Join(dir, "c", "b"), 0o700); err != nil {
		t.Fatal(err)
	}
	const mb = 1 << 20
	for _, c := range []struct {
		name    string
		running bool
		oom     bool
		exit    int
		memory  int64
		ended   bool
		want    string
		code    string
	}{
		{"still running", true, false, 0, 2048 * mb, false, "", ""},
		{"killed for memory", false, true, 137, 2048 * mb, true, "the box was killed: out of memory (limit 2048 MB)", "out_of_memory"},
		{"SIGKILL under a limit, not recorded as memory", false, false, 137, 512 * mb, true,
			"the box was killed (SIGKILL, exit 137): most likely out of memory (limit 512 MB), though its runtime did not record it as that", "signal"},
		{"killed by TERM", false, false, 143, 512 * mb, true, "the box was killed by signal 15 (exit 143)", "signal"},
		{"a plain stop (or never started) names no cause", false, false, 0, 0, false, "", ""},
		{"a runtime's own exit names no cause", false, false, 127, 512 * mb, false, "", ""},
		{"gVisor's exit when its box is killed for memory", false, true, 128, 512 * mb, true, "the box was killed: out of memory (limit 512 MB)", "out_of_memory"},
		// The flag also marks a child's kill in a box that lived on.
		{"a child killed for memory, then a clean stop", false, true, 0, 512 * mb, false, "", ""},
		{"a child killed for memory, then exit 1", false, true, 1, 512 * mb, false, "", ""},
		{"a child killed for memory, then exit 255", false, true, 255, 512 * mb, false, "", ""},
		{"a child killed for memory, then TERM", false, true, 143, 512 * mb, true, "the box was killed by signal 15 (exit 143)", "signal"},
	} {
		fakeInspect(t, dir, "b", c.running, c.oom, c.exit, c.memory)
		why, ended := boxEnd(o, "b")
		want := cause{Why: c.want, WhyCode: c.code}
		if c.code != "" {
			want.LimitMB = int(c.memory / mb)
		}
		if ended != c.ended || why != want {
			t.Errorf("%s: %+v %v, want %+v %v", c.name, why, ended, want, c.ended)
		}
	}
	if why, ended := boxEnd(o, "gone"); ended {
		t.Errorf("a container inspect cannot find: %+v", why)
	}
	if why, ended := boxEnd(tartCLI{}, "b"); ended {
		t.Errorf("a layer that reads no end: %+v", why)
	}

	// Under an owned host parent the cgroup's events tell the box's own limit
	// (oom and oom_kill) from a kill by a host short of memory (oom_kill
	// alone), whatever the runtime's flag says. Its memory.max is the limit
	// when the container names none.
	cg := t.TempDir()
	if err := os.WriteFile(filepath.Join(cg, "memory.max"), []byte(fmt.Sprint(1024*mb)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	o.host = &ociHostLease{parent: &ownedHostParent{name: "p.slice", path: cg}}
	own := cause{"the box was killed: out of memory (limit 1024 MB)", "out_of_memory", 1024}
	host := func(exit int) cause {
		return cause{fmt.Sprintf("the box was killed (exit %d): its host ran out of memory, not the box (limit 1024 MB)", exit), "signal", 1024}
	}
	for _, c := range []struct {
		name   string
		events string // "": none to read
		oom    bool
		exit   int
		want   cause
	}{
		{"its own limit", "oom 1\noom_kill 1\n", false, 128, own},
		{"its own limit, exit 137", "oom 2\noom_kill 1\noom_group_kill 0\n", true, 137, own},
		{"a host-wide kill", "oom 0\noom_kill 1\n", false, 137, host(137)},
		{"a host-wide kill the runtime flagged", "oom 0\noom_kill 1\n", true, 137, host(137)},
		{"its own limit, the whole Kata VM killed", "oom 1\noom_kill 1\n", false, 255, own},
		{"a host-wide kill of a whole Kata VM", "oom 0\noom_kill 1\n", false, 255, host(255)},
		{"nothing counted, flagged, exit 255", "oom 0\noom_kill 0\n", true, 255, cause{}},
		{"a host-wide kill under gVisor", "oom 0\noom_kill 3\n", true, 128, host(128)},
		{"a host-wide kill of a child, then TERM", "oom 0\noom_kill 1\n", true, 143, cause{"the box was killed by signal 15 (exit 143)", "signal", 1024}},
		{"a child killed at the limit, then a clean stop", "oom 1\noom_kill 1\n", true, 0, cause{}},
		{"at the limit, nothing killed", "oom 1\noom_kill 0\n", false, 143, cause{"the box was killed by signal 15 (exit 143)", "signal", 1024}},
		// A guest kernel's kill (Kata) never reaches the host's cgroup.
		{"a kill inside a guest kernel", "oom 0\noom_kill 0\n", true, 137, own},
		{"events without oom", "oom_kill 1\n", true, 137, own},
		{"no events", "", true, 137, own},
	} {
		events := filepath.Join(cg, "memory.events")
		_ = os.Remove(events)
		if c.events != "" {
			if err := os.WriteFile(events, []byte("low 0\nhigh 0\nmax 4\n"+c.events), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		fakeInspect(t, dir, "b", false, c.oom, c.exit, 0)
		if why, named := boxEnd(o, "b"); why != c.want || named != (c.want != cause{}) {
			t.Errorf("parent cgroup, %s: %+v %v, want %+v", c.name, why, named, c.want)
		}
	}
}

// ociBox is a box binding over fakeOCI, its box acquired and ready.
func ociBox(t *testing.T) (m map[string]string, dir, h, vm string) {
	t.Helper()
	o, dir := newFakeOCI(t, "none")
	img := "zm/box@sha256:" + strings.Repeat("ab", 32)
	_ = os.MkdirAll(filepath.Join(dir, "images", "zm"), 0o700)
	if err := os.WriteFile(filepath.Join(dir, "images", img), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	m = map[string]string{"target": "lx", "kind": "box", "vm": "oci", "oci_cli": o.bin, "oci_runtime": "runsc", "state_dir": stateDir(t),
		"size": "c1m2", "cpu": "1", "memory": "512", "images": img, "boot_timeout_s": "20", "linux_slots": "2"}
	h, vm = acquireBox(t, m, "k")
	waitState(t, m, h, "ready")
	return m, dir, h, vm
}

// A box killed for memory says so: the exec that was running answers it,
// status's why records it, and a later exec's refusal repeats it.
func TestOCIBoxKilledForMemorySaysSo(t *testing.T) {
	m, dir, h, vm := ociBox(t)
	const oom = "the box was killed: out of memory (limit 512 MB)"
	fakeInspect(t, dir, vm, false, true, 137, 512<<20)
	// The CLI's exec fails as the container goes (gVisor: a urpc EOF, exit 128).
	_, err := call(t, m, "exec", h, map[string]any{"argv": []string{"sh", "-c", "echo 'urpc method failed: EOF' >&2; exit 128"}})
	if code(err) != "conflict" || !strings.Contains(err.Error(), "ended while the command ran: "+oom) {
		t.Fatalf("exec as the box died: %v", err)
	}
	_ = os.Remove(filepath.Join(dir, "c", vm, "up")) // the container ends: Boot's process exits
	st := waitState(t, m, h, "lost")
	if st["why"] != oom || st["why_code"] != "out_of_memory" || st["limit_mb"] != float64(512) {
		t.Errorf("status = %v, want why %q, why_code out_of_memory and limit_mb 512", st, oom)
	}
	if _, err := call(t, m, "exec", h, map[string]any{"argv": []string{"true"}}); code(err) != "conflict" || !strings.Contains(err.Error(), oom) {
		t.Errorf("exec on the lost box: %v", err)
	}
}

// A box killed for another reason says that reason, never the code for
// memory: not even for a SIGKILL whose words say memory is likely.
func TestOCIBoxKilledOtherwiseSaysWhy(t *testing.T) {
	for exit, want := range map[int]string{143: "the box was killed by signal 15 (exit 143)", 137: "most likely out of memory (limit 512 MB)"} {
		t.Run(fmt.Sprint(exit), func(t *testing.T) {
			m, dir, h, vm := ociBox(t)
			fakeInspect(t, dir, vm, false, false, exit, 512<<20)
			_ = os.Remove(filepath.Join(dir, "c", vm, "up"))
			st := waitState(t, m, h, "lost")
			if why, _ := st["why"].(string); !strings.Contains(why, want) || st["why_code"] != "signal" {
				t.Errorf("status = %v, want why %q and why_code signal", st, want)
			}
		})
	}
}

// A command's own exit of 125 and up in a box that still runs is its own:
// no refusal.
func TestOCIExecHighExitInALiveBox(t *testing.T) {
	m, dir, h, vm := ociBox(t)
	fakeInspect(t, dir, vm, true, false, 0, 512<<20)
	x, err := call(t, m, "exec", h, map[string]any{"argv": []string{"sh", "-c", "exit 137"}})
	if err != nil || x["exit"] != float64(137) {
		t.Fatalf("exec = %v %v", x, err)
	}
}

// A start that fails after boot because its box died leads with why, and
// its kept report records it.
func TestFailStartedSaysTheBoxDied(t *testing.T) {
	o, dir := newFakeOCI(t, "none")
	if err := os.MkdirAll(filepath.Join(dir, "c", "v"), 0o700); err != nil {
		t.Fatal(err)
	}
	fakeInspect(t, dir, "v", false, true, 137, 2048<<20)
	st := store{t.TempDir()} // no supervisor starts here
	if err := os.MkdirAll(filepath.Join(st.dir, "runs"), 0o700); err != nil {
		t.Fatal(err)
	}
	r := record{ID: "r0123456789ab", Handle: "box:lx/r0123456789ab", VM: "v", State: stStarting}
	if err := st.save(r); err != nil {
		t.Fatal(err)
	}
	s := &sup{st: st, vm: o, name: "v", id: r.ID}
	s.failStarted(r, errors.New("a guest command exited 128"))
	got, err := st.load(r.ID)
	if err != nil {
		t.Fatal(err)
	}
	const want = "the box was killed: out of memory (limit 2048 MB): a guest command exited 128"
	if got.State != stFailed || !strings.HasPrefix(got.Why, want+"; report: ") {
		t.Fatalf("record: %s %q", got.State, got.Why)
	}
	_, path := StartAdvice(got.Why) // the report's path, which its machine's name follows
	rep, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(rep), want) {
		t.Errorf("report: %v %q", err, rep)
	}

	// A container that never ran (created, then the start failed) adds
	// nothing to the start's own words.
	fakeInspect(t, dir, "v", false, false, 0, 2048<<20)
	r.ID, r.Handle = "r0123456789ac", "box:lx/r0123456789ac"
	if err := st.save(r); err != nil {
		t.Fatal(err)
	}
	s.id = r.ID
	s.failStarted(r, errors.New("the runtime refused the box"))
	if got, _ := st.load(r.ID); !strings.HasPrefix(got.Why, "the runtime refused the box; report: ") {
		t.Errorf("never-started record: %q", got.Why)
	}
}

// An exec cut by a release is the release's, never a memory kill: the box
// ended on purpose.
func TestOCIExecInReleasedBoxIsNotOOM(t *testing.T) {
	m, dir, h, vm := ociBox(t)
	fakeInspect(t, dir, vm, false, false, 137, 512<<20) // what a SIGKILLed container shows
	st := store{m["state_dir"]}
	id := h[strings.LastIndex(h, "/")+1:]
	started, gate := filepath.Join(t.TempDir(), "started"), filepath.Join(t.TempDir(), "gate")
	recorded := make(chan error, 1)
	go func() { // released while the command runs, as release records it before it ends the container
		deadline := time.Now().Add(30 * time.Second)
		for _, serr := os.Stat(started); serr != nil; _, serr = os.Stat(started) {
			if time.Now().After(deadline) {
				recorded <- errors.New("the command never started")
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		_, err := st.update(id, func(r *record) error { r.State, r.End = stReleased, time.Now().UTC(); return nil })
		if err == nil {
			err = os.WriteFile(gate, nil, 0o600) // only now may the command end
		}
		recorded <- err
	}()
	script := fmt.Sprintf("touch %q; while [ ! -e %q ]; do sleep 0.02; done; exit 137", started, gate)
	_, err := call(t, m, "exec", h, map[string]any{"argv": []string{"sh", "-c", script}})
	if rerr := <-recorded; rerr != nil {
		t.Fatalf("recording the release: %v", rerr)
	}
	if code(err) != "conflict" || strings.Contains(err.Error(), "memory") || !strings.Contains(err.Error(), "released") {
		t.Errorf("exec cut by a release: %v", err)
	}
}

// cliFault makes a fake CLI's fault file, and mend removes it.
func cliFault(t *testing.T, p string) (mend func()) {
	t.Helper()
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	mend = func() { _ = os.Remove(p) }
	t.Cleanup(mend)
	return mend
}

// quickEnds shortens a release's and a sweep's waits.
func quickEnds(t *testing.T) {
	t.Helper()
	r, l, s, p := releaseFor, sweepLookFor, sweepEndFor, sweepEndPace
	releaseFor, sweepLookFor, sweepEndFor, sweepEndPace = 3*time.Second, time.Second, time.Second, 0
	t.Cleanup(func() { releaseFor, sweepLookFor, sweepEndFor, sweepEndPace = r, l, s, p })
}

// gateCLI puts a line of shell before everything a fake CLI does.
func gateCLI(t *testing.T, bin, line string) {
	t.Helper()
	b, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bin, []byte(strings.Replace(string(b), "#!/bin/sh\n", "#!/bin/sh\n"+line+"\n", 1)), 0o700); err != nil {
		t.Fatal(err)
	}
}

// While a volume made for the box cannot be deleted the box is not gone: its
// release is unavailable and names the volume, its slot stays taken, the
// lender's list says why and how to give it up, and the next release after
// the cause is mended succeeds. A volume that is not the box's own is no
// part of it.
func TestReleaseWaitsForTheBoxsVolumes(t *testing.T) {
	quickEnds(t)
	m, dir, h, vm := ociBox(t)
	m["linux_slots"] = "1"
	tmp := ociAnonVolume(vm, 0)
	addFakeVols(t, dir, "someone-elses")
	cliFault(t, filepath.Join(dir, "rmfail-someone-elses"))
	mend := cliFault(t, filepath.Join(dir, "rmfail-"+tmp))
	for range 2 {
		if rel, err := call(t, m, "release", h, nil); code(err) != "unavailable" || !strings.Contains(err.Error(), tmp) {
			t.Fatalf("release with %s still there: %v %v, want unavailable and its name", tmp, rel, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "c", vm)); err == nil {
		t.Fatal("the container is there: the test proves nothing of the volume")
	}
	if _, err := call(t, m, "acquire", "", map[string]any{"request_id": "k2", "ttl_s": 60}); code(err) != "unavailable" {
		t.Errorf("an acquire in the slot of a box whose volume is left: %v", err)
	}
	js, err := StuckJobs(m["state_dir"], time.Now())
	if err != nil || len(js) != 1 || !strings.Contains(js[0].Stuck, tmp) || !strings.Contains(js[0].Stuck, "host gone --state-dir "+m["state_dir"]+" "+h) {
		t.Errorf("the lender's list: %+v %v, want why it holds its slot and how to give it up", js, err)
	}
	mend()
	if rel, err := call(t, m, "release", h, nil); err != nil && code(err) != "unavailable" || err == nil && rel["released"] == nil {
		t.Fatalf("release once the volume can go: %v %v", rel, err)
	}
	waitState(t, m, h, "released")
	if have := fakeVols(t, dir); have[tmp] || !have["someone-elses"] {
		t.Errorf("volumes left: %v, want someone-elses only", have)
	}
	if js, err := StuckJobs(m["state_dir"], time.Now()); err != nil || len(js) != 0 {
		t.Errorf("still stuck: %+v %v", js, err)
	}
}

// A release asked while the engine's CLI hangs says the box is not deleted
// yet, inside its time; the end is on record before anything asks the
// engine, so the box goes once the engine is back, with nobody asking again:
// by its supervisor, or, when that is dead, by the next verb's sweep.
func TestReleaseWhileTheEngineHangs(t *testing.T) {
	for _, supervisor := range []string{"alive", "dead"} {
		t.Run(supervisor, func(t *testing.T) {
			quickEnds(t)
			m, dir, h, vm := ociBox(t)
			gateCLI(t, m["oci_cli"], `[ -e "$FAKE_OCI/hang" ] && [ "$1" != context ] && exec sleep 60`)
			mend := cliFault(t, filepath.Join(dir, "hang"))
			type answer struct {
				err  error
				took time.Duration
			}
			done := make(chan answer, 1)
			began := time.Now()
			go func() {
				_, err := call(t, m, "release", h, nil)
				done <- answer{err, time.Since(began)}
			}()
			for !boxRecord(t, m, h).Ending {
				if time.Since(began) > sweepEndFor/2 {
					t.Fatal("the end is not on record while the sweep waits for the engine")
				}
				time.Sleep(10 * time.Millisecond)
			}
			if supervisor == "dead" {
				pid := boxRecord(t, m, h).Supervisor
				_ = syscall.Kill(pid, syscall.SIGKILL)
				_, _ = syscall.Wait4(pid, nil, 0, nil)
			}
			select {
			case a := <-done:
				if code(a.err) != "unavailable" || !strings.Contains(a.err.Error(), "not deleted yet") {
					t.Errorf("release while the engine hangs: %v, want unavailable", a.err)
				}
				if a.took > releaseFor+5*time.Second {
					t.Errorf("it took %s", a.took)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("release hangs with the engine")
			}
			mend()
			if supervisor == "dead" {
				if _, err := call(t, m, "list", "", nil); err != nil {
					t.Fatal(err)
				}
			}
			for by := time.Now().Add(30 * time.Second); boxRecord(t, m, h).Ending; time.Sleep(50 * time.Millisecond) {
				if time.Now().After(by) {
					t.Fatal("the box did not go once the engine was back")
				}
			}
			if _, err := os.Stat(filepath.Join(dir, "c", vm)); !os.IsNotExist(err) || fakeVols(t, dir)[ociAnonVolume(vm, 0)] {
				t.Errorf("its container or volume is left: %v", err)
			}
		})
	}
}

// Verbs whose sweeps wait for an engine that hangs hold nothing: a release
// asked behind them has its box's end on record at once.
func TestReleaseIsRecordedWhileSweepsHang(t *testing.T) {
	quickEnds(t)
	sweepLookFor = 4 * time.Second
	m, dir, h, _ := ociBox(t)
	gateCLI(t, m["oci_cli"], `[ -e "$FAKE_OCI/hang" ] && [ "$1" != context ] && { echo x >> "$FAKE_OCI/hanging"; exec sleep 60; }`)
	mend := cliFault(t, filepath.Join(dir, "hang"))
	const lists = 5
	var wg sync.WaitGroup
	defer wg.Wait()
	defer mend()
	for range lists {
		wg.Go(func() { _, _ = call(t, m, "list", "", nil) })
	}
	for by := time.Now().Add(sweepLookFor / 2); ; time.Sleep(10 * time.Millisecond) {
		if b, _ := os.ReadFile(filepath.Join(dir, "hanging")); len(b) > 0 {
			break
		}
		if time.Now().After(by) {
			t.Fatal("no list asks the engine: the test proves nothing")
		}
	}
	wg.Go(func() { _, _ = call(t, m, "release", h, nil) })
	for began := time.Now(); !boxRecord(t, m, h).Ending; time.Sleep(10 * time.Millisecond) {
		if time.Since(began) > time.Second {
			t.Fatal("the end waits behind the lists")
		}
	}
}

// A sweep that powers off a kept box whose supervisor died does it to that
// boot only: a stop and a start asked while its try hangs leave the box ready.
func TestSweepsLatePowerOffSparesTheNextBoot(t *testing.T) {
	quickEnds(t)
	try := sweepTryFor
	sweepTryFor, sweepEndFor = 10*time.Second, 10*time.Second
	t.Cleanup(func() { sweepTryFor = try })
	m, dir, _, _ := ociBox(t)
	m["persist_max"] = "1"
	a, err := call(t, m, "acquire", "", map[string]any{"request_id": "kept", "ttl_s": 120, "persist": true})
	if err != nil {
		t.Fatal(err)
	}
	h := a["handle"].(string)
	t.Cleanup(func() { _, _ = call(t, m, "release", h, nil) })
	r := boxRecord(t, m, h)
	up := filepath.Join(dir, "c", r.VM, "up")
	_ = syscall.Kill(r.Supervisor, syscall.SIGKILL)
	_, _ = syscall.Wait4(r.Supervisor, nil, 0, nil)
	for by := time.Now().Add(10 * time.Second); isFile(up); time.Sleep(10 * time.Millisecond) { // its guard's own stop
		if time.Now().After(by) {
			t.Fatal("the box outlives its supervisor")
		}
	}
	// The next stop, the sweep's, lands only once the box is started again, or after 3 s.
	gateCLI(t, m["oci_cli"], `[ "$1" = stop ] && mkdir "$FAKE_OCI/late" 2>/dev/null && { i=0; while [ ! -e "$FAKE_OCI/started" ] && [ $i -lt 30 ]; do sleep 0.1; i=$((i+1)); done; }`)
	swept := make(chan struct{})
	go func() { defer close(swept); _, _ = call(t, m, "list", "", nil) }()
	for by := time.Now().Add(10 * time.Second); !isDir(filepath.Join(dir, "late")); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(by) {
			t.Fatal("no sweep powers the box off: the test proves nothing")
		}
	}
	if _, err := call(t, m, "stop", h, nil); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if _, err := call(t, m, "start", h, nil); err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "started"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	<-swept
	for by := time.Now().Add(time.Second); time.Now().Before(by); time.Sleep(50 * time.Millisecond) { // a box shut off is on record soon after
		if s := boxRecord(t, m, h); s.State != stReady || !isFile(up) {
			t.Fatalf("the sweep's try for the last boot shut off this one: %s (%s)", s.State, s.Why)
		}
	}
}

// `host gone` asks the engine nothing: it answers at once while that hangs.
func TestHostGoneWhileTheEngineHangs(t *testing.T) {
	quickEnds(t)
	m, dir, h, _ := ociBox(t)
	gateCLI(t, m["oci_cli"], `[ -e "$FAKE_OCI/hang" ] && [ "$1" != context ] && { sleep 5; exit 1; }`)
	mend := cliFault(t, filepath.Join(dir, "hang"))
	defer mend()
	if _, err := call(t, m, "release", h, nil); code(err) != "unavailable" {
		t.Fatalf("release: %v", err)
	}
	began := time.Now()
	n, out := hostGone(m, h)
	if took := time.Since(began); n != 0 || took > time.Second || boxRecord(t, m, h).Ending {
		t.Errorf("host gone answers %d after %s: %s", n, took, out)
	}
}

// Deleting many volumes has one time for them all.
func TestManyVolumesThatHangHaveOneTime(t *testing.T) {
	o, dir := newFakeOCI(t, "none")
	gateCLI(t, o.bin, `[ "$1 $2" = "volume rm" ] && exec sleep 60`)
	var vols []string
	for i := range 12 {
		vols = append(vols, ociAnonVolume("b1", i))
	}
	addFakeVols(t, dir, vols...)
	began := time.Now()
	err := o.Destroy("b1", 0, began.Add(2*time.Second))
	if err == nil || !strings.Contains(err.Error(), "volume rm b1-anon0: no answer") {
		t.Errorf("Destroy with volumes left: %v, want the delete that got no answer", err)
	}
	if took := time.Since(began); took > 5*time.Second {
		t.Errorf("it took %s", took)
	}
}

// An OCI binding with nothing in it, for a sweep over what d's test puts there.
func ociSweeper(t *testing.T) (d *drv, dir string) {
	t.Helper()
	quickEnds(t)
	o, dir := newFakeOCI(t, "none")
	state := stateDir(t)
	if err := os.MkdirAll(filepath.Join(state, "runs"), 0o700); err != nil {
		t.Fatal(err)
	}
	cfg, err := parseConfig(map[string]string{"target": "lx", "vm": "oci", "oci_cli": o.bin, "image": "zm/linux-ci", "remote": "https://github.com/o/r.git",
		"state_dir": state, "oci_runtime": "runsc"})
	if err != nil {
		t.Fatal(err)
	}
	return &drv{cfg: cfg, st: store{state}, vm: newLayer(cfg), began: time.Now()}, dir
}

// A sweep whose engine hangs over its volumes ends in its time, and asks what
// is there without the state lock.
func TestSweepIsBoundedOverVolumes(t *testing.T) {
	for _, hangs := range []string{"volume ls", "volume rm"} {
		t.Run(hangs, func(t *testing.T) {
			d, dir := ociSweeper(t)
			p := d.st.vmPrefixNew()
			for i := range 6 {
				addFakeVols(t, dir, fmt.Sprintf("%sv%016x", p, i)) // no file names them
			}
			gateCLI(t, d.cfg.OCICLI, `[ "$1 $2" = "`+hangs+`" ] && { echo x >> "$FAKE_OCI/hanging"; exec sleep 60; }`)
			began, done := time.Now(), make(chan error, 1)
			go func() { done <- d.sweep() }()
			if hangs == "volume ls" {
				for by := time.Now().Add(5 * time.Second); !isFile(filepath.Join(dir, "hanging")); time.Sleep(5 * time.Millisecond) {
					if time.Now().After(by) {
						t.Fatal("the sweep lists no volume")
					}
				}
				if held, err := d.st.tryLocked(func() error { return nil }); !held || err != nil {
					t.Errorf("the state lock is held while the engine hangs (%v)", err)
				}
			}
			if err := <-done; err != nil {
				t.Fatal(err)
			}
			if took := time.Since(began); took > 7*time.Second {
				t.Errorf("the sweep took %s", took)
			}
		})
	}
}

// An engine that is slow and answers still gets its leftovers cleaned up; one
// that does not answer in time is said, not passed over in silence.
func TestSweepWithASlowEngine(t *testing.T) {
	d, dir := ociSweeper(t)
	orphan := d.st.vmPrefixNew() + "orphan"
	if err := os.MkdirAll(filepath.Join(dir, "c", orphan), 0o700); err != nil {
		t.Fatal(err)
	}
	gateCLI(t, d.cfg.OCICLI, `[ "$1" = ps ] && [ "$3" = --filter ] && sleep "$(cat "$FAKE_OCI/slow")"`)
	slow := func(s string) {
		if err := os.WriteFile(filepath.Join(dir, "slow"), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	sweep := func() string {
		old := os.Stderr
		f, err := os.Create(filepath.Join(t.TempDir(), "stderr"))
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = f
		serr := d.sweep()
		os.Stderr = old
		_ = f.Close()
		b, _ := os.ReadFile(f.Name())
		if serr != nil {
			t.Fatal(serr)
		}
		return string(b)
	}
	mend := cliFault(t, filepath.Join(dir, "info-hangs"))
	if said := sweep(); !strings.Contains(said, "nothing left behind is cleaned up") || !strings.Contains(said, "timed out after 1s") {
		t.Errorf("an engine that does not say who it is: said %q", said)
	}
	mend()
	slow("60")
	if said := sweep(); !strings.Contains(said, "nothing left behind is cleaned up") || !strings.Contains(said, "no answer within") {
		t.Errorf("an engine that does not answer: said %q", said)
	}
	if _, err := os.Stat(filepath.Join(dir, "c", orphan)); err != nil {
		t.Fatalf("the orphan went without a list: %v", err)
	}
	sweepLookFor = 4 * time.Second
	slow("0.8") // two lists: past sweepEndFor
	if said := sweep(); said != "" {
		t.Errorf("a slow engine: said %q", said)
	}
	if _, err := os.Stat(filepath.Join(dir, "c", orphan)); !os.IsNotExist(err) {
		t.Errorf("a slow engine's orphan is left: %v", err)
	}
}

// A box made while a sweep looks at the engine is not its to clean up.
func TestSweepLeavesABoxMadeMeanwhile(t *testing.T) {
	d, dir := ociSweeper(t)
	vm := d.st.vmPrefixNew() + "new"
	gateCLI(t, d.cfg.OCICLI, `[ "$1 $2" = "volume ls" ] && { echo x >> "$FAKE_OCI/lists"; while [ $(wc -l < "$FAKE_OCI/lists") -ge 2 ] && [ ! -e "$FAKE_OCI/go" ]; do sleep 0.02; done; }`)
	done := make(chan error, 1)
	go func() { done <- d.sweep() }()
	for by := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) { // the leaks' list: the records were read before it
		if b, _ := os.ReadFile(filepath.Join(dir, "lists")); len(b) >= 4 {
			break
		}
		if time.Now().After(by) {
			t.Fatal("the sweep looks for no leaks")
		}
	}
	if err := d.st.locked(func() error {
		return d.st.save(record{ID: "rnew", VM: vm, State: stStarting, Supervisor: os.Getpid(), Start: time.Now(), Deadline: time.Now().Add(time.Hour)})
	}); err != nil {
		t.Fatal(err)
	}
	addFakeVols(t, dir, vm+"-anon0")
	cliFault(t, filepath.Join(dir, "go"))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if !fakeVols(t, dir)[vm+"-anon0"] {
		t.Error("the sweep deleted the volume of a box made while it ran")
	}
}

// Nor is a container made after the sweep read the records, and in its list.
func TestSweepLeavesAContainerMadeMeanwhile(t *testing.T) {
	d, dir := ociSweeper(t)
	vm := d.st.vmPrefixNew() + "new"
	gateCLI(t, d.cfg.OCICLI, `[ "$1" = ps ] && { echo x >> "$FAKE_OCI/asked"; while [ ! -e "$FAKE_OCI/go" ]; do sleep 0.02; done; }`)
	sweepLookFor = 5 * time.Second
	done := make(chan error, 1)
	go func() { done <- d.sweep() }()
	for by := time.Now().Add(5 * time.Second); !isFile(filepath.Join(dir, "asked")); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(by) {
			t.Fatal("the sweep lists no container")
		}
	}
	if err := d.st.locked(func() error {
		return d.st.save(record{ID: "rnew", VM: vm, State: stStarting, Supervisor: os.Getpid(), Start: time.Now(), Deadline: time.Now().Add(time.Hour)})
	}); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "c", vm), 0o700); err != nil {
		t.Fatal(err)
	}
	cliFault(t, filepath.Join(dir, "go"))
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "c", vm)); err != nil {
		t.Errorf("the sweep deleted the container of a box made while it ran: %v", err)
	}
}

// Releasing a box so old that the release's own sweep forgets it is not_found,
// as for any handle no record has.
func TestReleaseOfAForgottenBox(t *testing.T) {
	m := fakePersistBox(t)
	if _, err := call(t, m, "list", "", nil); err != nil { // makes the state directory
		t.Fatal(err)
	}
	old := time.Now().Add(-keepFor - time.Hour)
	r := record{ID: "r0123456789ab", Handle: "box:t/r0123456789ab", Kind: "box", Target: "t", VM: "gone", State: stReleased, Start: old, End: old, Deadline: old}
	if err := (store{m["state_dir"]}).save(r); err != nil {
		t.Fatal(err)
	}
	if out, err := call(t, m, "release", r.Handle, nil); code(err) != "not_found" {
		t.Errorf("release: %v %v, want not_found", out, err)
	}
}

// A box under an owned host parent is gone when the parent is empty and the
// volumes made for it are deleted: both, as for any other box.
func TestHostParentBoxGoesWithItsVolumes(t *testing.T) {
	o, dir := newFakeOCI(t, "none")
	bin := t.TempDir()
	for _, name := range []string{"sudo", "busctl"} { // never the real ones
		if err := os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	was := hostCgroupRoot
	hostCgroupRoot = t.TempDir()
	t.Cleanup(func() { hostCgroupRoot = was })
	o.stateDir, o.nativeBound = t.TempDir(), true
	addFakeVols(t, dir, "b1-home", "b1-anon0", "b2-home")
	mend := cliFault(t, filepath.Join(dir, "rmfail-b1-home"))
	if err := o.Destroy("b1", 0, time.Now().Add(2*time.Second)); err == nil || !strings.Contains(err.Error(), "b1-home") {
		t.Errorf("with its volume left: %v, want an error that names it", err)
	}
	mend()
	if err := o.Destroy("b1", 0, time.Now().Add(2*time.Second)); err != nil {
		t.Error(err)
	}
	if have := fakeVols(t, dir); have["b1-home"] || have["b1-anon0"] || !have["b2-home"] {
		t.Errorf("volumes left: %v, want b2-home only", have)
	}
	parent := filepath.Join(hostCgroupRoot, "potluck.slice", hostParentName(o.stateDir, "b2", 0))
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(parent, "cgroup.events"), []byte("populated 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := o.Destroy("b2", 0, time.Now()); err == nil || !fakeVols(t, dir)["b2-home"] {
		t.Errorf("a box whose parent still has processes: %v, volumes %v", err, fakeVols(t, dir))
	}
}
