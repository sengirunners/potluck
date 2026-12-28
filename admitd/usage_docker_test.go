package admitd

import (
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"
)

// engine is a fake Docker engine on a Unix socket: a body per path, and
// paths that never answer.
type engine struct {
	t    *testing.T
	opts DockerOptions
	log  []string // of the source, read between Usage calls

	mu     sync.Mutex
	list   []string // the list's entries
	bodies map[string]string
	hangs  map[string]bool
	calls  []string
	now    time.Time
	end    chan bool
}

const (
	oldLabel, newLabel = `"dev.zm.run-target": "1"`, `"dev.potluck.run-target": "1"`
	listPath           = "/containers/json"
)

func newEngine(t *testing.T) *engine {
	e := &engine{t: t, bodies: map[string]string{}, hangs: map[string]bool{}, now: time.UnixMilli(1893456000000).UTC(), end: make(chan bool)}
	dir, err := os.MkdirTemp("/tmp", "admitd") // a socket's path must be short
	if err != nil {
		t.Fatal(err)
	}
	socket := filepath.Join(dir, "docker.sock")
	l, err := net.Listen("unix", socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &httptest.Server{Listener: l, Config: &http.Server{Handler: http.HandlerFunc(e.serve)}}
	srv.Start()
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socket)
	}}
	t.Cleanup(func() { close(e.end); tr.CloseIdleConnections(); srv.Close(); os.RemoveAll(dir) })
	e.opts = DockerOptions{Engine: &http.Client{Transport: tr}, Cgroups: fstest.MapFS{}, Wait: 20 * time.Second,
		Now:  func() time.Time { e.mu.Lock(); defer e.mu.Unlock(); return e.now },
		Logf: func(f string, a ...any) { e.log = append(e.log, fmt.Sprintf(f, a...)) }}
	return e
}

func (e *engine) serve(w http.ResponseWriter, r *http.Request) {
	e.mu.Lock()
	e.calls = append(e.calls, r.URL.Path)
	body, ok := e.bodies[r.URL.Path]
	if r.URL.Path == listPath && !ok {
		if r.URL.Query().Get("all") != "1" {
			e.t.Error("a list without the boxes that are being made:", r.URL)
		}
		body, ok = "["+strings.Join(e.list, ",")+"]", true
	}
	hangs := e.hangs[r.URL.Path]
	e.mu.Unlock()
	switch {
	case hangs:
		select {
		case <-e.end:
		case <-r.Context().Done():
		}
	case !ok:
		http.Error(w, `{"message": "no such container"}`, http.StatusNotFound)
	case body == "500":
		http.Error(w, `{"message": "it broke"}`, http.StatusInternalServerError)
	case strings.HasSuffix(body, "CUT"): // the connection ends in the middle of the body
		w.Header().Set("Content-Length", "100000")
		fmt.Fprint(w, strings.TrimSuffix(body, "CUT"))
	default:
		fmt.Fprint(w, body)
	}
}

func (e *engine) set(do func()) { e.mu.Lock(); defer e.mu.Unlock(); do() }

// container puts one on the list. A host of "" is a container the engine
// answers 404 for.
func (e *engine) container(id, name, labels, state, host string) {
	e.set(func() {
		e.list = append(e.list, fmt.Sprintf(`{"Id": %q, "Names": [%q], "Labels": {%s}, "State": %q}`, id, "/"+name, labels, state))
		if host != "" {
			e.bodies["/containers/"+id+"/json"] = `{"HostConfig": {` + host + `}}`
		}
	})
}

// uses writes a container's cgroup v2 files.
func (e *engine) uses(id string, usedMiB, cacheMiB int) {
	e.cgroup("system.slice/docker-"+id+".scope", "memory.current", "", usedMiB, cacheMiB)
}

