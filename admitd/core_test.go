package admitd

import (
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/admissionapi"
	"github.com/sengirunners/potluck/hostguard"
)

func TestContract(t *testing.T) {
	play(t, []scenario{
		{"grant, repeat, renew, release", "", func(w *world) {
			a := w.ask("r1", 4, 2)
			w.granted(a)
			if !a.ExpiresAt.Equal(w.now.Add(120 * time.Second)) {
				w.t.Fatal(a)
			}
			if b := w.ask("r1", 4, 2); b.Status != 200 || b.Lease != a.Lease || len(w.s.Leases) != 1 {
				w.t.Fatal("a repeat of the holder", b)
			}
			w.now = w.now.Add(40 * time.Second)
			s, r := w.core.Renew(w.s, w.now, a.Lease, 120)
			if r.Status != 200 || !r.ExpiresAt.Equal(w.now.Add(120*time.Second)) {
				w.t.Fatal(r)
			}
			s, r = w.core.Release(s, w.now, a.Lease)
			_, again := w.core.Release(s, w.now, a.Lease)
			_, late := w.core.Renew(s, w.now, a.Lease, 120)
			if r.Status != 204 || again.Status != 404 || late.Status != 404 {
				w.t.Fatal(r, again, late)
			}
		}},
		{"a request that can never be granted is a 400", "", func(w *world) {
			for _, r := range []admissionapi.LeaseRequest{
				{MemoryMiB: 1024, Holder: "zm:t/r", TTLS: 120}, {VCPU: 2, Holder: "zm:t/r", TTLS: 120},
				{VCPU: 2, MemoryMiB: 1024, TTLS: 120}, {VCPU: 2, MemoryMiB: 1024, Holder: " ", TTLS: 120},
				{VCPU: -2, MemoryMiB: 1024, Holder: "zm:t/r", TTLS: 120}, {VCPU: 2, MemoryMiB: 1024, Holder: "zm:t/r"},
			} {
				if s, a := w.core.Grant(w.s, w.v, w.now, "0", r); a.Status != 400 || len(s.Leases) != 0 {
					w.t.Errorf("%+v: %+v", r, a)
				}
			}
		}},
		{"no size overflows the sums", with(reserve), func(w *world) {
			w.start("r1", 4, 2)
			const most = int(^uint(0) >> 1)
			_, a := w.core.Grant(w.s, w.v, w.now, "0", admissionapi.LeaseRequest{VCPU: most, MemoryMiB: most, Holder: "zm:t/r", TTLS: 120})
			w.refused(a, "larger than the boxes' share")
		}},
		{"a holder whose lease is wanted back gets no second one", "", func(w *world) {
			w.start("r1", 4, 2)
			w.pool.Need.VCPU = 80
			w.tick()
			w.pool.Need.VCPU = 0
			w.tick()
			w.refused(w.ask("r1", 4, 2), "wanted back: the pool needs")
		}},
		{"a holder has one size", "", func(w *world) {
			w.start("r1", 4, 2)
			if a := w.ask("r1", 8, 2); a.Status != 400 {
				w.t.Fatal(a)
			}
		}},
		{"nothing before the first look, and it asks again soon", "", func(w *world) {
			w.script.stop()
			w.v = View{}
			a := w.ask("r1", 1, 1)
			w.refused(a, "starting")
			if a.RetryS != 5 {
				w.t.Fatal(a)
			}
		}},
		{"a long ttl is kept or refused, never cut short", "", func(w *world) {
			long := func(ttl int) admissionapi.LeaseRequest {
				return admissionapi.LeaseRequest{VCPU: 1, MemoryMiB: 1024, Holder: "zm:t/r", TTLS: ttl}
			}
			if _, a := w.core.Grant(w.s, w.v, w.now, "0", long(1801)); a.Status != 400 {
				w.t.Fatal(a)
			}
			s, a := w.core.Grant(w.s, w.v, w.now, "0123456789abcdef", long(1800))
			if a.Status != 201 || !a.ExpiresAt.Equal(w.now.Add(1800*time.Second)) {
				w.t.Fatal(a)
			}
			w.reconfigure(set(w.t, baseConfig, "ttl_max_s = 1800", "ttl_max_s = 60"))
			if _, r := w.core.Renew(s, w.now, a.Lease, 1800); !r.ExpiresAt.Equal(a.ExpiresAt) {
				w.t.Fatal("a lowered maximum cut a lease its holder renews every 600 s:", r)
			}
			if _, r := w.core.Renew(s, w.now, a.Lease, 0); !r.ExpiresAt.Equal(a.ExpiresAt) {
				w.t.Fatal("no ttl_s is the lease's own:", r)
			}
		}},
	})
}

