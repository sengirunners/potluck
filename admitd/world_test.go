package admitd

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/admissionapi"
	"github.com/sengirunners/potluck/hostguard"
)

const gib = 1024

// serving is what a config must have and the core does not read.
const serving = `
[listen]
addr = "127.0.0.1:9000"
[leases]
file = "/var/lib/admission/leases.json"
[docker]
list_wait_s = 2
`

// baseConfig is the policy the scenarios start from: a host of 100 GiB and
// 40 vCPU, of which boxes may hold half. The parts every scenario does not
// want are switched on by adding to it.
const baseConfig = serving + `
[readings]
look_every_s = 3
max_age_s = 10
window_s = 20
[[guard]]
name = "mem"
close = 69.5
reopen = 64.5
[[guard]]
name = "cpu"
close = 89.5
reopen = 79.5
[[guard]]
name = "cpu_pressure"
close = 39.95
reopen = 24.95
busy_close = 59.5
busy_reopen = 49.5
[[guard]]
name = "iowait"
close = 29.5
reopen = 14.5
[[guard]]
name = "net"
interface = "net0"
close = 200
reopen = 150
[[tenant]]
name = "the pool"
token_file = "/etc/admission/pool-token"
max_age_s = 10
[reclaim]
every_s = 10
cooldown_s = 300
[boxes]
share_mem_pct = 50
share_vcpu_pct = 50
usage_max_age_s = 20
ttl_max_s = 1800
retry_s = 20
gap_mem_mib = 500
`

const (
	twoProtected = "protected = 2\nspared_by = [\"net\", \"cpu\", \"cpu_pressure\"]\n"
	reserve      = "reserve_mem_mib = 32768\nreserve_vcpu = 8\n"
	pacing       = "[pacing]\nadmit_pct = 60\nper_box_mbit = 35\nramp_s = 60\nhold_box_mbit = 110\n"
)

var machine = Amount{100 * gib, 40}

func mustConfig(t testing.TB, src string) Config {
	t.Helper()
	c, err := ParseConfig(src)
	if err != nil {
		t.Fatalf("%v\n%s", err, src)
	}
	return c
}

// world is a host in memory: its load, its boxes, the pool beside them, and
// a holder that renews when told to.
type world struct {
	t    testing.TB
	core Core
	now  time.Time
	s    State
	v    View

	baseMiB                    int // real memory everything but the boxes holds
	cpu, pressure, iowait, net float64
	unread                     map[hostguard.Name]bool
	boxes                      map[string]*Box
	pool                       Statement // At is set by tick
	poolSilent, listingFails   bool
	lag                        int       // looks until a listing arrives
	listings                   []listing // on their way, oldest first
	usage                      listing   // the last that arrived
	ids                        int
	lease                      map[string]string // run -> lease id
	script                     *script           // of what happens, nil for none
}

// listing is a Usage and the host as it was then.
type listing struct {
	Usage
	memory  hostguard.Reading
	baseMiB int
}

func newWorld(t testing.TB, config string) *world { return newScriptedWorld(t, config, nil) }

func newScriptedWorld(t testing.TB, config string, script *script) *world {
	w := &world{script: script, t: t, core: Core{Config: mustConfig(t, config), Machine: machine}, now: time.UnixMilli(1893456000000).UTC(),
		baseMiB: 10 * gib, cpu: 70, boxes: map[string]*Box{}, lease: map[string]string{}, unread: map[hostguard.Name]bool{},
		pool: Statement{Room: Amount{400 * gib, 80}}}
	script.start(w, config)
	// Long enough ago that every guard has been open for the whole cooldown.
	w.tick()
	w.wait(400)
	return w
}

func (w *world) look() Look {
	used := w.baseMiB
	u := listing{Usage: Usage{At: w.now}, baseMiB: w.baseMiB}
	for _, b := range w.boxes {
		used += b.UsedMiB
		u.Boxes = append(u.Boxes, *b)
	}
	r := func(g hostguard.Name, v float64) hostguard.Reading {
		if w.unread[g] {
			return hostguard.Failed(hostguard.ErrNoRate)
		}
		return hostguard.Measured(v)
	}
	u.memory = r(hostguard.Memory, 100*float64(used)/float64(machine.MemoryMiB))
	if !w.listingFails {
		w.listings = append(w.listings, u)
		if late := len(w.listings) - 1 - w.lag; late >= 0 {
			w.usage, w.listings = w.listings[late], w.listings[late+1:]
		}
	}
	if !w.poolSilent {
		w.pool.At = w.now
	}
	return Look{At: w.now, Before: w.v.At, Usage: w.usage.Usage, ListedMemory: w.usage.memory, Tenants: map[string]Statement{"the pool": w.pool},
		Readings: hostguard.Readings{Memory: u.memory,
			CPU: r(hostguard.CPU, w.cpu), CPUPressure: r(hostguard.CPUPressure, w.pressure),
			IOWait: r(hostguard.IOWait, w.iowait), Net: r(hostguard.Net, w.net)}}
}

