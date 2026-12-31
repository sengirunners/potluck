package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/config"
)

// awayPool stands in front of a retryPool's daemon as the pool's home does
// for a member: while the file away in the pool's directory says so, a call on
// a held sandbox is answered as a member's daemon answers when it cannot reach
// its home (all: every call unavailable; exec: only execs; signal: only
// signals), or refused (refuse: forbidden, the home's own answer); place
// answers the list of machines unavailable, as placement asks it. With
// loseSpawn set, the next spawn reaches the daemon and its answer is lost on
// the way back. The next awayExecs execs whose request names awayExecOf are
// answered unavailable too.
type awayPool struct {
	dir         string
	proxy       *httputil.ReverseProxy
	loseSpawn   atomic.Bool
	spawns      atomic.Int32 // spawns that reached the daemon
	awaySignals atomic.Int32 // signals answered unavailable
	awayExecs   atomic.Int32
	awayExecOf  string
}

// daemonProxy forwards to the daemon on socket.
func daemonProxy(socket string) *httputil.ReverseProxy {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", socket)
	}}
	return &httputil.ReverseProxy{Transport: tr, Rewrite: func(r *httputil.ProxyRequest) {
		r.Out.URL.Scheme, r.Out.URL.Host, r.Out.Host = "http", "zm", "zm"
	}}
}

// homeAway is what a member's daemon answers while its home is restarting
// behind its tunnel.
var homeAway = api.Errorf(api.CodeUnavailable, "home https://pool.example.com unreachable: the answer is not signed by a potluck home (HTTP 530)")

func (a *awayPool) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	verb := "" // the call on a held sandbox: status, exec, spawn, output, renew, release...
	if p, ok := strings.CutPrefix(r.URL.EscapedPath(), "/v0/run_targets/"); ok {
		if _, h, ok := strings.Cut(p, "/handles/"); ok {
			if _, v, ok := strings.Cut(h, "/"); ok {
				verb = v
			} else {
				verb = "status"
			}
		}
	}
	b, _ := os.ReadFile(filepath.Join(a.dir, "away"))
	mode := strings.TrimSpace(string(b))
	if verb == "exec" && a.awayExecOf != "" {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		if bytes.Contains(body, []byte(a.awayExecOf)) && a.awayExecs.Add(-1) >= 0 {
			writeAPIError(w, homeAway)
			return
		}
	}
	switch {
	case verb == "" && mode == "place" && r.URL.Path == "/v0/run_targets":
		writeAPIError(w, homeAway)
		return
	case verb == "":
	case mode == "all", mode == verb:
		if verb == "signal" {
			a.awaySignals.Add(1)
		}
		writeAPIError(w, homeAway)
		return
	case mode == "refuse":
		writeAPIError(w, api.Errorf(api.CodeForbidden, "not yours"))
		return
	case verb == "spawn" && a.loseSpawn.CompareAndSwap(true, false):
		a.spawns.Add(1)
		a.proxy.ServeHTTP(httptest.NewRecorder(), r) // it reached the daemon
		writeAPIError(w, homeAway)
		return
	}
	if verb == "spawn" {
		a.spawns.Add(1)
	}
	a.proxy.ServeHTTP(w, r)
}

func writeAPIError(w http.ResponseWriter, e *api.Error) {
	api.SetHeader(w.Header(), api.HeaderProtocol, api.WireProtocol)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(e.Status())
	_ = json.NewEncoder(w).Encode(api.ErrorResponse{Error: e})
}

// awayTask runs agent-task as task does, its calls through a.
func (p *retryPool) awayTask(t *testing.T, a *awayPool, flags ...string) (retryResult, string, int) {
	t.Helper()
	return p.awayTaskIn(t, context.Background(), a, flags...)
}