// The other tenants come first.
func TestBelowTheTenants(t *testing.T) {
	play(t, []scenario{
		{"a refusal leaves nothing behind", "", func(w *world) {
			w.baseMiB = 90 * gib
			w.tick()
			before, _ := w.s.encode()
			a := w.ask("r1", 4, 2)
			w.refused(a, "memory is at its limit of 69.5%")
			if after, _ := w.s.encode(); string(before) != string(after) {
				w.t.Fatal(string(after))
			}
		}},
		{"boxes get what the pool's queue and spare leave", "", func(w *world) {
			// 59.5 GiB of real room; 40 queued, 8 more the pool may start by itself.
			w.pool.Need.MemoryMiB, w.pool.Spare.MemoryMiB = 40*gib, 8*gib
			w.tick()
			w.refused(w.ask("big", 12, 2), "no room left")
			w.granted(w.ask("small", 11, 2))
		}},
		{"boxes get exactly the vCPU the pool leaves", "", func(w *world) {
			w.pool.Held.VCPU, w.pool.Need.VCPU, w.pool.Spare.VCPU = 40, 30, 2
			w.tick()
			w.refused(w.ask("nine", 1, 9), "no room for boxes is left on this host after the pool")
			w.granted(w.ask("eight", 1, 8))
			w.refused(w.ask("one", 1, 1), "after the pool")
			w.tick()
			w.renews("200", "eight") // the pool has its need: nothing is owed
		}},
		{"a pool that is short gets no box beside it, and a protected lease stays", with(twoProtected), func(w *world) {
			w.start("r1", 1, 4)
			w.pool.Need.VCPU = 80
			w.tick()
			w.renews("200", "r1")
			w.refused(w.ask("r2", 1, 1), "the pool needs this host's room now")
		}},
		{"memory is capped at the share", "", func(w *world) {
			for _, r := range []string{"r1", "r2", "r3"} {
				w.granted(w.ask(r, 16, 2))
			}
			w.refused(w.ask("r4", 4, 2), "share of this host's memory is full (49152 of 51200 MiB in use)")
			w.granted(w.ask("r5", 2, 2))
		}},
		{"the share is the config's", set(t, baseConfig, "share_mem_pct = 50", "share_mem_pct = 20"), func(w *world) {
			w.granted(w.ask("r1", 16, 2))
			w.refused(w.ask("r2", 16, 2), "memory is full")
		}},
		{"vCPU is capped at the share", "", func(w *world) {
			w.granted(w.ask("r1", 1, 12))
			w.granted(w.ask("r2", 1, 8))
			w.refused(w.ask("r3", 1, 1), "processors is full (20 of 20 vCPU in use)")
			w.reconfigure(set(w.t, baseConfig, "share_vcpu_pct = 50", "share_vcpu_pct = 75"))
			w.granted(w.ask("r3", 1, 8))
		}},
		{"a pool that has gone silent: nothing new, nothing taken back", "", func(w *world) {
			w.start("r1", 16, 2)
			w.poolSilent = true
			w.wait(15)
			w.pool.Need = Amount{300 * gib, 80}
			w.tick()
			w.refused(w.ask("r2", 1, 1), "the pool has not said lately")
			w.renews("200", "r1")
			w.poolSilent = false
			w.tick()
			w.renews("410", "r1")
		}},
		{"a statement that makes no sense is none", "", func(w *world) {
			w.pool.Held.VCPU = -4
			w.tick()
			w.refused(w.ask("r1", 1, 1), "the pool has not said lately")
		}},
		{"an old look at the host grants nothing", "", func(w *world) {
			w.now = w.now.Add(11 * time.Second)
			w.refused(w.ask("r1", 1, 1), "has not been measured")
		}},
		{"a block refuses new leases only", "", func(w *world) {
			w.start("r1", 1, 1)
			w.script.stop()
			w.core.Block = "stop"
			w.refused(w.ask("r2", 1, 1), "stop")
			w.renews("200", "r1")
			if a := w.ask("r1", 1, 1); a.Status != 200 {
				w.t.Fatal(a)
			}
		}},
	})
}

// What the boxes hold.
func TestCounting(t *testing.T) {
	play(t, []scenario{
		{"a box without a lease counts at its limits", "", func(w *world) {
			w.boxes["x"] = &Box{Run: "x", Limits: Amount{40 * gib, 2}}
			w.tick()
			w.holds(40, 2)
			w.refused(w.ask("r1", 16, 2), "memory is full")
		}},
		{"memory a box uses is not counted twice", "", func(w *world) {
			w.boxes["x"] = &Box{Limits: Amount{40 * gib, 2}}
			w.pool.Need.MemoryMiB = 10 * gib // 59.5 - 40 - 10 leaves 9.5
			for _, used := range []int{0, 30 * gib} {
				w.boxes["x"].UsedMiB = used
				w.tick()
				w.granted(w.ask("fits", 9, 1))
				w.end("fits")
				w.refused(w.ask("over", 10, 1), "no room left")
			}
		}},
		{"a box without limits counts as the rest of the share", "", func(w *world) {
			w.boxes["x"] = &Box{}
			w.tick()
			w.holds(50, 20)
			w.refused(w.ask("r1", 1, 1), "share of this host's memory is full")
		}},
		{"a box with one limit unknown is unknown", "", func(w *world) {
			w.start("r1", 8, 4)
			w.boxes["x"] = &Box{Limits: Amount{MemoryMiB: 60 * gib}}
			w.tick()
			w.holds(68, 20)
			w.renews("200", "r1")
		}},
		{"a lease and its box count once, at the larger", "", func(w *world) {
			w.granted(w.ask("r1", 8, 2))
			w.tick()
			w.holds(8, 2)
			w.boxes["r1"] = &Box{Run: "r1", Limits: Amount{8 * gib, 3}}
			w.tick()
			w.holds(8, 3)
			w.boxes["other"] = &Box{Run: "other", Limits: Amount{4 * gib, 1}}
			w.tick()
			w.holds(12, 4)
		}},
		{"a lease nobody renews frees its room", "", func(w *world) {
			w.granted(w.ask("r1", 16, 2))
			w.wait(115)
			w.holds(16, 2)
			w.tick()
			w.holds(0, 0)
			w.renews("404", "r1")
		}},
		{"a box whose lease lapsed still counts", "", func(w *world) {
			w.start("r1", 16, 2)
			w.wait(130)
			if len(w.s.Leases) != 0 {
				w.t.Fatal(w.s.Leases)
			}
			w.holds(16, 2)
		}},
		{"a listing that fails keeps the last boxes and grants nothing", "", func(w *world) {
			w.boxes["x"] = &Box{Limits: Amount{8 * gib, 2}}
			w.tick()
			w.listingFails = true
			w.wait(20)
			w.granted(w.ask("in time", 1, 1))
			w.tick()
			w.holds(9, 3)
			w.refused(w.ask("r1", 1, 1), "cannot list its boxes")
		}},
		{"an unreadable box with a lease counts as its lease", "", func(w *world) {
			w.granted(w.ask("r1", 8, 2))
			w.boxes["r1"] = &Box{Run: "r1"}
			w.tick()
			w.holds(8, 2)
			w.renews("200", "r1")
		}},
		{"a box whose memory use cannot be read", "", func(w *world) {
			w.start("r1", 16, 2)
			w.start("r2", 16, 2)
			w.baseMiB += 12 * gib // r1 holds 12, and nobody can tell: 15.5 are left, or 27.5
			w.boxes["r1"].UsedUnknown = true
			w.pool.Need.MemoryMiB = 27 * gib
			w.tick()
			w.holds(32, 4)
			w.renews("200 200", "r1", "r2") // no lease pays for the doubt
			w.pool.Need.MemoryMiB = 10 * gib
			w.tick()
			w.refused(w.ask("over", 6, 1), "no room left") // but no grant counts on it
			w.granted(w.ask("fits", 5, 1))
			w.end("fits")
			w.end("r1")
			w.tick()
			w.pool.Need.MemoryMiB = 32 * gib // 31.5 are left
			w.tick()
			w.renews("410", "r2")
		}},
		{"what is not known of a box is no shortage", "", func(w *world) {
			w.start("r1", 16, 4)
			w.start("r2", 16, 4)
			w.boxes["x"] = &Box{UsedMiB: gib}
			// Beside the two alone 27.5 GiB and 72 vCPU are left; with the guess, 9.5 and 60.
			w.pool.Need = Amount{27 * gib, 70}
			w.tick()
			w.renews("200 200", "r1", "r2")
			w.pool.Need.VCPU = 73
			w.tick()
			w.renews("200 410", "r1", "r2")
		}},
		{"unknown boxes never take a lease back", with(reserve), func(w *world) {
			w.start("r1", 16, 4)
			w.start("r2", 16, 4)
			w.boxes["x"], w.boxes["y"] = &Box{UsedMiB: gib}, &Box{}
			w.wait(25)
			w.holds(50, 20) // together they fill the share, no more
			w.renews("200 200", "r1", "r2")
			// 27.5 GiB would be left without the two, 9.5 with them.
			w.pool.Need = Amount{27 * gib, 60}
			w.tick()
			w.renews("200 200", "r1", "r2")
			// Even a real shortage takes nothing inside the reserve on their account.
			w.pool.Need = Amount{60 * gib, 80}
			w.tick()
			w.renews("200 200", "r1", "r2")
		}},
	})
}

