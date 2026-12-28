package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/runtarget"
)

// lostPool is a pool of one whose driver is the reference driver behind a
// script: once the file end exists, status answers the box ended as end says
// (the fields after the handle, as the VM drivers' status sends them), and
// output is a conflict, or with the file killed beside it, exit 137. Output
// waits a second at most, so a test sees the end soon.
func lostPool(t *testing.T) (m *machine, end, killed string) {
	t.Helper()
	m = soloMachine(t, "")
	installed := filepath.Join(m.home, runtarget.DriversDir, "zm-run-ref")
	ref, err := os.Readlink(installed)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	end, killed = filepath.Join(dir, "end"), filepath.Join(dir, "killed")
	front := filepath.Join(filepath.Dir(ref), "front")
	script := fmt.Sprintf(`#!/bin/sh
in=$(cat | sed 's/"wait_s": *[0-9]*/"wait_s":1/')
if [ -e %[1]q ]; then case "$in" in
*'"verb":"output"'*) if [ -e %[2]q ]; then echo '{"ok":true,"result":{"stdout":"","stderr":"","stdout_next":0,"stderr_next":0,"running":false,"exit":137}}'
  else echo '{"ok":false,"error":{"code":"conflict","message":"the box is not ready"}}'; fi; exit 0 ;;
*'"verb":"status"'*) printf '%%s' "$in" | %[3]q | sed "s/\"state\": *\"ready\"/$(cat %[1]q)/"; exit 0 ;;
esac; fi
printf '%%s' "$in" | exec %[3]q
`, end, killed, ref)
	if err := os.WriteFile(front, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	module[*runtarget.Service](t, m).SetLookPath(func(string) (string, error) { return front, nil })
	if err := os.Remove(installed); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(front, installed); err != nil {
		t.Fatal(err)
	}
	poolOn(t, m, refPin)

	repo, _ := filepath.EvalSymlinks(t.TempDir())
	t.Chdir(repo)
	for _, argv := range [][]string{{"init", "-q"}, {"commit", "-q", "--allow-empty", "-m", "fixture"}} {
		if out, err := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com"}, argv...)...).CombinedOutput(); err != nil {
			t.Fatalf("git: %s %v", out, err)
		}
	}
	return m, end, killed
}