// awayTaskIn is awayTask on ctx.
func (p *retryPool) awayTaskIn(t *testing.T, ctx context.Context, a *awayPool, flags ...string) (retryResult, string, int) {
	t.Helper()
	t.Setenv(EnvHome, p.m.home)
	var o, e strings.Builder
	app := programApp(Program{}, strings.NewReader("do it"), &o, &e)
	own, cfg, err := app.ownClient()
	if err != nil {
		t.Fatal(err)
	}
	if a.proxy == nil {
		a.proxy = daemonProxy(own.Socket)
	}
	c := client.WithHandler(a)
	c.As, c.Token, c.Project, c.ProjectFrom = own.As, own.Token, own.Project, own.ProjectFrom
	app.host.Client = func() (*client.Client, *config.Config, error) { return c, cfg, nil }
	root := app.root()
	root.SetArgs(p.args(flags...))
	code := 0
	if err := root.ExecuteContext(ctx); err != nil {
		code = app.report(err)
	}
	var r retryResult
	if err := json.Unmarshal([]byte(o.String()), &r); err != nil {
		t.Fatalf("exit %d: %v\n%s\n%s", code, err, o.String(), e.String())
	}
	return r, e.String(), code
}

// A pool whose home does not answer for a while, once the sandbox is held,
// does not end the task: each call is asked again until the home is back, the
// agent at work in its sandbox meanwhile. The agent runs once, its output
// comes whole and once, and its commits come back. A real answer ends it at
// once; a home away for longer than jobAwayFor ends it with the sandbox kept
// and its work in it.
func TestAgentTaskPoolAway(t *testing.T) {
	p := newRetryPool(t, "c1m2")
	a := &awayPool{dir: p.dir, awayExecOf: "proxy.py"}
	lostAfter := jobLostAfter
	t.Cleanup(func() { jobLostAfter = lostAfter })
	// onAway runs f with the number of each pause taken while the file away
	// is there, and the box's id; it answers every pause's length.
	onAway := func(t *testing.T, f func(n int, box string)) *[]time.Duration {
		slept := fakeRoomClock(t)
		sleep, n := roomSleep, 0
		roomSleep = func(ctx context.Context, d time.Duration) error {
			if p.read("away") != "" {
				n++
				f(n, p.read("box"))
			}
			return sleep(ctx, d)
		}
		return slept
	}
	back := func() { _ = os.Remove(filepath.Join(p.dir, "away")) }
	// waitFor waits (really) for the agent to write name: a bound for a
	// broken run, not for a slow one.
	waitFor := func(t *testing.T, name string) {
		for i := 0; p.read(name) == "" && i < 2400; i++ {
			time.Sleep(50 * time.Millisecond)
		}
		if p.read(name) == "" {
			t.Errorf("the agent wrote no %s", name) // not Fatal: this runs inside the task
		}
	}
	sum := func(ds []time.Duration) (all time.Duration) {
		for _, d := range ds {
			all += d
		}
		return all
	}

	// The spawn's answer is lost, and it is sent again under its request id;
	// then the home goes away while the agent works, and comes back after it
	// is done. Two spawns reach the machine, the lost one and the one sent
	// again (those the home answered while away reach nothing), and the agent
	// runs once.
	t.Run("away for a while, then back", func(t *testing.T) {
		slept := onAway(t, func(n int, _ string) {
			if n == 1 {
				waitFor(t, "worked")
			}
			if n == 3 {
				back()
			}
		})
		p.plan(t, `echo before; printf all >"$D/away"; work first; echo after; echo yes >"$D/worked"`)
		a.loseSpawn.Store(true)
		a.spawns.Store(0)
		out := filepath.Join(t.TempDir(), "out")
		r, e, code := p.awayTask(t, a, "--stdout-file", out)
		b, _ := os.ReadFile(out)
		if code != 0 || r.State != "exited" || r.Commits != 1 || !r.Released || p.read("count") != "1" || a.spawns.Load() != 2 ||
			string(b) != "attempt 1\nbefore\nafter\n" || len(r.Missing) != 0 {
			t.Fatalf("exit %d, ran %s times, %d spawns, output %q\n%+v\n%s", code, p.read("count"), a.spawns.Load(), b, r, e)
		}
		if got := p.git(t, "log", "-1", "--format=%s", r.Ref); got != "first" {
			t.Errorf("the ref holds %q", got)
		}
		if !strings.Contains(e, "the pool does not answer (unavailable: home https://pool.example.com unreachable") || !strings.Contains(e, "the pool answers again") {
			t.Errorf("stderr says nothing of the pool away:\n%s", e)
		}
		if w := sum(*slept); w >= jobAwayFor {
			t.Errorf("waited %v", w)
		}
	})

	t.Run("away while the commits are copied", func(t *testing.T) {
		onAway(t, func(n int, _ string) {
			if n == 3 {
				back()
			}
		})
		p.plan(t, `work first; echo done; printf exec >"$D/away"`)
		r, e, code := p.awayTask(t, a)
		if code != 0 || r.State != "exited" || r.Commits != 1 || !r.Released || p.read("count") != "1" || !strings.Contains(e, "the pool does not answer") {
			t.Fatalf("exit %d\n%+v\n%s", code, r, e)
		}
		if got := p.git(t, "log", "-1", "--format=%s", r.Ref); got != "first" {
			t.Errorf("the ref holds %q", got)
		}
	})

	// It gives up: never a pass, the sandbox kept with the agent's work in it,
	// what did not come back said.
	t.Run("away for longer than the wait", func(t *testing.T) {
		jobLostAfter = 0
		slept := onAway(t, func(int, string) {})
		p.plan(t, `echo before; printf all >"$D/away"; work first; echo after`)
		r, e, code := p.awayTask(t, a)
		back()
		if code != 1 || r.State != "lost" || r.Handle == "" || !r.Kept || r.Released || r.Ref != "" || !slices.Equal(r.Missing, []string{"exit", "commits"}) ||
			p.read("count") != "1" || !strings.Contains(r.Error, "keeping the sandbox until its lease ends") || sum(*slept) < jobAwayFor {
			t.Fatalf("exit %d, waited %v\n%+v\n%s", code, sum(*slept), r, e)
		}
		cp := regexp.MustCompile(`potluck sandbox cp (\S+) :(\S+) `).FindStringSubmatch(r.Error)
		if cp == nil {
			t.Fatalf("no copy command in %q", r.Error)
		}
		dst := filepath.Join(t.TempDir(), "out")
		p.m.ok(t, "sandbox", "cp", cp[1], ":"+cp[2], dst)
		if b, err := os.ReadFile(filepath.Join(dst, "status")); err != nil || strings.TrimSpace(string(b)) != "exited" {
			t.Errorf("the kept sandbox's work: %q %v", b, err)
		}
		p.m.ok(t, "sandbox", "rm", cp[1])
	})

	// At once: after the two pauses taken while away, none more.
	t.Run("a refusal while away ends it at once", func(t *testing.T) {
		jobLostAfter = 0
		slept := onAway(t, func(n int, _ string) {
			if n == 2 {
				p.write(t, "away", "refuse")
			}
		})
		p.plan(t, `echo before; printf all >"$D/away"; sleep 20`)
		r, e, code := p.awayTask(t, a)
		back()
		if code != 1 || r.State != "lost" || len(*slept) != 2 || strings.Contains(r.Error, "keeping the sandbox") {
			t.Fatalf("exit %d, waits %v\n%+v\n%s", code, *slept, r, e)
		}
		p.m.ok(t, "sandbox", "rm", sandboxID(r.Handle))
	})

	// The sandbox's lease ran out while the home was away: its machine ended
	// it, and says so once the home is back.
	t.Run("the lease ends while away", func(t *testing.T) {
		onAway(t, func(n int, box string) {
			if n == 2 {
				p.write(t, "end-"+box, `"state":"expired"`)
			}
			if n == 3 {
				back()
			}
		})
		p.plan(t, `echo before; printf all >"$D/away"; sleep 20`)
		r, e, code := p.awayTask(t, a)
		if code != 1 || r.State != "lost" || r.Lost == nil || r.Lost.State != "expired" || r.Exit != nil || !strings.Contains(r.Error, "expired") {
			t.Fatalf("exit %d\n%+v\n%s", code, r, e)
		}
	})

	// A rerun is placed while the home does not answer the list of machines
	// (the incident's call): it is asked again, not ended, and the home away
	// again while the rerun's agent works is waited out too.
	t.Run("a rerun placed while away, with --retry-lost", func(t *testing.T) {
		onAway(t, func(n int, _ string) {
			if n == 1 || n == 4 {
				back()
			}
		})
		// The rerun's agent sleeps once the home is away, so that no read
		// asked before then sees its end.
		p.plan(t, `printf place >"$D/away"; `+endReclaimed, `printf all >"$D/away"; sleep 3; work second; echo done`)
		out := filepath.Join(t.TempDir(), "out")
		r, e, code := p.awayTask(t, a, "--retry-lost", "1", "--within", "2h", "--stdout-file", out)
		b, _ := os.ReadFile(out + ".2")
		if code != 0 || r.State != "exited" || r.Commits != 1 || len(r.Attempts) != 2 || r.Attempts[0].Lost == nil || p.read("count") != "2" ||
			!slices.Equal(p.asked(t), []string{"c1m2", "c1m2"}) || string(b) != "attempt 2\ndone\n" {
			t.Fatalf("exit %d, ran %s times, output %q\n%+v\n%s", code, p.read("count"), b, r, e)
		}
		if got := p.git(t, "log", "-1", "--format=%s", r.Ref); got != "second" {
			t.Errorf("the ref holds %q", got)
		}
		if strings.Count(e, "the pool does not answer") != 2 || strings.Count(e, "the pool answers again") != 2 {
			t.Errorf("stderr says the pool was away other than twice:\n%s", e)
		}
	})

	// The proxy's files are written as every other exec: asked again.
	t.Run("away while the proxy's files are written", func(t *testing.T) {
		onAway(t, func(int, string) {})
		a.awayExecs.Store(2)
		p.plan(t, `work first`)
		r, e, code := p.awayTask(t, a, "--cooperative-proxy", "development")
		if code != 0 || r.State != "exited" || r.Commits != 1 || a.awayExecs.Load() >= 0 || !strings.Contains(e, "the pool does not answer") {
			t.Fatalf("exit %d, %d away answers left\n%+v\n%s", code, a.awayExecs.Load(), r, e)
		}
		a.awayExecs.Store(0)
	})

	// The agent finished and committed, and the home was away from before the
	// end of the agent's time to after it: the work is brought back once the
	// home answers, the task is lost (its exit was never read), not a timeout
	// with nothing.
	t.Run("away across the end of the agent's time", func(t *testing.T) {
		grace, kill := agentTaskGrace, jobKillGrace
		t.Cleanup(func() { agentTaskGrace, jobKillGrace = grace, kill })
		agentTaskGrace, jobKillGrace = time.Second, time.Second
		onAway(t, func(n int, _ string) {
			if n == 1 { // really: past the 22 s the agent's output is followed for, which go by the wall clock
				time.Sleep(25 * time.Second)
			}
			if n == 2 {
				back()
			}
		})
		// It sleeps once the home is away, so that no read asked before then
		// sees its end.
		p.plan(t, `work first; echo done; printf all >"$D/away"; sleep 5`)
		r, e, code := p.awayTask(t, a, "--timeout", "20s")
		if code != 1 || r.State != "lost" || r.Exit != nil || r.Commits != 1 || !r.Released || r.Kept || !strings.Contains(r.Error, "its exit could not be read") {
			t.Fatalf("exit %d\n%+v\n%s", code, r, e)
		}
		if got := p.git(t, "log", "-1", "--format=%s", r.Ref); got != "first" {
			t.Errorf("the ref holds %q", got)
		}
	})

	// Ctrl-C while the home is away: the TERM it did not answer is sent again
	// once it is back, the agent stops, and its work comes back.
	t.Run("Ctrl-C while away", func(t *testing.T) {
		grace := agentTaskGrace
		t.Cleanup(func() { agentTaskGrace = grace })
		agentTaskGrace = 30 * time.Second
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		a.awaySignals.Store(0)
		onAway(t, func(n int, _ string) {
			if n != 1 {
				return
			}
			cancel()
			go func() { // back once it lost the first TERM
				for a.awaySignals.Load() == 0 && t.Context().Err() == nil {
					time.Sleep(20 * time.Millisecond)
				}
				back()
			}()
		})
		p.plan(t, `trap 'echo TERM >>"$D/stopped"; exit 0' TERM; work first; printf all >"$D/away"; while :; do sleep 0.2; done`)
		r, e, code := p.awayTaskIn(t, ctx, a)
		if code != 130 || r.State != "interrupted" || p.read("stopped") != "TERM" || r.Commits != 1 || !r.Released || p.read("count") != "1" || a.awaySignals.Load() == 0 {
			t.Fatalf("exit %d, stopped %q\n%+v\n%s", code, p.read("stopped"), r, e)
		}
	})
}