// three is three leases of 16 GiB: 48 held, 59.5 - 48 = 11.5 GiB of real
// room left.
func three(w *world) []string {
	w.t.Helper()
	runs := []string{"r1", "r2", "r3"}
	for _, r := range runs {
		w.start(r, 16, 2)
	}
	return runs
}

func TestReclaimForRoom(t *testing.T) {
	play(t, []scenario{
		{"room enough takes nothing", "", func(w *world) {
			runs := three(w)
			w.pool.Need = Amount{11 * gib, 8}
			w.tick()
			w.renews("200 200 200", runs...)
		}},
		{"a need takes the newest that cover it, once", "", func(w *world) {
			runs := three(w)
			w.pool.Need.MemoryMiB = 30 * gib // 18.5 short: two of 16
			w.tick()
			w.renews("200 410 410", runs...)
			w.renews("410", "r3")
			w.tick()
			w.renews("200 410 410", runs...)
			w.refused(w.ask("r9", 1, 1), "the pool needs this host's room now")
			w.end("r3")
			w.tick()
			w.renews("200 410", "r1", "r2")
			w.end("r2")
			w.tick()
			w.renews("200", "r1")
		}},
		{"a need in vCPU alone counts", "", func(w *world) {
			runs := three(w)
			w.pool.Need.VCPU = 75 // 6 held of the 5 left
			w.tick()
			w.renews("200 200 410", runs...)
		}},
		{"the pool's spare takes nothing", "", func(w *world) {
			runs := three(w)
			w.pool.Need, w.pool.Spare = Amount{gib, 1}, Amount{0, 79}
			w.tick()
			w.renews("200 200 200", runs...)
			w.refused(w.ask("r9", 1, 1), "after the pool")
		}},
		{"a tenant over its room that waits for nothing takes nothing", "", func(w *world) {
			runs := three(w)
			w.pool.Room.MemoryMiB, w.pool.Need.VCPU = 40*gib, 1
			w.tick()
			w.renews("200 200 200", runs...)
		}},
		{"a full host nobody waits for is left to the guards", set(t, baseConfig, "every_s = 10", "every_s = 1000"), func(w *world) {
			runs := three(w)
			w.baseMiB = 80 * gib
			w.wait(20)
			w.renews("200 200 410", runs...) // the guard's one, not all that are over
		}},
		{"over a lowered share the excess goes back", "", func(w *world) {
			runs := three(w)
			w.reconfigure(set(w.t, baseConfig, "share_mem_pct = 50", "share_mem_pct = 20"))
			w.tick()
			w.renews("200 410 410", runs...)
		}},
		{"a wanted-back lease lapses when its holder never returns", "", func(w *world) {
			three(w)
			w.pool.Need.MemoryMiB = 50 * gib
			w.wait(130)
			if len(w.s.Leases) != 0 {
				w.t.Fatal(w.s.Leases)
			}
		}},
	})
}

func TestProtected(t *testing.T) {
	short := func(w *world) { w.pool.Need = Amount{100 * gib, 80}; w.tick() }
	netFull := func(w *world) { w.net = 210 }
	diskBusy := func(w *world) { w.iowait = 40 }
	cpuBusy := func(w *world) { w.cpu = 95 }
	pressed := func(w *world) { w.pressure = 50 }
	memFull := func(w *world) { w.baseMiB = 80 * gib }
	all := func(fs ...func(*world)) func(*world) {
		return func(w *world) {
			for _, f := range fs {
				f(w)
			}
		}
	}
	one := set(t, with(twoProtected), "protected = 2", "protected = 1")
	none := set(t, with(twoProtected), "protected = 2", "protected = 0")

	ss := []scenario{
		{"the oldest two stay, the newest goes", with(twoProtected), func(w *world) {
			runs := three(w)
			short(w)
			for range 10 {
				w.renews("200 200 410", runs...)
				w.tick()
			}
			w.refused(w.ask("r9", 1, 1), "the pool needs")
			w.holds(48, 6) // what is wanted back counts until it is gone
			w.end("r3")
			w.tick()
			w.holds(32, 4)
		}},
		{"none protected", none, func(w *world) { runs := three(w); short(w); w.renews("410 410 410", runs...) }},
		{"one protected", one, func(w *world) { runs := three(w); short(w); w.renews("200 410 410", runs...) }},
		{"oldest is by time, whatever the size", with(twoProtected), func(w *world) {
			w.start("small", 4, 2)
			w.start("big", 24, 2)
			w.start("mid", 16, 2)
			short(w)
			w.renews("200 200 410", "small", "big", "mid")
		}},
		{"over a lowered share a protected lease goes too", with(twoProtected), func(w *world) {
			runs := three(w)
			w.reconfigure(set(w.t, with(twoProtected), "share_mem_pct = 50", "share_mem_pct = 20"))
			w.tick()
			w.renews("200 410 410", runs...)
		}},
		{"a lapsed protected lease passes its place on", with(twoProtected), func(w *world) {
			three(w)
			for range 26 {
				w.tick()
				w.renews("200 200", "r2", "r3")
			}
			delete(w.boxes, "r1")
			w.tick()
			w.start("r4", 16, 2)
			short(w)
			w.renews("404 200 200 410", "r1", "r2", "r3", "r4")
		}},
	}
	// While a guard is closed: who is left once the holders have obeyed for
	// a while, and nobody new gets in.
	for _, c := range []struct {
		name, config, left string
		close              func(*world)
	}{
		{"net alone spares them", with(twoProtected), "200 200 404", netFull},
		{"cpu alone spares them", with(twoProtected), "200 200 404", cpuBusy},
		{"pressure alone spares them", with(twoProtected), "200 200 404", pressed},
		{"net, cpu and pressure together spare them", with(twoProtected), "200 200 404", all(netFull, cpuBusy, pressed)},
		{"the disk does not", with(twoProtected), "404 404 404", diskBusy},
		{"net with the disk does not", with(twoProtected), "404 404 404", all(netFull, diskBusy)},
		{"pressure with memory does not", with(twoProtected), "404 404 404", all(pressed, memFull)},
		{"pressure with the disk does not", with(twoProtected), "404 404 404", all(pressed, diskBusy)},
		{"net spares as many as are protected", one, "200 404 404", netFull},
		{"net with none protected spares none", none, "404 404 404", netFull},
		{"a guard not listed spares none", with("protected = 2\n"), "404 404 404", netFull},
	} {
		ss = append(ss, scenario{"closed guards: " + c.name, c.config, func(w *world) {
			runs := three(w)
			c.close(w)
			w.tick()
			w.renews("200 200 410", runs...) // one at a time, the newest first
			for range 40 {
				w.obey(runs...)
				w.tick()
			}
			w.renews(c.left, runs...)
			w.refused(w.ask("r9", 1, 1), "closed to new boxes")
		}})
	}
	play(t, ss)
}