// A job whose box ends under it says how in lost, with the code and limit
// its driver recorded; the sandbox list keeps them. Its own exit, a timeout
// and an interrupt name no lost box.
func TestRunNamesTheBoxItLost(t *testing.T) {
	m, end, killed := lostPool(t)
	type result struct {
		Handle, State, Error string
		Exit                 *int
		Released             bool
		Lost                 *lostBox
	}
	const oom = "the box was killed: out of memory (limit 512 MB)"
	const likely = "the box was killed (SIGKILL, exit 137): most likely out of memory (limit 512 MB), though its runtime did not record it as that"
	for _, tc := range []struct {
		name, ends, sh, timeout string
		killed                  bool
		after                   string // seconds the status still says ready once output fails or the command exits
		state                   string
		code                    int
		lost                    *lostBox
	}{
		{name: "memory", ends: `"state":"lost","why":"` + oom + `","why_code":"out_of_memory","limit_mb":512`, state: "lost", code: 1,
			lost: &lostBox{"lost", "out_of_memory", oom, 512}},
		{name: "memory, the command's exit first", killed: true, ends: `"state":"lost","why":"` + oom + `","why_code":"out_of_memory","limit_mb":512`, state: "lost", code: 137,
			lost: &lostBox{"lost", "out_of_memory", oom, 512}},
		{name: "SIGKILL not recorded as memory", ends: `"state":"lost","why":"` + likely + `","why_code":"signal","limit_mb":512`, state: "lost", code: 1,
			lost: &lostBox{"lost", "signal", likely, 512}},
		{name: "recorded late", after: "3.5", ends: `"state":"lost","why":"` + oom + `","why_code":"out_of_memory","limit_mb":512`, state: "lost", code: 1,
			lost: &lostBox{"lost", "out_of_memory", oom, 512}},
		{name: "an exit is not held for a late record", killed: true, after: "5", ends: `"state":"lost","why":"` + oom + `"`, state: "exited", code: 137},
		{name: "quota", ends: `"state":"reclaimed","why":"volume quota: over","why_code":"volume_quota"`, state: "lost", code: 1,
			lost: &lostBox{"reclaimed", "volume_quota", "volume quota: over", 0}},
		{name: "reclaimed", ends: `"state":"reclaimed","why":"owner active"`, state: "lost", code: 1,
			lost: &lostBox{"reclaimed", "", "owner active", 0}},
		{name: "a driver with no code", ends: `"state":"lost","why":"` + oom + `"`, state: "lost", code: 1,
			lost: &lostBox{"lost", "", oom, 0}},
		{name: "still up", ends: `"state":"ready"`, state: "lost", code: 1},
		{name: "its own exit", sh: "exit 137", state: "exited", code: 137},
		{name: "timeout", sh: "sleep 30", timeout: "1s", state: "timeout", code: 124},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sh := tc.sh
			if tc.ends != "" {
				said := filepath.Join(t.TempDir(), "said")
				if err := os.WriteFile(said, []byte(tc.ends), 0o600); err != nil {
					t.Fatal(err)
				}
				if tc.killed {
					if err := os.WriteFile(killed, nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				sh = fmt.Sprintf("mv %q %q; sleep 30", said, end)
				if tc.after != "" {
					sh = fmt.Sprintf(`echo '"state":"ready"' > %q; sleep %s; `, end, tc.after) + sh
				}
			}
			t.Cleanup(func() { os.Remove(end); os.Remove(killed) })
			timeout := tc.timeout
			if timeout == "" {
				timeout = "2m"
			}
			o, e, code := m.run(t, "--json", "run", "--timeout", timeout, "--", "sh", "-c", sh)
			var r result
			if err := json.Unmarshal([]byte(o), &r); err != nil || code != tc.code || r.State != tc.state || !r.Released {
				t.Fatalf("exit %d, want %d and state %s: %v\n%s\n%s", code, tc.code, tc.state, err, o, e)
			}
			if (r.Lost == nil) != (tc.lost == nil) || r.Lost != nil && *r.Lost != *tc.lost {
				t.Fatalf("lost %+v, want %+v\n%s", r.Lost, tc.lost, o)
			}
			if tc.lost == nil {
				if strings.Contains(o, `"lost":`) {
					t.Fatalf("lost is there with nothing to say: %s", o)
				}
				return
			}
			if !strings.Contains(r.Error, tc.lost.Why) {
				t.Errorf("error %q does not say why", r.Error)
			}
			var l struct {
				Handles []struct {
					Handle, State string
					WhyCode       *string `json:"why_code"`
					LimitMB       *int    `json:"limit_mb"`
				}
			}
			if err := json.Unmarshal([]byte(m.ok(t, "--json", "sandbox", "ls")), &l); err != nil {
				t.Fatal(err)
			}
			for _, h := range l.Handles {
				if h.Handle != r.Handle {
					continue
				}
				if h.State != tc.lost.State || (h.WhyCode == nil) != (tc.lost.Code == "") || h.WhyCode != nil && *h.WhyCode != tc.lost.Code ||
					(h.LimitMB == nil) != (tc.lost.LimitMB == 0) || h.LimitMB != nil && *h.LimitMB != tc.lost.LimitMB {
					t.Errorf("sandbox ls --json: %+v, want %+v", h, tc.lost)
				}
				return
			}
			t.Errorf("sandbox ls lists no %s", r.Handle)
		})
	}

	t.Run("interrupt", func(t *testing.T) {
		started := filepath.Join(t.TempDir(), "started")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			for ctx.Err() == nil {
				if _, err := os.Stat(started); err == nil {
					cancel()
				}
				time.Sleep(20 * time.Millisecond)
			}
		}()
		c := client.NewUnix(filepath.Join(m.home, "potluck.sock"))
		c.Project, c.ProjectFrom = "trial", "flag"
		o := jobOptions{argv: []string{"sh", "-c", fmt.Sprintf("touch %q; sleep 30", started)}, ref: "HEAD"}
		o.timeout, o.out, o.errw, o.p = time.Minute, io.Discard, io.Discard, "potluck"
		r, err := jobRun(ctx, c, o)
		if err == nil || r.State != "interrupted" || r.code() != 130 || r.Lost != nil || !r.Released {
			t.Fatalf("interrupted: %+v %v", r, err)
		}
	})
}