// restart is what a new process knows: the file, and no listing or statement
// before its own first.
func (w *world) restart() {
	w.t.Helper()
	b, err := w.s.encode()
	if err != nil {
		w.t.Fatal(err)
	}
	s, dropped, err := decodeState(b)
	if err != nil || len(dropped) > 0 {
		w.t.Fatal(err, dropped)
	}
	if !reflect.DeepEqual(s.clone(), w.s.clone()) {
		w.t.Fatalf("the file lost something:\n got %+v\nwant %+v", s, w.s)
	}
	w.s, w.v, w.usage, w.listings, w.pool.At = s, View{}, listing{}, nil, time.Time{}
	w.script.add(w, map[string]any{"restart": true})
}

// tick is 5 seconds passing and a look.
func (w *world) tick() {
	w.t.Helper()
	w.now = w.now.Add(5 * time.Second)
	look := w.look()
	w.s, w.v = w.core.Step(w.s, look)
	w.script.look(w, look)
}

// wait is s seconds of ticks in which nobody renews.
func (w *world) wait(s int) {
	w.t.Helper()
	for range s / 5 {
		w.tick()
	}
}

func request(run string, memGiB, vcpu int) admissionapi.LeaseRequest {
	return admissionapi.LeaseRequest{Holder: "zm:t/" + run, MemoryMiB: memGiB * gib, VCPU: vcpu, TTLS: 120}
}

func (w *world) ask(run string, memGiB, vcpu int) Answer {
	w.ids++
	s, a := w.core.Grant(w.s, w.v, w.now, fmt.Sprintf("%016x", w.ids), request(run, memGiB, vcpu))
	w.s = s
	w.script.request(w, "ask", request(run, memGiB, vcpu), a)
	if admissionapi.Granted(a.Status) {
		w.lease[run] = a.Lease
	}
	return a
}

// start is a box asked for, granted and running with nothing used yet.
func (w *world) start(run string, memGiB, vcpu int) {
	w.t.Helper()
	w.granted(w.ask(run, memGiB, vcpu))
	w.boxes[run] = &Box{Run: run, Limits: Amount{memGiB * gib, vcpu}}
	w.now = w.now.Add(time.Second)
}

func (w *world) end(run string) {
	s, a := w.core.Release(w.s, w.now, w.lease[run])
	w.s = s
	w.script.request(w, "release", map[string]any{"holder": "zm:t/" + run}, a)
	delete(w.boxes, run)
}

func (w *world) renew(run string) int {
	s, a := w.core.Renew(w.s, w.now, w.lease[run], 120)
	w.s = s
	w.script.request(w, "renew", map[string]any{"holder": "zm:t/" + run, "ttl_s": 120}, a)
	return a.Status
}

// renews is every run's renewal, in order: "200 200 410".
func (w *world) renews(want string, runs ...string) {
	w.t.Helper()
	var got []string
	for _, r := range runs {
		got = append(got, fmt.Sprint(w.renew(r)))
	}
	if g := strings.Join(got, " "); g != want {
		w.t.Fatalf("renewals of %v: %s, want %s", runs, g, want)
	}
}

// obey renews and ends the boxes that are wanted back, as their holder does.
func (w *world) obey(runs ...string) {
	for _, r := range runs {
		if w.renew(r) != 200 {
			w.end(r)
		}
	}
}

func (w *world) granted(a Answer) {
	w.t.Helper()
	if a.Status != 201 {
		w.t.Fatalf("answer %+v, want a new lease", a)
	}
}

// refused checks a 409 whose reason holds part.
func (w *world) refused(a Answer, part string) {
	w.t.Helper()
	if a.Status != 409 || !strings.Contains(a.Reason, part) || a.RetryS <= 0 {
		w.t.Fatalf("answer %+v, want 409 with %q", a, part)
	}
}

func (w *world) held() Amount { return w.core.books(w.s, w.v).held }

func (w *world) holds(memGiB, vcpu int) {
	w.t.Helper()
	if got, want := w.held(), (Amount{memGiB * gib, vcpu}); got != want {
		w.t.Fatalf("the boxes hold %+v, want %+v", got, want)
	}
}

// with is baseConfig with keys added to [boxes] (its last table) and tables.
func with(more ...string) string { return baseConfig + strings.Join(more, "") }

// set is src with one line replaced.
func set(t testing.TB, src, line, by string) string {
	t.Helper()
	if strings.Count(src, line) != 1 {
		t.Fatalf("%q is in the config %d times", line, strings.Count(src, line))
	}
	return strings.Replace(src, line, by, 1)
}

func (w *world) reconfigure(src string) {
	w.core.Config = mustConfig(w.t, src)
	w.script.add(w, map[string]any{"config": src})
}

type scenario struct {
	name   string
	config string
	do     func(w *world)
}

func play(t *testing.T, ss []scenario) {
	for _, s := range ss {
		t.Run(s.name, func(t *testing.T) {
			if s.config == "" {
				s.config = baseConfig
			}
			script := &script{}
			s.do(newScriptedWorld(t, s.config, script))
			if !t.Failed() {
				script.replay(t)
			}
		})
	}
}