func TestReserve(t *testing.T) {
	short := func(w *world) { w.pool.Need = Amount{20 * gib, 90}; w.tick() }
	play(t, []scenario{
		{"granted inside it while the pool is short, refused past it", with(reserve), func(w *world) {
			short(w)
			w.start("a", 16, 4)
			w.start("b", 8, 4)
			w.tick()
			w.refused(w.ask("c", 4, 2), "the pool needs")
			w.refused(w.ask("d", 1, 1), "the pool needs") // memory is left in it, vCPU is not
		}},
		{"none without one", "", func(w *world) {
			short(w)
			w.refused(w.ask("a", 16, 4), "the pool needs")
		}},
		{"the pool never takes it back", with(reserve), func(w *world) {
			for _, r := range []string{"a", "b", "c"} {
				w.start(r, 16, 4)
			}
			short(w)
			w.wait(25)
			w.renews("200 200 410", "a", "b", "c")
		}},
		{"only what is past it goes back", with(reserve), func(w *world) {
			runs := []string{"a", "b", "c", "d", "e"}
			for _, r := range runs {
				w.start(r, 4, 2)
			}
			short(w)
			w.wait(15)
			w.renews("200 200 200 200 410", runs...)
		}},
		{"an older, larger lease past it goes when the newest is inside", with(reserve), func(w *world) {
			w.start("big", 40, 2)
			w.start("new", 1, 1)
			w.pool.Need.MemoryMiB = 30 * gib // memory short, and "new" pays 1 GiB of it
			w.tick()
			w.renews("410 410", "big", "new")
		}},
		{"a closed memory guard takes leases inside it", with(reserve, twoProtected), func(w *world) {
			w.start("a", 16, 4)
			w.start("b", 16, 4)
			w.baseMiB = 80 * gib
			w.tick()
			w.renews("200 410", "a", "b")
		}},
		{"the tenants' room leaves it out, used or not", with(reserve), func(w *world) {
			// 59.5 - 32 = 27.5 GiB and 80 - 8 = 72 vCPU are the pool's.
			owed := func() Amount { o, _ := w.core.owed(w.core.books(w.s, w.v), w.v, w.now); return o }
			w.pool.Need = Amount{28 * gib, 73}
			w.tick()
			if o := owed(); o != (Amount{gib / 2, 1}) {
				w.t.Fatal(o)
			}
			w.granted(w.ask("a", 16, 4)) // inside: the pool is no worse off
			w.tick()
			if o := owed(); o != (Amount{gib / 2, 1}) {
				w.t.Fatal(o)
			}
		}},
		{"past it a grant costs the pool only the part past it", with(reserve), func(w *world) {
			w.pool.Need = Amount{20 * gib, 60} // 7.5 GiB more is free for boxes
			w.tick()
			w.start("a", 28, 6)
			w.tick()
			w.refused(w.ask("b", 12, 2), "no room left") // 8 past
			w.granted(w.ask("b", 11, 2))                 // 7 past
		}},
		{"past it in vCPU alone, its unused memory is still kept", with(reserve), func(w *world) {
			// 59.5 - 4 for the box - 28 unused leaves 27.5 for the pool to start by itself.
			w.pool.Spare.MemoryMiB = 28 * gib
			w.tick()
			w.refused(w.ask("a", 4, 10), "memory has no room left")
			w.pool.Spare.MemoryMiB = 27 * gib
			w.tick()
			w.granted(w.ask("a", 4, 10))
		}},
		{"more than the share is the share", with("reserve_mem_mib = 90000\nreserve_vcpu = 90\n"), func(w *world) {
			short(w)
			w.start("a", 48, 20)
			w.tick()
			w.refused(w.ask("b", 1, 1), "the pool needs")
		}},
		{"refused when the host's memory cannot hold it", with(reserve), func(w *world) {
			w.baseMiB, w.pool.GrowMiB = 30*gib, 20*gib // 19.5 GiB really left
			short(w)
			w.start("a", 16, 4)
			w.tick()
			w.refused(w.ask("b", 16, 4), "memory cannot hold the boxes' reserve")
			w.end("a")
			w.baseMiB = 40 * gib
			w.tick()
			w.refused(w.ask("b", 16, 4), "memory cannot hold the boxes' reserve")
		}},
		{"no grant that the memory guard then takes back, for an hour", with(reserve), func(w *world) {
			w.baseMiB = 60 * gib // 9.5 GiB left
			w.pool.Need = Amount{20 * gib, 80}
			for i := range 720 {
				w.tick()
				if w.ask("r", 16, 4).Status == 201 || w.renew("r") == 410 {
					w.t.Fatal("granted or taken back at tick", i)
				}
			}
			w.baseMiB = 50 * gib // 19.5 left: it fits, grows, and stays
			w.tick()
			w.start("r", 16, 4)
			w.boxes["r"].UsedMiB = 16 * gib
			for range 720 {
				w.tick()
				w.renews("200", "r")
			}
		}},
	})
}

