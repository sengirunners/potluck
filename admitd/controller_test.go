package admitd

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/sengirunners/potluck/admissionapi"
)

// host is the fakes a Controller runs on: /proc as files, the usage source
// and the tenants' statements.
type host struct {
	t     *testing.T
	opts  Options
	now   time.Time
	usage []Box
	pool  Statement
	log   []string

	leaseFile, poolToken string
}

func (h *host) Usage() Usage { return Usage{At: h.now, Boxes: h.usage} }

func newHost(t *testing.T, config string) *host {
	dir := t.TempDir()
	h := &host{t: t, leaseFile: filepath.Join(dir, "leases.json"), poolToken: filepath.Join(dir, "pool-token"), now: time.UnixMilli(1893456000000), pool: Statement{Room: Amount{400 * gib, 80}}}
	h.opts = Options{ConfigFile: filepath.Join(dir, "admission.toml"),
		Machine: machine, Root: fstest.MapFS{}, Usage: h, Now: func() time.Time { return h.now },
		Logf: func(f string, a ...any) { h.log = append(h.log, fmt.Sprintf(f, a...)) }}
	h.write(h.poolToken, "pool-secret")
	h.write(h.opts.ConfigFile, config)
	h.used(10)
	return h
}

// write writes a file, a config's paths made the test's own.
func (h *host) write(path, s string) {
	h.t.Helper()
	s = strings.NewReplacer("/etc/admission/pool-token", h.poolToken, "/var/lib/admission/leases.json", h.leaseFile).Replace(s)
	if err := os.WriteFile(path, []byte(s), 0o600); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) used(pct int) {
	h.opts.Root.(fstest.MapFS)["proc/meminfo"] = &fstest.MapFile{Data: fmt.Appendf(nil, "MemTotal: 1000 kB\nMemAvailable: %d kB\n", 1000-10*pct)}
}

func (h *host) open() *Controller {
	h.t.Helper()
	c, err := Open(h.opts)
	if err != nil {
		h.t.Fatal(err)
	}
	h.t.Cleanup(c.Close)
	return c
}

func (h *host) tick(c *Controller) {
	h.t.Helper()
	h.now = h.now.Add(5 * time.Second)
	c.State("the pool", h.pool)
	if err := c.Tick(); err != nil {
		h.t.Fatal(err)
	}
}

func (h *host) ask(c *Controller, run string) Answer {
	return c.Grant(admissionapi.LeaseRequest{Holder: "zm:t/" + run, MemoryMiB: 4096, VCPU: 2, TTLS: 120})
}