func (e *engine) cgroup(dir, current, prefix string, usedMiB, cacheMiB int) {
	files := e.opts.Cgroups.(fstest.MapFS)
	files[dir+"/"+current] = &fstest.MapFile{Data: fmt.Appendf(nil, "%d\n", (usedMiB+cacheMiB)<<20)}
	files[dir+"/memory.stat"] = &fstest.MapFile{Data: fmt.Appendf(nil, "anon 5\n%sactive_file %d\n%sinactive_file %d\nfile 99\n",
		prefix, cacheMiB<<20, prefix, 0)}
}

func (e *engine) source() *DockerUsage {
	e.t.Helper()
	d, err := NewDockerUsage(e.opts)
	if err != nil {
		e.t.Fatal(err)
	}
	return d
}

// lists checks the next listing's boxes, in any order.
func (e *engine) lists(d *DockerUsage, want ...Box) Usage {
	e.t.Helper()
	u := d.Usage()
	order := func(a, b Box) int { return cmp.Compare(fmt.Sprint(a), fmt.Sprint(b)) }
	got := slices.SortedFunc(slices.Values(u.Boxes), order)
	want = slices.SortedFunc(slices.Values(want), order)
	if !slices.Equal(got, want) {
		e.t.Fatalf("listed\n     %+v,\nwant %+v\nlog %q", got, want, e.log)
	}
	return u
}

func (e *engine) called(path string) (n int) {
	e.set(func() {
		for _, c := range e.calls {
			if c == path {
				n++
			}
		}
	})
	return n
}

func hostConfig(memGiB, vcpu int) string {
	return fmt.Sprintf(`"Memory": %d, "NanoCpus": %d`, memGiB<<30, vcpu*1_000_000_000)
}

func box(run string, memGiB, vcpu, usedMiB int) Box {
	return Box{Run: run, Limits: Amount{memGiB * gib, vcpu}, UsedMiB: usedMiB}
}

func TestDockerListsBoxesWithTheirLimits(t *testing.T) {
	e := newEngine(t)
	e.container("a1", "zmrt-0011aabb-r1", oldLabel, "running", hostConfig(8, 2))
	e.container("a2", "zmrt-0011aabb-r2", "", "created", `"Memory": 0, "NanoCpus": 0, "CpuQuota": 150000, "CpuPeriod": 100000`)
	e.container("a3", "zmrt-0011aabb-r3", oldLabel, "exited", hostConfig(1, 1))
	e.container("a4", "registry-mirror", "", "running", hostConfig(1, 1))
	e.container("a5", "odd", oldLabel, "paused", `"Memory": 536870912, "NanoCpus": 500000000`)
	e.container("a6", "potluck-0011aabb-r6", newLabel, "dead", hostConfig(1, 1))
	e.uses("a1", 3000, 700)
	e.uses("a5", 0, 0)
	d := e.source()
	want := []Box{box("r1", 8, 2, 3000), {Run: "r2", Limits: Amount{0, 2}}, {Limits: Amount{512, 1}}}
	if u := e.lists(d, want...); !u.At.Equal(e.now) {
		t.Fatal(u.At)
	}
	e.uses("a1", 3500, 100)
	e.set(func() { e.now = e.now.Add(5 * time.Second) })
	want[0].UsedMiB = 3500
	if u := e.lists(d, want...); !u.At.Equal(e.now) {
		t.Fatal(u.At)
	}
	if n := e.called("/containers/a1/json"); n != 1 {
		t.Errorf("limits that cannot change were read %d times", n)
	}
	for _, id := range []string{"a3", "a4", "a6"} {
		if e.called("/containers/"+id+"/json") != 0 {
			t.Errorf("%s was read: it is no box, or holds nothing", id)
		}
	}
}