func TestGuards(t *testing.T) {
	four := func(w *world) []string {
		runs := []string{"r1", "r2", "r3", "r4"}
		for _, r := range runs {
			w.start(r, 4, 4)
		}
		return runs
	}
	marked := func(w *world, want int) {
		w.t.Helper()
		if n := wantedBack(w); n != want {
			w.t.Fatalf("%d leases wanted back, want %d", n, want)
		}
	}
	play(t, []scenario{
		{"newest first until it opens, then no more", "", func(w *world) {
			runs := four(w)
			w.pressure = 50
			w.tick()
			w.renews("200 200 200 410", runs...)
			w.end("r4")
			w.tick()
			w.renews("200 200 200", runs[:3]...) // every_s has not passed
			w.tick()
			w.renews("200 200 410", runs[:3]...)
			w.end("r3")
			w.pressure = 10
			for range 20 {
				w.tick()
				w.renews("200 200", "r1", "r2")
			}
		}},
		{"ten minutes closed end at the protected floor", with(twoProtected), func(w *world) {
			runs := four(w)
			w.pressure = 50
			for range 120 {
				w.tick()
				w.obey(runs...)
			}
			w.renews("200 200 404 404", runs...)
		}},
		{"without a floor, at none", "", func(w *world) {
			runs := four(w)
			w.pressure = 50
			for range 120 {
				w.tick()
				w.obey(runs...)
			}
			w.renews("404 404 404 404", runs...)
		}},
		{"one on its way out at a time", "", func(w *world) {
			four(w)
			w.pressure = 50
			w.tick()
			marked(w, 1)
			w.wait(40) // its holder may not have renewed yet
			marked(w, 1)
			w.tick() // a third of 120 s and 5 more have passed
			marked(w, 2)
		}},
		{"a guard that cannot be read refuses and takes nothing", "", func(w *world) {
			runs := four(w)
			w.unread[hostguard.IOWait] = true
			w.wait(50)
			w.renews("200 200 200 200", runs...)
			w.refused(w.ask("r5", 1, 1), "waiting for the disk is not measured yet")
		}},
		{"pressure on an idle host takes nothing", "", func(w *world) {
			four(w)
			w.cpu, w.pressure = 35, 93
			w.tick()
			marked(w, 0)
			w.cpu = 74
			w.tick()
			marked(w, 1)
		}},
		{"without [reclaim] a closed guard only refuses", set(t, baseConfig, "[reclaim]\nevery_s = 10\ncooldown_s = 300\n", ""), func(w *world) {
			four(w)
			w.iowait = 50
			w.wait(60)
			marked(w, 0)
			w.refused(w.ask("r5", 1, 1), "waiting for the disk")
			w.iowait = 0
			w.tick()
			w.granted(w.ask("r5", 1, 1))
		}},
		{"no grant until every guard was open for the cooldown", "", func(w *world) {
			runs := four(w)
			w.pressure = 50
			w.tick()
			w.obey(runs...)
			w.pressure = 10
			w.tick() // open from now
			a := w.ask("new", 1, 1)
			w.refused(a, "settling")
			if a.RetryS != 300 {
				w.t.Fatal(a)
			}
			w.wait(200)
			w.pressure = 50
			w.tick()
			w.pressure = 10
			w.tick()
			w.wait(295)
			w.refused(w.ask("new", 1, 1), "settling") // the clock started over
			w.tick()
			w.granted(w.ask("new", 1, 1))
		}},
		{"taking back for room starts no cooldown", "", func(w *world) {
			runs := four(w)
			w.pool.Need.VCPU = 80
			w.tick()
			w.obey(runs...)
			w.pool.Need.VCPU = 0
			w.tick()
			w.granted(w.ask("new", 1, 1))
		}},
	})
}