// A run whose output stops for longer than jobLostAfter, or is refused while
// its host restarts, is read on from where it stopped once the box's status
// says it is up, and ends with its own exit. A box nobody can ask about is
// given up on.
func TestRunReadsOnWhileItsBoxIsUp(t *testing.T) {
	lostAfter, releaseFor, grace := jobLostAfter, runReleaseFor, jobKillGrace
	t.Cleanup(func() { jobLostAfter, runReleaseFor, jobKillGrace = lostAfter, releaseFor, grace })
	unanswered := api.Errorf(api.CodeUnavailable, "the machine does not answer")
	restarting := api.Errorf(api.CodeNotFound, "this machine is not in that project")
	for _, tc := range []struct {
		name      string
		output    *api.Error
		outputs   int // failures of output, once it was read once (-1: for good)
		statuses  int // failures of status after that
		lostAfter time.Duration
		grace     time.Duration
		timeout   time.Duration
		sh        string
		state     string
		code      int
		releases  int // releases answered unavailable first
	}{
		{name: "output stops", output: unanswered, outputs: 3, sh: "echo one; sleep 1; echo two; exit 3", state: "exited", code: 3},
		{name: "a host restarts", output: restarting, outputs: 1, statuses: 3, lostAfter: time.Minute, sh: "echo one; sleep 1; echo two", state: "exited"},
		{name: "refused for good", output: api.Errorf(api.CodeNotFound, "no process 7"), outputs: -1, lostAfter: time.Minute, sh: "echo one; sleep 20", state: "lost", code: 1},
		{name: "nobody answers", output: unanswered, outputs: -1, statuses: -1, sh: "echo one; sleep 20", state: "lost", code: 1},
		{name: "away at the end of its time", output: unanswered, outputs: 4, lostAfter: time.Minute, grace: time.Second, timeout: time.Second, sh: "echo one; echo two", state: "exited"},
		{name: "up but unread past its time", output: unanswered, outputs: -1, grace: time.Second, timeout: time.Second, sh: "echo one; trap '' TERM; sleep 20", state: "timeout", code: 124},
		{name: "away past its time", output: unanswered, outputs: -1, statuses: -1, lostAfter: time.Minute, grace: time.Second, timeout: time.Second, sh: "echo one; sleep 20", state: "timeout", code: 124},
		{name: "a release not done yet", output: unanswered, outputs: 1, sh: "echo one; echo two", state: "exited", releases: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeRoomClock(t)
			jobLostAfter, jobKillGrace, runReleaseFor = tc.lostAfter, cmp.Or(tc.grace, grace), releaseFor
			m, _, _ := lostPool(t)
			inner := m.dm.SocketHandler()
			var read, spawns, kills int
			outputs, statuses, releases := tc.outputs, tc.statuses, tc.releases
			failed := func(n *int) bool {
				if *n > 0 {
					*n--
					return true
				}
				return *n < 0
			}
			var box string
			c := client.WithHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(api.HeaderProtocol, api.Protocol)
				p := r.URL.Path
				switch {
				case strings.HasSuffix(p, "/spawn"):
					spawns++
				case strings.HasSuffix(p, "/signal"):
					kills++
				case strings.HasSuffix(p, "/output"):
					box = strings.TrimSuffix(p, "/output")
					if read++; read > 1 && failed(&outputs) {
						api.WriteError(w, tc.output)
						return
					}
				case box != "" && p == box && failed(&statuses):
					api.WriteError(w, unanswered)
					return
				case strings.HasSuffix(p, "/release") && failed(&releases):
					api.WriteError(w, api.Errorf(api.CodeUnavailable, "the box is not gone yet"))
					return
				}
				inner.ServeHTTP(w, r)
			}))
			c.Project, c.ProjectFrom = "trial", "flag"
			var out, errw strings.Builder
			o := jobOptions{argv: []string{"sh", "-c", tc.sh}, ref: "HEAD"}
			o.timeout, o.out, o.errw, o.p = cmp.Or(tc.timeout, time.Minute), &out, &errw, "potluck"
			r, _ := jobRun(context.Background(), c, o)
			want := "one\ntwo\n"
			if tc.state != "exited" {
				want = "one\n"
			}
			if r.State != tc.state || r.code() != tc.code || out.String() != want || !r.Released || spawns != 1 || (kills == 1) != (tc.state == "timeout") {
				t.Fatalf("%+v, output %q, %d spawns, %d signals\n%s", r, out.String(), spawns, kills, errw.String())
			}
			if tc.state == "timeout" && !strings.Contains(r.Error, "its exit was not read") {
				t.Errorf("error %q does not say the exit was not read", r.Error)
			}
		})
	}
}

// Reading on ends at the command's time, however long the reads before took.
func TestFollowOnEndsAtItsTime(t *testing.T) {
	lostAfter := jobLostAfter
	t.Cleanup(func() { jobLostAfter = lostAfter })
	jobLostAfter = 0
	fakeRoomClock(t)
	sleep, reads := roomSleep, 0
	c := client.WithHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(api.HeaderProtocol, api.Protocol)
		switch {
		case strings.HasSuffix(r.URL.Path, "/output"):
			reads++
			_ = sleep(context.Background(), 20*time.Second)
			api.WriteError(w, api.Errorf(api.CodeUnavailable, "the machine does not answer"))
		case strings.HasSuffix(r.URL.Path, "/signal"):
			api.WriteJSON(w, 200, computeapi.RunTargetSignal{})
		default:
			api.WriteJSON(w, 200, computeapi.RunTargetHandle{Handle: "box:t/h1", State: "ready"})
		}
	}))
	o := boxJobOptions{timeout: time.Minute, out: io.Discard, errw: io.Discard}
	began := clockNow()
	r, _, err := o.followOn(context.Background(), c, acquiredBox{target: "t", id: "h1", handle: "box:t/h1"}, &computeapi.OutputRunTargetRequest{},
		began.Add(20*time.Second), jobResult{PID: "p1", State: "lost"}, api.Errorf(api.CodeUnavailable, "the machine does not answer"))
	if r.State != "timeout" || err == nil || reads != 1 || clockNow().Sub(began) != 20*time.Second {
		t.Fatalf("%+v %v: %d reads, %v past the start", r, err, reads, clockNow().Sub(began))
	}
}