func TestDockerListsOldAndNewNamesOnce(t *testing.T) {
	e := newEngine(t)
	one := hostConfig(1, 1)
	e.container("o1", "zmrt-0011aabb-old", oldLabel, "running", one)
	e.container("n1", "potluck-0011aabb-new", newLabel, "running", one)
	e.container("b1", "potluck-0011aabb-both", oldLabel+","+newLabel, "running", one)
	e.container("b1", "potluck-0011aabb-both", oldLabel+","+newLabel, "running", one)
	e.container("u1", "potluck-0011aabb-nolabel", "", "created", one)
	e.container("l1", "renamed-by-hand", newLabel, "running", one)
	e.container("x1", "potluck-registry", "", "running", one)
	e.container("x2", "potluck-0011aabb-gone", newLabel, "exited", one)
	for _, id := range []string{"o1", "n1", "b1", "l1"} {
		e.uses(id, 100, 0)
	}
	u := e.lists(e.source(), box("old", 1, 1, 100), box("new", 1, 1, 100), box("both", 1, 1, 100), box("nolabel", 1, 1, 0), box("", 1, 1, 100))

	// Each lease finds its own box by the run id, and each pair counts once.
	s := State{Leases: map[string]Lease{}}
	for i, run := range []string{"old", "new", "both"} {
		id := fmt.Sprint(i)
		s.Leases[id] = Lease{ID: id, Run: runOf("zm:t/" + run), VCPU: 1, MemoryMiB: 512, Seq: i + 1}
	}
	b := Core{Config: mustConfig(t, baseConfig), Machine: machine}.books(s, View{Look: Look{Usage: u}})
	if b.held != (Amount{5 * gib, 5}) {
		t.Fatalf("held %+v", b.held)
	}
	for _, h := range b.leases {
		if h.size != (Amount{gib, 1}) || h.growMiB != gib-100 {
			t.Errorf("a lease without its box: %+v", h)
		}
	}
}

// What cannot be read of a box is unknown. The box is there all the same.
func TestDockerUnreadableBox(t *testing.T) {
	unread := Box{Run: "r1", UsedUnknown: true}
	for _, c := range []struct {
		name string
		do   func(e *engine)
		want Box
	}{
		{"nothing answers", func(e *engine) { e.bodies["/containers/a1/json"] = "500" }, unread},
		{"garbage", func(e *engine) { e.bodies["/containers/a1/json"] = "<html>" }, unread},
		{"half an answer", func(e *engine) { e.bodies["/containers/a1/json"] = `{"HostConfig": {"Memory": 1073CUT` }, unread},
		{"an answer without limits", func(e *engine) { e.bodies["/containers/a1/json"] = `{}` }, unread},
		{"a limit that is no number", func(e *engine) { e.bodies["/containers/a1/json"] = `{"HostConfig": {"Memory": "8g"}}` }, unread},
		{"only the limits", func(e *engine) { e.uses("a1", 300, 0); e.bodies["/containers/a1/json"] = "500" }, Box{Run: "r1", UsedMiB: 300}},
		{"only the use", func(e *engine) {}, Box{Run: "r1", Limits: Amount{8 * gib, 2}, UsedUnknown: true}},
		{"no limit is set", func(e *engine) {
			e.uses("a1", 300, 0)
			e.bodies["/containers/a1/json"] = `{"HostConfig": {"Memory": 0, "NanoCpus": 0}}`
		},
			Box{Run: "r1", UsedMiB: 300}},
		{"one limit is set", func(e *engine) {
			e.uses("a1", 300, 0)
			e.bodies["/containers/a1/json"] = `{"HostConfig": {"Memory": 1, "CpuQuota": -1}}`
		}, Box{Run: "r1", Limits: Amount{MemoryMiB: 1}, UsedMiB: 300}},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEngine(t)
			e.container("a1", "zmrt-0011aabb-r1", oldLabel, "running", hostConfig(8, 2))
			e.bodies["/containers/a1/stats"] = "500"
			c.do(e)
			d := e.source()
			e.lists(d, c.want)
			// What was not whole is read again.
			e.set(func() { e.bodies["/containers/a1/json"] = `{"HostConfig": {` + hostConfig(8, 2) + `}}` })
			e.uses("a1", 400, 0)
			e.lists(d, box("r1", 8, 2, 400))
		})
	}
}