// 120 of the net guard's 200 Mbit/s are for grants, a new box is 35 for a
// minute, and in the cooldown a box needs 110 free.
func TestPacing(t *testing.T) {
	paced := with(twoProtected, pacing)
	askAll := func(w *world, want ...int) {
		w.t.Helper()
		for i, code := range want {
			if a := w.ask("j"+string(rune('0'+i)), 4, 2); a.Status != code {
				w.t.Fatalf("ask %d: %+v, want %d", i, a, code)
			}
		}
	}
	// hold is three leases, the net guard taking the newest back, and a
	// quiet uplink again with the kept two no longer new.
	hold := func(w *world, pressure float64) {
		w.t.Helper()
		askAll(w, 201, 201, 201)
		for range 14 {
			w.tick()
			w.renews("200 200 200", "j0", "j1", "j2")
		}
		w.net, w.pressure = 210, pressure
		w.tick()
		w.renews("200 200 410", "j0", "j1", "j2")
		w.end("j2")
		w.net, w.pressure = 9, 0
		w.tick()
		if w.s.Cooldown == nil {
			w.t.Fatal("no cooldown")
		}
	}
	// calm is n seconds in which the kept two renew.
	calm := func(w *world, n int) {
		w.t.Helper()
		for range n / 5 {
			w.tick()
			w.renews("200 200", "j0", "j1")
		}
	}
	// blips is a hold after pressure, then a guard shut for 5 s after every
	// 145 s open: at which look a box gets in, 0 for never.
	blips := func(w *world, shut func(*world)) int {
		w.t.Helper()
		hold(w, 50)
		for n := 1; n <= 4; n++ {
			calm(w, 145)
			if w.ask("late", 4, 2).Status == 201 {
				return n
			}
			was := *w
			shut(w)
			w.tick()
			w.net, w.pressure, w.cpu, w.iowait, w.baseMiB = was.net, was.pressure, was.cpu, was.iowait, was.baseMiB
			w.tick()
		}
		return 0
	}
	ss := []scenario{
		{"a backlog is not granted at once", paced, func(w *world) {
			askAll(w, 201, 201, 201, 409, 409)
			a := w.ask("j9", 4, 2)
			w.refused(a, "uplink settle between new boxes")
			if a.RetryS != 20 {
				w.t.Fatal(a)
			}
		}},
		{"nor one that fits the reserve", with(reserve, pacing), func(w *world) { askAll(w, 201, 201, 201, 409) }},
		{"without [pacing] it is", "", func(w *world) { askAll(w, 201, 201, 201, 201, 201) }},
		{"the rest follow once the reading shows the new boxes", paced, func(w *world) {
			askAll(w, 201, 201, 201)
			w.wait(60)
			w.net = 90
			w.tick()
			w.refused(w.ask("j3", 4, 2), "uplink settle")
			w.net = 80
			w.tick()
			w.granted(w.ask("j3", 4, 2))
		}},
		{"a busy uplink refuses before its guard closes", paced, func(w *world) {
			w.net = 90
			w.tick()
			w.refused(w.ask("j0", 4, 2), "uplink settle")
			w.net = 85
			w.tick()
			w.granted(w.ask("j0", 4, 2))
		}},
		{"a holder asking again keeps its lease", paced, func(w *world) {
			askAll(w, 201)
			w.net = 190
			w.tick()
			askAll(w, 200)
		}},
		{"a lease wanted back is no new box", paced, func(w *world) {
			askAll(w, 201, 201, 201)
			w.script.stop()
			for _, l := range w.s.oldest() {
				w.s.wantBack(l, w.now, "test")
			}
			w.granted(w.ask("j9", 4, 2))
		}},
		{"a quiet uplink lets one box at a time through its own cooldown", paced, func(w *world) {
			hold(w, 0)
			w.granted(w.ask("n1", 4, 2))
			w.refused(w.ask("n2", 4, 2), "settling")
			calm(w, 65)
			w.granted(w.ask("n2", 4, 2))
		}},
		{"a busier one does not, and says to ask again soon", paced, func(w *world) {
			hold(w, 0)
			w.net = 11
			w.tick()
			a := w.ask("n1", 4, 2)
			w.refused(a, "settling")
			if a.RetryS != 20 {
				w.t.Fatal(a)
			}
		}},
		{"another guard shut lately keeps the whole cooldown", paced, func(w *world) {
			hold(w, 50)
			if a := w.ask("n1", 4, 2); a.Status != 409 || a.RetryS != 300 {
				w.t.Fatal(a)
			}
		}},
		{"so does leaving hold_box_mbit out", set(t, paced, "hold_box_mbit = 110\n", ""), func(w *world) {
			hold(w, 0)
			if a := w.ask("n1", 4, 2); a.Status != 409 || a.RetryS != 300 {
				w.t.Fatal(a)
			}
		}},
		{"time with a guard shut is not open time", paced, func(w *world) {
			hold(w, 50)
			w.pressure = 50
			calm(w, 600)
			w.pressure = 0
			w.tick()
			w.refused(w.ask("n1", 4, 2), "settling")
		}},
		{"a new take-back starts the open time over", paced, func(w *world) {
			hold(w, 50)
			calm(w, 250)
			w.reconfigure(set(w.t, paced, "protected = 2", "protected = 1"))
			w.pressure = 50
			w.tick()
			w.renews("200 410", "j0", "j1")
			w.end("j1")
			w.pressure = 0
			w.tick()
			for range 20 {
				w.tick()
				w.renews("200", "j0")
			}
			w.refused(w.ask("n1", 4, 2), "settling") // 350 s open since the first, 100 since this one
		}},
	}
	for _, c := range []struct {
		name string
		want int
		shut func(*world)
	}{
		{"pressure", 3, func(w *world) { w.pressure = 50 }},
		{"cpu", 3, func(w *world) { w.cpu = 99 }},
		{"pressure and net", 3, func(w *world) { w.pressure, w.net = 50, 210 }},
		{"memory", 0, func(w *world) { w.baseMiB = 80 * gib }},
		{"the disk", 0, func(w *world) { w.iowait = 50 }},
		{"the disk and net", 0, func(w *world) { w.iowait, w.net = 50, 210 }},
	} {
		// Everything out is protected, so that no blip takes anything back;
		// for memory and disk [reclaim] is as slow as the test is long.
		slow := set(t, paced, "every_s = 10", "every_s = 100000")
		ss = append(ss, scenario{"blips of " + c.name, slow, func(w *world) {
			if got := blips(w, c.shut); got != c.want {
				w.t.Fatalf("a box got in at look %d, want %d", got, c.want)
			}
			if c.want > 0 {
				w.refused(w.ask("second", 4, 2), "settling") // one box: the cooldown stands
			}
		}})
	}
	play(t, ss)
}

func wantedBack(w *world) (n int) {
	for _, l := range w.s.Leases {
		if !l.WantedBack.IsZero() {
			n++
		}
	}
	return n
}