// memOnly is a host with the mem guard alone: no rates to wait for.
const memOnly = serving + `
[readings]
look_every_s = 3
max_age_s = 10
[[guard]]
name = "mem"
close = 69.5
reopen = 64.5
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

// A statement counts from its answer on, not from the next look: its tenant
// starts work on it at once.
func TestAskAfterAStatement(t *testing.T) {
	const room = 90 * gib
	for _, c := range []struct {
		name       string
		look, last Statement // Room is the same in all
		usedPct    int       // of the host at last; 10 at the look
		askGiB     int
		status     int
	}{
		{"held", Statement{}, Statement{Held: Amount{80 * gib, 1}}, 10, 32, 409},
		{"need", Statement{}, Statement{Need: Amount{80 * gib, 1}}, 10, 32, 409},
		{"spare", Statement{}, Statement{Spare: Amount{80 * gib, 1}}, 10, 32, 409},
		{"grow", Statement{}, Statement{GrowMiB: 60 * gib}, 10, 32, 409},
		{"no longer needed", Statement{Need: Amount{80 * gib, 1}}, Statement{}, 10, 32, 409}, // until the next look
		{"nothing new", Statement{}, Statement{}, 10, 32, 201},
		// What was used since is in the reading taken with the statement.
		{"less to grow", Statement{GrowMiB: 40 * gib}, Statement{}, 10, 32, 409},
		{"grown, and spare", Statement{GrowMiB: 40 * gib}, Statement{Spare: Amount{16 * gib, 1}}, 50, 16, 409},
		{"started and grown, and spare", Statement{Need: Amount{30 * gib, 1}}, Statement{Held: Amount{30 * gib, 1}, Spare: Amount{30 * gib, 1}}, 40, 4, 409},
		{"started", Statement{Need: Amount{40 * gib, 1}}, Statement{Held: Amount{40 * gib, 1}, GrowMiB: 40 * gib}, 10, 16, 201},
		// Another job in the place of one that ended before the look, and has
		// taken all of its memory; and the same job, still at its work.
		{"replaced", Statement{Held: Amount{40 * gib, 1}}, Statement{Held: Amount{40 * gib, 1}}, 50, 30, 409},
		{"the same", Statement{Held: Amount{40 * gib, 1}}, Statement{Held: Amount{40 * gib, 1}}, 10, 30, 201},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHost(t, memOnly)
			k := h.open()
			c.look.Room, c.last.Room = Amount{room, 80}, Amount{room, 80}
			h.pool = c.look
			h.tick(k)
			h.used(c.usedPct)
			k.State("the pool", c.last)
			if a := k.Grant(request("r1", c.askGiB, 2)); a.Status != c.status {
				t.Fatalf("%+v, want %d", a, c.status)
			}
		})
	}
	// The next look's reading takes the place of the statement's.
	hs := newHost(t, memOnly)
	k := hs.open()
	hs.tick(k)
	hs.used(60)
	k.State("the pool", hs.pool)
	if a := k.Grant(request("r1", 32, 2)); a.Status != 409 {
		t.Fatal(a)
	}
	hs.used(10)
	if err := k.Tick(); err != nil {
		t.Fatal(err)
	}
	if a := k.Grant(request("r1", 32, 2)); a.Status != 201 {
		t.Fatal(a)
	}
	// The other way round: a tenant is told of a lease the last look knows
	// nothing of.
	h := newHost(t, memOnly)
	c := h.open()
	h.tick(c)
	if a := h.ask(c, "r1"); a.Status != 201 {
		t.Fatal(a)
	}
	if got := c.State("the pool", h.pool); got.Held != (Amount{4096, 2}) || got.GrowMiB != 4096 {
		t.Fatalf("%+v", got)
	}
}

func TestControllerRestart(t *testing.T) {
	h := newHost(t, memOnly)
	c := h.open()
	if a := h.ask(c, "r1"); a.Status != 409 || a.RetryS != 5 {
		t.Fatal("before a look:", a)
	}
	h.tick(c)
	r1, r2 := h.ask(c, "r1"), h.ask(c, "r2")
	if r1.Status != 201 || r2.Status != 201 || r1.Lease == r2.Lease {
		t.Fatal(r1, r2)
	}
	h.now = h.now.Add(time.Second)
	h.used(75)
	h.tick(c)
	if fi, err := os.Stat(h.leaseFile); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatal(fi.Mode(), err)
	}

	if _, err := Open(h.opts); err == nil || !strings.Contains(err.Error(), "another admission controller (pid ") {
		t.Fatal("a second controller opened the lease file:", err)
	}
	c.Close()
	c = h.open()
	// The mark, the closed side of the guard and the cooldown are the file's.
	first, second := c.Renew(r1.Lease, admissionapi.RenewRequest{TTLS: 120}), c.Renew(r2.Lease, admissionapi.RenewRequest{TTLS: 120})
	if first.Status+second.Status != 200+410 {
		t.Fatal(first, second)
	}
	h.used(67) // under close, over reopen: still closed for the one that closed it
	h.tick(c)
	if a := h.ask(c, "r3"); a.Status != 409 || !strings.Contains(a.Reason, "memory is at its limit") {
		t.Fatal(a)
	}
	h.used(10)
	h.tick(c)
	if a := h.ask(c, "r3"); a.Status != 409 || a.RetryS != 300 || !strings.Contains(a.Reason, "settling") {
		t.Fatal(a)
	}
	c.Close()
	h.now = h.now.Add(10 * time.Minute)
	c = h.open()
	h.tick(c)
	if a := c.Renew(r1.Lease, admissionapi.RenewRequest{TTLS: 120}); a.Status != 404 {
		t.Fatal("lapsed while it was down:", a)
	}
	if log := strings.Join(h.log, "\n"); !strings.Contains(log, "is wanted back: memory is at its limit") || !strings.Contains(log, "lapsed") || !strings.Contains(log, "refused") {
		t.Fatal(log)
	}
}

func TestControllerKeepsTheLastGoodConfig(t *testing.T) {
	h := newHost(t, memOnly)
	h.write(h.opts.ConfigFile, "nonsense")
	if _, err := Open(h.opts); err == nil {
		t.Fatal("started without a config")
	}
	h.write(h.opts.ConfigFile, memOnly)
	c := h.open()
	h.tick(c)
	r1 := h.ask(c, "r1")
	h.write(h.opts.ConfigFile, strings.Replace(memOnly, "share_mem_pct = 50", "share_mem_pct = 5O", 1))
	if err := c.Reload(); err == nil {
		t.Fatal("a typo loaded")
	}
	h.tick(c)
	if a := h.ask(c, "r2"); a.Status != 409 || !strings.Contains(a.Reason, "config does not load") || a.RetryS != 20 {
		t.Fatal(a)
	}
	if a := h.ask(c, "r1"); a.Status != 200 || a.Lease != r1.Lease {
		t.Fatal(a)
	}
	if a := c.Renew(r1.Lease, admissionapi.RenewRequest{TTLS: 120}); a.Status != 200 {
		t.Fatal(a)
	}
	h.write(h.opts.ConfigFile, strings.Replace(memOnly, "close = 69.5", "close = 65", 1))
	if err := c.Reload(); err != nil {
		t.Fatal(err)
	}
	if a := h.ask(c, "r2"); a.Status != 409 {
		t.Fatal("granted on a look the new guards never took:", a)
	}
	h.tick(c)
	if a := h.ask(c, "r2"); a.Status != 201 {
		t.Fatal(a)
	}
	if a := c.Release(r1.Lease); a.Status != 204 {
		t.Fatal(a)
	}
}

// unwritable makes a directory refuse new files until the test ends or the
// answer is called.
func unwritable(t *testing.T, dir string) (undo func()) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("root writes everywhere")
	}
	undo = func() { os.Chmod(dir, 0o700) }
	t.Cleanup(undo)
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	return undo
}

// A controller started again on a full or read-only disk keeps the leases it
// reads: not starting would end every healthy box.
func TestControllerStartsWithoutSaving(t *testing.T) {
	h := newHost(t, memOnly)
	c := h.open()
	h.tick(c)
	r1 := h.ask(c, "r1")
	c.Close()
	undo := unwritable(t, filepath.Dir(h.leaseFile))
	c = h.open()
	if a := h.ask(c, "r2"); a.Status != 409 {
		t.Fatal(a)
	}
	h.now = h.now.Add(5 * time.Second)
	if err := c.Tick(); err == nil {
		t.Fatal("a look that did not save said nothing")
	}
	if a := h.ask(c, "r2"); a.Status != 409 || !strings.Contains(a.Reason, "cannot save") {
		t.Fatal(a)
	}
	if a := c.Renew(r1.Lease, admissionapi.RenewRequest{TTLS: 120}); a.Status != 200 {
		t.Fatal(a)
	}
	undo()
	h.tick(c)
	if a := h.ask(c, "r2"); a.Status != 201 {
		t.Fatal(a)
	}
}

// The file is the next controller's once this one has closed.
func TestClosedController(t *testing.T) {
	h := newHost(t, memOnly)
	c := h.open()
	h.tick(c)
	r1 := h.ask(c, "r1")
	c.Close()
	next := h.open()
	c.Close() // again: it must not give up the next one's lock
	h.tick(next)
	r2 := h.ask(next, "r2")
	h.now = h.now.Add(time.Second)
	if err := c.Tick(); err == nil {
		t.Error("a closed controller took a look")
	}
	for _, a := range []Answer{h.ask(c, "r3"), c.Renew(r1.Lease, admissionapi.RenewRequest{TTLS: 120}), c.Release(r1.Lease)} {
		if a.Status != 503 {
			t.Error(a)
		}
	}
	if err := c.store.Save(State{}); err == nil {
		t.Error("a closed store saved")
	}
	b, err := os.ReadFile(h.leaseFile)
	if err != nil {
		t.Fatal(err)
	}
	if s, _, err := decodeState(b); err != nil || len(s.Leases) != 2 || s.Leases[r2.Lease].ID == "" {
		t.Fatal(s, err)
	}
	if _, err := Open(h.opts); err == nil {
		t.Fatal("the lock went with the closed controller")
	}
}

// A lease the file does not hold is not granted; one that is held renews.
func TestControllerThatCannotSave(t *testing.T) {
	h := newHost(t, memOnly)
	c := h.open()
	h.tick(c)
	r1 := h.ask(c, "r1")
	dir := filepath.Dir(h.leaseFile)
	if err := os.Rename(dir, dir+".away"); err != nil {
		t.Fatal(err)
	}
	if a := h.ask(c, "r2"); a.Status != 409 || !strings.Contains(a.Reason, "cannot save") || a.Lease != "" {
		t.Fatal(a)
	}
	if a := c.Renew(r1.Lease, admissionapi.RenewRequest{TTLS: 120}); a.Status != 200 {
		t.Fatal(a)
	}
	if err := os.Rename(dir+".away", dir); err != nil {
		t.Fatal(err)
	}
	h.tick(c)
	if a := h.ask(c, "r2"); a.Status != 201 {
		t.Fatal(a)
	}
}

// Leases of a file without "seq" are in the order of "granted", after those
// that have one.
func TestLeaseOrderFromAFile(t *testing.T) {
	entry := func(id string, granted int, seq string) string {
		return fmt.Sprintf(`"%s": {"id": "%[1]s", "holder": "zm:t/%[1]s", "run": "%[1]s", "vcpu": 1, "mib": 1024, "ttl": 120,
			"granted": %d, "expires": 1893456120, "revoked": null%s}`, id, granted, seq)
	}
	a, b, c := "000000000000000a", "000000000000000b", "000000000000000c"
	for _, x := range []struct{ file, want string }{
		{entry(a, 300, "") + "," + entry(b, 100, "") + "," + entry(c, 200, ""), b + c + a},
		{entry(a, 300, `, "seq": 4`) + "," + entry(b, 100, "") + "," + entry(c, 200, `, "seq": 7`), a + c + b},
	} {
		s, dropped, err := decodeState([]byte("{" + x.file + "}"))
		if err != nil || len(dropped) > 0 {
			t.Fatal(dropped, err)
		}
		got := ""
		for _, l := range s.oldest() {
			got += l.ID
			if l.Seq <= 0 || l.Seq >= s.nextSeq() {
				t.Errorf("%s has number %d, the next one %d", l.ID, l.Seq, s.nextSeq())
			}
		}
		if got != x.want {
			t.Errorf("order %s, want %s", got, x.want)
		}
	}
}

// A listing is matched with the memory reading taken nearest its start, not
// with the one of the look that uses it.
func TestControllerMatchesAListingWithItsMemory(t *testing.T) {
	h := newHost(t, memOnly)
	h.pool.Need.MemoryMiB = 27 * gib
	src := &lateUsage{}
	h.opts.Usage = src
	list := func(usedGiB int) {
		src.next = Usage{At: h.now, Boxes: []Box{{Run: "r1", Limits: Amount{16 * gib, 2}, UsedMiB: usedGiB * gib}, {Run: "r2", Limits: Amount{16 * gib, 2}}}}
	}
	src.last = Usage{At: h.now}
	c := h.open()
	h.pool.Need.MemoryMiB = 0
	h.tick(c)
	var ids []string
	for _, run := range []string{"r1", "r2"} {
		a := c.Grant(admissionapi.LeaseRequest{Holder: "zm:t/" + run, MemoryMiB: 16 * gib, VCPU: 2, TTLS: 120})
		if a.Status != 201 {
			t.Fatal(a)
		}
		ids = append(ids, a.Lease)
	}
	h.pool.Need.MemoryMiB = 27 * gib
	for look := range 6 { // r1 takes 3 GiB a look, 3 % of the host, and each listing arrives a look late
		src.last = src.next
		if look == 0 {
			src.last = Usage{At: h.now}
		}
		h.used(10 + 3*look)
		h.now = h.now.Add(5 * time.Second)
		list(3 * look)
		c.State("the pool", h.pool)
		if err := c.Tick(); err != nil {
			t.Fatal(err)
		}
		for i, id := range ids {
			if a := c.Renew(id, admissionapi.RenewRequest{TTLS: 120}); a.Status != 200 {
				t.Fatalf("look %d, lease %d: %+v", look, i, a)
			}
		}
	}
	if len(c.memory) > 20 {
		t.Fatal(len(c.memory), "readings kept")
	}
}

// While the boxes are listed, holders renew, ask and give back.
func TestControllerAnswersWhileTheBoxesAreListed(t *testing.T) {
	h := newHost(t, memOnly)
	src := &heldUsage{UsageSource: h, asked: make(chan bool), free: make(chan bool)}
	h.opts.Usage = src
	c := h.open()
	h.tick(c)
	r1 := h.ask(c, "r1")
	src.hold = true
	done := make(chan error)
	go func() { done <- c.Tick() }()
	<-src.asked
	if a := c.Renew(r1.Lease, admissionapi.RenewRequest{TTLS: 120}); a.Status != 200 {
		t.Error(a)
	}
	r2 := h.ask(c, "r2")
	if r2.Status != 201 {
		t.Error(r2)
	}
	if a := c.Release(r2.Lease); a.Status != 204 {
		t.Error(a)
	}
	src.free <- true
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// heldUsage lists when it is let go.
type heldUsage struct {
	UsageSource
	hold        bool
	asked, free chan bool
}

func (u *heldUsage) Usage() Usage {
	if u.hold {
		u.asked <- true
		<-u.free
	}
	return u.UsageSource.Usage()
}

type lateUsage struct{ last, next Usage }

func (u *lateUsage) Usage() Usage { return u.last }

// A gap no grant past the reserve could ever leave is a mistake, at the start
// and at a reload.
func TestControllerRefusesAGapOverTheShare(t *testing.T) {
	h := newHost(t, memOnly) // the share is 50 GiB
	gap := func(mib int) {
		h.write(h.opts.ConfigFile, strings.Replace(memOnly, "gap_mem_mib = 500", fmt.Sprintf("gap_mem_mib = %d", mib), 1))
	}
	gap(50 * gib)
	if _, err := Open(h.opts); err == nil || !strings.Contains(err.Error(), "gap_mem_mib 51200 is not under the boxes' share of this host's memory, 51200 MiB") {
		t.Fatal(err)
	}
	gap(50*gib - 1)
	c := h.open()
	gap(60 * gib)
	if err := c.Reload(); err == nil {
		t.Fatal("reloaded a gap over the share")
	}
}

func TestLeaseFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "leases.json")
	write := func(s string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(s), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	open := func() (State, []string, error) {
		st, s, dropped, err := OpenStore(path)
		if err == nil {
			err = st.Save(s)
			st.Close()
		}
		return s, dropped, err
	}
	if s, dropped, err := open(); err != nil || len(dropped) != 0 || len(s.Leases) != 0 {
		t.Fatal("a missing file is an empty state:", s, dropped, err)
	}

	// Leases alone, as a controller that knows nothing else writes them; the
	// other entries are no whole lease each.
	lease := func(id, change string) string {
		return fmt.Sprintf(`%q: {"id": %q, "holder": "zm:t/r1", "run": "r1", "vcpu": 1, "mib": 1024, "ttl": 120,
			"granted": 1893456000.1234567, "expires": 1893456120.5, "revoked": null%s}`, id, id, change)
	}
	write("{" + strings.Join([]string{
		lease("0123456789abcdef", ""),
		strings.Replace(lease("0123456789abcde0", `, "revoked": 1893456060`), `"run": "r1"`, `"run": null`, 1),
		lease("aaaaaaaaaaaaaaaa", `, "expires": "soon"`),
		lease("bbbbbbbbbbbbbbbb", `, "granted": null`),
		lease("cccccccccccccccc", `, "mib": true`),
		lease("dddddddddddddddd", `, "id": "eeeeeeeeeeeeeeee"`),
		lease("eeeeeeeeeeeeeeee", `, "vcpu": 0`),
		lease("ffffffffffffffff", `, "holder": ""`),
		lease("nothex", ""), `"zz": "no record"`}, ",\n") + "}")
	s, dropped, err := open()
	if err != nil || len(s.Leases) != 2 || len(dropped) != 8 {
		t.Fatal(s, dropped, err)
	}
	l := s.Leases["0123456789abcdef"]
	if l.Run != "r1" || l.size() != (Amount{1024, 1}) || l.TTLS != 120 || l.Granted.UnixMilli() != 1893456000123 || l.Expires.UnixMilli() != 1893456120500 || !l.WantedBack.IsZero() {
		t.Fatalf("%+v", l)
	}
	if b := s.Leases["0123456789abcde0"]; b.Run != "" || b.WantedBack.Unix() != 1893456060 {
		t.Fatalf("%+v", b)
	}

	// The same shape goes back out, beside one entry that is no lease id.
	b, err := os.ReadFile(path)
	var doc map[string]map[string]any
	if err != nil || json.Unmarshal(b, &doc) != nil || len(doc) != 3 || doc["controller"] == nil {
		t.Fatal(string(b), err)
	}
	if e := doc["0123456789abcdef"]; e["granted"] != 1893456000.123 || e["revoked"] != nil || e["mib"] != 1024.0 || e["run"] != "r1" {
		t.Fatal(e)
	}

	for _, bad := range []string{"[1, 2", "", "null", "[]", `{"controller": 3}`, `{"controller": {"last_reclaim": "x"}}`} {
		write(bad)
		if _, _, err := open(); err == nil {
			t.Errorf("read %q as a lease file", bad)
		}
		if b, _ := os.ReadFile(path); string(b) != bad {
			t.Errorf("%q was replaced by %q", bad, b)
		}
	}
	if _, _, _, err := OpenStore(filepath.Join(t.TempDir(), "gone", "leases.json")); err == nil {
		t.Error("made a directory")
	}
}