// Where a box's memory is read, and that its page cache is not in it.
func TestDockerMemory(t *testing.T) {
	const parent = "potluck-00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff.slice"
	stats := func(s string) func(*engine) {
		return func(e *engine) { e.bodies["/containers/a1/stats"] = `{"memory_stats": {` + s + `}}` }
	}
	used := box("r1", 8, 2, 300)
	unread := Box{Run: "r1", Limits: Amount{8 * gib, 2}, UsedUnknown: true}
	inParent := hostConfig(8, 2) + `, "CgroupParent": "` + parent + `"`
	for _, c := range []struct {
		name, host string
		do         func(e *engine)
		want       Box
	}{
		{"v2, systemd", "", func(e *engine) { e.uses("a1", 300, 5000) }, used},
		{"v2, cgroupfs", "", func(e *engine) { e.cgroup("docker/a1", "memory.current", "", 300, 5000) }, used},
		{"v1, cgroupfs", "", func(e *engine) { e.cgroup("memory/docker/a1", "memory.usage_in_bytes", "total_", 300, 5000) }, used},
		{"v1, systemd", "", func(e *engine) {
			e.cgroup("memory/system.slice/docker-a1.scope", "memory.usage_in_bytes", "total_", 300, 5000)
		}, used},
		{"the engine's stats, v2", "", stats(`"usage": 314573824, "stats": {"active_file": 1000, "inactive_file": 0}`), used},
		{"the engine's stats, v1", "", stats(`"usage": 314574824, "stats": {"active_file": 5, "inactive_file": 5, "total_active_file": 1000, "total_inactive_file": 1000}`), used},
		{"stats of a box that is stopping", "", stats(``), unread},
		{"stats that do not say what is cache", "", stats(`"usage": 314572800`), unread},
		{"a cgroup that does not say what is cache", "", func(e *engine) {
			e.uses("a1", 300, 5000)
			e.opts.Cgroups.(fstest.MapFS)["system.slice/docker-a1.scope/memory.stat"].Data = []byte("anon 5\n")
		}, unread},
		{"a parent of its own, at the host budget", inParent, func(e *engine) {
			e.cgroup("potluck.slice/"+parent, "memory.current", "", 9000, 50)
			files := e.opts.Cgroups.(fstest.MapFS)
			files["potluck.slice/"+parent+"/memory.max"] = &fstest.MapFile{Data: fmt.Appendf(nil, "%d\n", 10<<30)}
			files["potluck.slice/"+parent+"/cpu.max"] = &fstest.MapFile{Data: []byte("300000 100000\n")}
		}, box("r1", 10, 3, 9000)},
		{"a parent that cannot be read, never its guest's own word", inParent,
			stats(`"usage": 314573824, "stats": {"active_file": 1000, "inactive_file": 0}`), unread},
	} {
		t.Run(c.name, func(t *testing.T) {
			e := newEngine(t)
			e.container("a1", "potluck-0011aabb-r1", newLabel, "running", cmp.Or(c.host, hostConfig(8, 2)))
			c.do(e)
			if e.bodies["/containers/a1/stats"] == "" {
				e.bodies["/containers/a1/stats"] = "500"
			}
			e.lists(e.source(), c.want)
		})
	}
}