// A run that ended is listed until the next listing: its room is on the way,
// and no other box pays for it.
func TestEndedRuns(t *testing.T) {
	// oneBack is three leases and a need that takes the newest.
	oneBack := func(w *world) {
		w.t.Helper()
		three(w)
		w.pool.Need.MemoryMiB = 20 * gib // 8.5 short
		w.tick()
		w.renews("200 200 410", "r1", "r2", "r3")
	}
	play(t, []scenario{
		{"given back", "", func(w *world) {
			oneBack(w)
			w.listingFails = true
			w.end("r3")
			w.tick()
			w.holds(48, 6) // still in the last listing, so no grant gets its room
			w.refused(w.ask("r4", 1, 1), "the pool needs")
			w.wait(60)
			w.renews("200 200", "r1", "r2")
			w.listingFails = false
			w.tick()
			w.renews("200 200", "r1", "r2")
			w.holds(32, 4)
			if len(w.s.Ended) != 0 {
				w.t.Fatal(w.s.Ended)
			}
		}},
		{"with every listing late", "", func(w *world) {
			w.lag = 2
			oneBack(w)
			w.tick()
			w.tick()
			w.end("r3")
			for range 6 {
				w.tick()
				w.renews("200 200", "r1", "r2")
			}
			w.holds(32, 4)
		}},
		{"started again in between", "", func(w *world) {
			oneBack(w)
			w.end("r3")
			listed := w.usage
			w.restart()
			w.usage, w.listingFails = listed, true
			w.tick()
			w.renews("200 200", "r1", "r2")
		}},
		{"a lapsed one counts again if its box runs on", "", func(w *world) {
			oneBack(w)
			for range 22 {
				w.tick()
				w.renews("200 200", "r1", "r2")
			}
			w.listingFails = true // no listing after the lapse is needed
			w.tick()
			w.tick()
			if _, ok := w.s.Leases[w.lease["r3"]]; ok {
				w.t.Fatal(w.s)
			}
			w.renews("200 410", "r1", "r2")
			w.holds(48, 6)
		}},
		{"at its lease's size when its box's cannot be read", "", func(w *world) {
			w.granted(w.ask("r1", 8, 2))
			w.boxes["r1"] = &Box{Run: "r1"}
			w.tick()
			w.end("r1")
			w.holds(8, 2)
		}},
		{"its memory is not granted from again before a new listing", with(reserve), func(w *world) {
			w.baseMiB = 40 * gib
			w.start("r1", 16, 2)
			w.boxes["r1"].UsedMiB = 16 * gib
			w.tick()
			w.listingFails = true
			w.end("r1")
			w.tick()
			w.refused(w.ask("r2", 20, 2), "no room left for the box")
			w.refused(w.ask("r2", 16, 2), "cannot hold the boxes' reserve") // r1 and it are the whole reserve
			w.listingFails = false
			w.tick()
			w.granted(w.ask("r2", 20, 2))
		}},
		{"a hung listing takes nothing for room", "", func(w *world) {
			runs := three(w)
			w.tick()
			w.listingFails = true
			w.wait(25)
			w.pool.Need.MemoryMiB = 50 * gib
			w.tick()
			w.renews("200 200 200", runs...)
			w.listingFails = false
			w.tick()
			w.renews("410 410 410", runs...)
		}},
	})
}

// The listing is a look late. What a box took since then is in the host's
// reading now and, by the listing, still to come.
func TestLateListing(t *testing.T) {
	// late is two boxes of 16 GiB and 27.5 GiB of real room left beside them,
	// 27 of which the pool needs.
	late := func(w *world) {
		w.t.Helper()
		w.lag = 1
		w.start("r1", 16, 2)
		w.start("r2", 16, 2)
		w.pool.Need.MemoryMiB = 27 * gib
		w.tick()
		w.tick()
		w.renews("200 200", "r1", "r2")
	}
	play(t, []scenario{
		{"a box that grows costs no other its lease", "", func(w *world) {
			late(w)
			for range 5 {
				w.boxes["r1"].UsedMiB += 3 * gib
				w.tick()
				w.renews("200 200", "r1", "r2")
			}
		}},
		{"nor does one that started since", "", func(w *world) {
			late(w)
			w.pool.Need.MemoryMiB = 10 * gib
			w.tick()
			w.start("r3", 16, 2)
			w.boxes["r3"].UsedMiB = 15 * gib
			w.tick()
			w.renews("200 200 200", "r1", "r2", "r3")
		}},
		{"nor does memory the pool gave back since", "", func(w *world) {
			w.baseMiB = 20 * gib
			w.lag = 1
			w.start("r1", 16, 2)
			w.start("r2", 16, 2)
			w.tick()
			w.tick()
			w.baseMiB = 10 * gib
			w.pool.Need.MemoryMiB = 27 * gib // 17.5 were left when they were listed
			w.tick()
			w.renews("200 200", "r1", "r2")
		}},
		{"nor does a box that ended since", "", func(w *world) {
			late(w)
			w.boxes["r2"].UsedMiB = 15 * gib
			w.tick()
			w.tick()
			w.end("r2")
			w.boxes["r1"].UsedMiB = 15 * gib
			w.pool.Need.MemoryMiB = 43 * gib // all but r1's 16
			w.tick()
			w.renews("200", "r1")
		}},
		{"but one that ended leaves no more than it had", "", func(w *world) {
			late(w)
			w.boxes["r2"].UsedMiB = 15 * gib
			w.tick()
			w.tick()
			w.end("r2")
			w.pool.Need.MemoryMiB = 44 * gib
			w.tick()
			w.renews("410", "r1")
		}},
		{"a real shortage still takes the newest", "", func(w *world) {
			late(w)
			w.pool.Need.MemoryMiB = 28 * gib
			w.tick()
			w.renews("200 410", "r1", "r2")
		}},
	})
}

// The clock is set back an hour. What was remembered must not last an hour
// longer.
func TestClockSetBack(t *testing.T) {
	back := func(w *world) { w.now = w.now.Add(-time.Hour) }
	play(t, []scenario{
		{"a closed guard goes on taking", "", func(w *world) {
			runs := three(w)
			w.iowait = 50
			w.tick()
			w.renews("200 200 410", runs...)
			back(w)
			w.wait(45)
			if n := wantedBack(w); n != 1 {
				w.t.Fatal(n, "leases wanted back")
			}
			w.tick()
			if n := wantedBack(w); n != 2 {
				w.t.Fatal(n, "leases wanted back")
			}
		}},
		{"a cooldown lasts as long as it does", "", func(w *world) {
			three(w)
			w.iowait = 50
			w.tick()
			w.iowait = 0
			w.tick()
			back(w)
			w.script.stop()
			w.v.At, w.v.Usage.At, w.pool.At = w.now, w.now, w.now
			if a := w.ask("n", 1, 1); a.RetryS != 300 {
				w.t.Fatal("before a look:", a)
			}
			w.tick()
			if a := w.ask("n", 1, 1); a.RetryS != 300 {
				w.t.Fatal(a)
			}
			w.wait(300)
			w.granted(w.ask("n", 1, 1))
		}},
		{"so does the hold with one box at a time", with(pacing), func(w *world) {
			w.start("r1", 4, 2)
			w.net = 210
			w.tick()
			w.end("r1")
			back(w)
			w.wait(300) // the uplink stays full; the other guards are open
			w.net = 0
			w.tick()
			w.granted(w.ask("n1", 4, 2))
			w.refused(w.ask("n2", 4, 2), "settling")
		}},
		{"a lease nobody renews lapses within the longest ttl", "", func(w *world) {
			w.granted(w.ask("r1", 4, 2))
			back(w)
			w.wait(1795)
			w.holds(4, 2)
			w.wait(10)
			w.holds(0, 0)
		}},
		{"leases keep their order", with("protected = 1\n"), func(w *world) {
			w.start("old", 4, 2)
			back(w)
			w.tick()
			w.start("new", 4, 2) // by grant time the older one
			w.restart()
			w.pool.Need.VCPU = 80
			w.tick()
			w.renews("200 410", "old", "new")
		}},
		{"a box is new for a minute", with(pacing), func(w *world) {
			for _, r := range []string{"j0", "j1", "j2"} {
				w.granted(w.ask(r, 4, 2))
			}
			w.now = w.now.Add(-20 * time.Second)
			w.tick()
			w.refused(w.ask("j3", 4, 2), "uplink settle")
			back(w)
			w.tick()
			w.granted(w.ask("j3", 4, 2))
		}},
		{"a look from the future is none", "", func(w *world) {
			back(w)
			w.refused(w.ask("r1", 1, 1), "has not been measured")
		}},
		{"nor is a listing", "", func(w *world) {
			runs := three(w)
			w.tick()
			w.listingFails = true
			back(w)
			w.pool.Need.MemoryMiB = 50 * gib
			w.tick()
			w.refused(w.ask("n", 1, 1), "cannot list its boxes")
			w.renews("200 200 200", runs...)
		}},
		{"nor is a statement", "", func(w *world) {
			w.poolSilent = true
			back(w)
			w.tick()
			w.refused(w.ask("n", 1, 1), "the pool has not said lately")
		}},
	})
}