// A host budget that is there only in part is read again until it is whole.
func TestDockerBudgetWrittenLate(t *testing.T) {
	const parent = "potluck-00112233445566778899aabbccddeeff00112233445566778899aabbccddeeff.slice"
	e := newEngine(t)
	e.container("a1", "potluck-0011aabb-r1", newLabel, "running", hostConfig(8, 2)+`, "CgroupParent": "`+parent+`"`)
	e.cgroup("potluck.slice/"+parent, "memory.current", "", 9000, 50)
	files := e.opts.Cgroups.(fstest.MapFS)
	d := e.source()
	e.lists(d, box("r1", 8, 2, 9000))
	files["potluck.slice/"+parent+"/memory.max"] = &fstest.MapFile{Data: fmt.Appendf(nil, "%d\n", 10<<30)}
	files["potluck.slice/"+parent+"/cpu.max"] = &fstest.MapFile{Data: []byte("max 100000\n")}
	e.lists(d, box("r1", 10, 2, 9000))
	files["potluck.slice/"+parent+"/cpu.max"] = &fstest.MapFile{Data: []byte("300000 100000\n")}
	e.lists(d, box("r1", 10, 3, 9000))
	e.lists(d, box("r1", 10, 3, 9000))
	if n := e.called("/containers/a1/json"); n != 3 {
		t.Fatalf("the container was read %d times, want 3: once whole it is kept", n)
	}
}

// A box that goes between the list and its own reads is no error and no box.
func TestDockerVanishedBox(t *testing.T) {
	e := newEngine(t)
	e.container("a1", "potluck-0011aabb-r1", newLabel, "running", hostConfig(8, 2))
	e.container("a2", "potluck-0011aabb-r2", newLabel, "running", "") // gone before its limits are read
	e.uses("a1", 300, 0)
	d := e.source()
	e.lists(d, box("r1", 8, 2, 300))
	e.set(func() { delete(e.bodies, "/containers/a1/json") }) // gone before its use is, its limits known
	clear(e.opts.Cgroups.(fstest.MapFS))
	e.set(func() { e.now = e.now.Add(5 * time.Second) })
	if u := e.lists(d); !u.At.Equal(e.now) || len(e.log) > 0 {
		t.Fatal(u.At, e.log)
	}
}

// A listing that fails leaves the last one, with the time it began.
func TestDockerListThatFails(t *testing.T) {
	for name, body := range map[string]string{"an error": "500", "garbage": "<html>", "half a list": `[{"Id": "a1", "NaCUT`, "cut at an entry": `[{"Id": "a1"},`,
		"no list": `{"message": "hello"}`, "null": "null", "an entry that is none": `[null]`, "an entry without an id": `[{"Names": ["/zmrt-0011aabb-r1"]}]`} {
		t.Run(name, func(t *testing.T) {
			e := newEngine(t)
			e.container("a1", "potluck-0011aabb-r1", newLabel, "running", hostConfig(8, 2))
			e.uses("a1", 300, 0)
			d := e.source()
			e.set(func() { e.bodies[listPath] = body })
			if u := e.lists(d); !u.At.IsZero() {
				t.Fatal("a listing that never was:", u)
			}
			e.set(func() { delete(e.bodies, listPath) })
			began := e.now
			e.lists(d, box("r1", 8, 2, 300))
			e.set(func() { e.bodies[listPath] = body })
			for range 3 {
				e.set(func() { e.now = e.now.Add(5 * time.Second) })
				if u := e.lists(d, box("r1", 8, 2, 300)); !u.At.Equal(began) {
					t.Fatal("an old listing with a new time:", u.At)
				}
			}
			if len(e.log) != 3 { // it fails, it is back, it fails: each once
				t.Fatalf("%q", e.log)
			}
			e.set(func() { delete(e.bodies, listPath); e.list = nil })
			if u := e.lists(d); !u.At.Equal(e.now) {
				t.Fatal("an engine without boxes:", u.At)
			}
		})
	}
}

// quick is a source that waits only a little, with one box it has listed.
func quick(t *testing.T) (*engine, *DockerUsage) {
	e := newEngine(t)
	e.container("a1", "potluck-0011aabb-r1", newLabel, "running", hostConfig(8, 2))
	e.uses("a1", 300, 0)
	d := e.source()
	e.lists(d, box("r1", 8, 2, 300))
	d.opts.Wait = 400 * time.Millisecond
	return e, d
}