// A box that just fits beside a standing need stays while the host's memory
// moves by less than the gap.
func TestGap(t *testing.T) {
	// day is an hour of the base moving by 600 MiB: how often a box started
	// and how often one was taken back.
	day := func(w *world, holds func()) (started, taken int) {
		w.t.Helper()
		base := w.baseMiB
		w.lease["a"] = ""
		for i := range 720 {
			w.baseMiB = base + 600*(i%2)
			w.tick()
			if holds != nil {
				holds()
			}
			if w.lease["a"] == "" {
				if w.ask("a", 12, 2).Status == 201 {
					w.boxes["a"] = &Box{Run: "a", Limits: Amount{12 * gib, 2}}
					started++
				}
			} else if w.renew("a") == 410 {
				taken++
				w.end("a")
				w.lease["a"] = ""
			}
		}
		return started, taken
	}
	for _, c := range []struct {
		name           string
		gap            string
		started, taken int
	}{
		{"wider than the change", "gap_mem_mib = 1024", 1, 0},
		{"narrower", "gap_mem_mib = 1", 360, 360},
	} {
		t.Run(c.name, func(t *testing.T) {
			w := newWorld(t, set(t, baseConfig, "gap_mem_mib = 500", c.gap))
			w.pool.Need.MemoryMiB = 20 * gib
			w.baseMiB = 69*gib + 512 - 32*gib - 1100
			if c.taken > 0 {
				w.baseMiB += 1000
			}
			if s, n := day(w, nil); s != c.started || n != c.taken {
				t.Fatalf("%d started, %d taken back, want %d and %d", s, n, c.started, c.taken)
			}
		})
	}
	t.Run("in a tenant's room", func(t *testing.T) {
		w := newWorld(t, set(t, baseConfig, "gap_mem_mib = 500", "gap_mem_mib = 1024"))
		w.pool = Statement{Need: Amount{MemoryMiB: gib}, Room: Amount{40 * gib, 80}}
		held := 40*gib - 13*gib - 1000
		i := 0
		if s, n := day(w, func() { i++; w.pool.Held.MemoryMiB = held - 600*(i%2) }); s != 1 || n != 0 {
			t.Fatalf("%d started, %d taken back", s, n)
		}
	})
}

func TestWhoTakesAndWhy(t *testing.T) {
	play(t, []scenario{
		{"one look takes for a need or for a guard", "", func(w *world) {
			three(w)
			w.pool.Need.MemoryMiB, w.iowait = 20*gib, 50
			w.wait(40)
			if n := wantedBack(w); n != 1 {
				w.t.Fatal(n, "leases wanted back")
			}
			w.wait(10) // still there: the guard's turn
			if n := wantedBack(w); n != 2 {
				w.t.Fatal(n, "leases wanted back")
			}
		}},
		{"the tenant named is the one that is short", "", func(w *world) {
			w.script.stop()
			w.core.Config.Tenants = []Tenant{{Name: "A", MaxAge: time.Hour}, {Name: "B", MaxAge: time.Hour}}
			says := func(a, b Statement) string {
				a.At, b.At = w.now, w.now
				a.Room, b.Room = Amount{400 * gib, 80}, Amount{400 * gib, 80}
				l := w.look()
				l.Tenants = map[string]Statement{"A": a, "B": b}
				w.s, w.v = w.core.Step(w.s, l)
				return w.ask("n", 1, 1).Reason
			}
			for _, c := range []struct {
				a, b Amount
				want string
			}{
				{Amount{0, 1}, Amount{0, 90}, "B needs this host's room now"},
				{Amount{0, 90}, Amount{0, 90}, "A needs this host's room now"},
				{Amount{0, 1}, Amount{80 * gib, 0}, "B needs this host's room now"}, // the host's memory
			} {
				if got := says(Statement{Need: c.a}, Statement{Need: c.b}); got != c.want {
					w.t.Errorf("A needs %+v, B %+v: %q, want %q", c.a, c.b, got, c.want)
				}
			}
		}},
		// With no guard on a rate, no first look clears others_open_since.
		{"a restart keeps the hold's one box at a time", strings.NewReplacer(
			"[[guard]]\nname = \"cpu\"\nclose = 89.5\nreopen = 79.5\n", "",
			"[[guard]]\nname = \"iowait\"\nclose = 29.5\nreopen = 14.5\n", "",
			"busy_close = 59.5\nbusy_reopen = 49.5\n", "").Replace(with(pacing)), func(w *world) {
			w.start("r1", 4, 2)
			w.net = 210
			w.tick()
			w.end("r1")
			w.net = 0
			w.tick()
			w.restart()
			w.unread[hostguard.Net] = true
			w.tick()
			clear(w.unread)
			w.tick()
			w.granted(w.ask("n1", 4, 2))
			w.refused(w.ask("n2", 4, 2), "settling")
		}},
	})
}