func inTime(t *testing.T, d *DockerUsage, do func()) {
	t.Helper()
	start := time.Now()
	do()
	if took := time.Since(start); took > d.opts.Wait+2*time.Second { // 2 s for a busy test machine
		t.Fatalf("took %v of %v", took, d.opts.Wait)
	}
}

func TestDockerListThatHangs(t *testing.T) {
	e, d := quick(t)
	began := e.now
	e.set(func() { e.hangs[listPath] = true; e.now = e.now.Add(5 * time.Second) })
	inTime(t, d, func() {
		if u := e.lists(d, box("r1", 8, 2, 300)); !u.At.Equal(began) {
			t.Fatal(u.At)
		}
	})
	d.opts.Wait = 20 * time.Second
	e.set(func() { e.hangs[listPath] = false })
	if u := e.lists(d, box("r1", 8, 2, 300)); !u.At.Equal(e.now) {
		t.Fatal("it never came back:", u.At)
	}
}

// Boxes that hang are unknown. They take neither the listing nor the others
// with them.
func TestDockerBoxesThatHang(t *testing.T) {
	e, d := quick(t)
	d.opts.Wait = 2 * time.Second
	want := []Box{box("r1", 8, 2, 300)}
	for i := range 2 * dockerReads {
		id := fmt.Sprint("h", i)
		e.container(id, "potluck-0011aabb-"+id, newLabel, "running", hostConfig(1, 1))
		e.set(func() { e.hangs["/containers/"+id+"/json"] = true })
		want = append(want, Box{Run: id, UsedUnknown: true})
	}
	for i := range 3 { // these answer, whatever they had to wait behind
		id := fmt.Sprint("n", i)
		e.container(id, "potluck-0011aabb-"+id, newLabel, "running", hostConfig(1, 1))
		e.uses(id, 50, 0)
		want = append(want, box(id, 1, 1, 50))
	}
	e.set(func() { e.now = e.now.Add(5 * time.Second) })
	inTime(t, d, func() {
		if u := e.lists(d, want...); !u.At.Equal(e.now) {
			t.Fatal(u.At)
		}
	})
}

// Files that hang cannot be given up on, so the listing is, and the next one
// waits until they are done.
func TestDockerFilesThatHang(t *testing.T) {
	e, d := quick(t)
	began, files := e.now, d.opts.Cgroups
	held := &heldFiles{FS: files, free: make(chan bool)}
	d.opts.Cgroups = held
	e.set(func() { e.now = e.now.Add(5 * time.Second) })
	for range 3 {
		inTime(t, d, func() {
			if u := e.lists(d, box("r1", 8, 2, 300)); !u.At.Equal(began) {
				t.Fatal(u.At)
			}
		})
	}
	if n := e.called(listPath); n != 2 {
		t.Fatalf("%d lists asked for, want the good one and one that hangs", n)
	}
	close(held.free)
	for until := time.Now().Add(20 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if u := d.Usage(); u.At.Equal(e.now) && e.called(listPath) > 2 {
			return
		}
		if time.Now().After(until) {
			t.Fatal("never listed again")
		}
	}
}

type heldFiles struct {
	fs.FS
	free chan bool
}

func (h *heldFiles) Open(name string) (fs.File, error) {
	<-h.free
	return h.FS.Open(name)
}

func TestDockerOptions(t *testing.T) {
	good := newEngine(t).opts
	for _, spoil := range []func(o *DockerOptions){func(o *DockerOptions) { o.Engine = nil }, func(o *DockerOptions) { o.Cgroups = nil }, func(o *DockerOptions) { o.Wait = 0 }} {
		o := good
		spoil(&o)
		if _, err := NewDockerUsage(o); err == nil {
			t.Errorf("took %+v", o)
		}
	}
	good.Now, good.Logf = nil, nil
	d, err := NewDockerUsage(good)
	if err != nil {
		t.Fatal(err)
	}
	if u := d.Usage(); time.Since(u.At) > time.Minute {
		t.Fatal(u.At)
	}
}
