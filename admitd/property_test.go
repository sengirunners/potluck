package admitd

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
	"time"

	"github.com/sengirunners/potluck/hostguard"
)

// TestProperties plays random days, with listings that come late and a clock
// that is set, and checks after every step what must hold on all of them:
//
//   - a new lease leaves the boxes within their share, the host's memory and
//     each tenant's room, by the host as it is (truth), not by the
//     controller's own sums;
//   - no new lease while a guard is not open, or on an old look, listing or
//     statement;
//   - no lease is wanted back for room that is there or already on its way;
//   - a protected lease is wanted back only while a guard that may take it
//     is closed (the share never shrinks here);
//   - at most one lease in reclaim.every_s for a guard;
//   - no wait is longer than the config's, and no time kept is to come;
//   - a run started again from its file at any point never grants what the
//     run that went on refuses.
func TestProperties(t *testing.T) {
	configs := []string{baseConfig, with(twoProtected), with(reserve, twoProtected, pacing), with(reserve, pacing),
		with("protected = 1\nspared_by = [\"net\"]\n", pacing)}
	seeds := 60
	if testing.Short() {
		seeds = 10
	}
	var grants, forRoom, protectedKept, restarts, compared int
	for seed := range seeds {
		w := newWorld(t, configs[seed%len(configs)])
		r := rand.New(rand.NewPCG(uint64(seed), 7))
		var runs []string
		for step := range 400 {
			w.drift(r)
			before := w.s.clone()
			w.now = w.now.Add(time.Duration(r.IntN(3000)) * time.Millisecond)
			if r.IntN(100) == 0 { // the clock is set
				w.now = w.now.Add(time.Duration(r.IntN(7200)-3600) * time.Second)
			}
			if r.IntN(12) == 0 { // the run that goes on, and one from the file
				restarts++
				other := *w
				other.restart()
				compared += other.playOn(w, seed, step, r.Uint64())
			}
			for _, run := range runs {
				if b := w.boxes[run]; b != nil && r.IntN(10) == 0 {
					b.UsedMiB += r.IntN(b.Limits.MemoryMiB - b.UsedMiB + 1)
				}
			}
			w.tick()
			protectedKept += w.checkMarks(before, seed, step)
			forRoom += w.checkRoomTaken(before, seed, step)
			w.checkTimes(seed, step)

			for range r.IntN(3) {
				run := fmt.Sprintf("s%dn%d", step, w.ids) // a run id is used once
				if len(runs) > 0 && r.IntN(6) == 0 {
					run = runs[r.IntN(len(runs))]
				}
				if _, runsOn := w.boxes[run]; w.lease[run] != "" && !runsOn {
					continue
				}
				a := w.ask(run, 1+r.IntN(20), 1+r.IntN(6))
				if a.RetryS > 300 {
					t.Fatalf("seed %d step %d: told to wait %d s", seed, step, a.RetryS)
				}
				if a.Status != 201 {
					continue
				}
				grants++
				w.checkGrant(seed, step)
				if _, runsOn := w.boxes[run]; runsOn {
					continue // its lease had lapsed
				}
				runs = append(runs, run)
				if r.IntN(4) > 0 {
					l := w.s.Leases[a.Lease]
					w.boxes[run] = &Box{Run: run, Limits: l.size(), UsedMiB: r.IntN(l.MemoryMiB)}
				}
			}
			runs = slices.DeleteFunc(runs, func(run string) bool {
				n := r.IntN(100)
				if n < 2 || n < 40 && w.renew(run) != 200 && n < 30 {
					w.end(run)
					return true
				}
				return false
			})
		}
	}
	t.Logf("%d grants, %d leases for room, %d protected beside a take-back, %d looks after %d restarts", grants, forRoom, protectedKept, compared, restarts)
	// The days must reach what they are meant to check.
	if grants < 10*seeds || forRoom < 2*seeds || protectedKept < seeds || compared < 20*restarts {
		t.Fatal("the days are too quiet")
	}
}

// drift changes the host at random, mostly a little.
func (w *world) drift(r *rand.Rand) {
	pick := func(v *float64, calm, busy float64) {
		if r.IntN(12) == 0 {
			*v = calm * r.Float64()
			if r.IntN(12) == 0 {
				*v = busy * (0.6 + 0.6*r.Float64())
			}
		}
	}
	pick(&w.cpu, 80, 90)
	pick(&w.pressure, 25, 45)
	pick(&w.iowait, 14, 32)
	pick(&w.net, 60, 210)
	if r.IntN(15) == 0 {
		w.baseMiB = r.IntN(45 * gib)
	}
	w.poolSilent = r.IntN(20) == 0 || w.poolSilent && r.IntN(4) > 0
	if r.IntN(15) == 0 && !w.poolSilent {
		w.pool = Statement{Held: Amount{r.IntN(30 * gib), r.IntN(40)}, Room: Amount{(50 + r.IntN(100)) * gib, 40 + r.IntN(40)}, GrowMiB: r.IntN(5 * gib)}
		if r.IntN(3) == 0 {
			w.pool.Need = Amount{r.IntN(60 * gib), r.IntN(60)}
		}
		if r.IntN(3) == 0 {
			w.pool.Spare = Amount{r.IntN(20 * gib), r.IntN(20)}
		}
	}
	w.listingFails = r.IntN(30) == 0 || w.listingFails && r.IntN(6) > 0
	if r.IntN(40) == 0 {
		w.lag = r.IntN(3)
	}
	clear(w.unread)
	if r.IntN(60) == 0 {
		w.unread[hostguard.CPU] = true
	}
}

// The policy of every config above, in plain numbers.
const (
	shareMiB, shareVCPU = 50 * gib, 20
	memLimitMiB         = 69*gib + 512
	gapMiB              = 500
)

// truth is what the boxes hold once all have grown: each lease that counts
// and each running box, a run's two as one, with nothing from a listing.
func (w *world) truth(counts func(Lease) bool) (a Amount) {
	leased := map[string]bool{}
	for _, l := range w.s.Leases {
		leased[l.Run] = true
		if !counts(l) {
			continue
		}
		size := l.size()
		if b := w.boxes[l.Run]; b != nil {
			size = size.atLeast(b.Limits)
		}
		a = a.plus(size)
	}
	for run, b := range w.boxes {
		if !leased[run] {
			a = a.plus(b.Limits)
		}
	}
	return a
}

// kept is the room the tenants do not plan on, whatever the boxes hold.
func (w *world) kept(boxes Amount) Amount {
	if w.core.Config.Boxes.Reserve.anyOver() {
		return boxes.atLeast(Amount{32 * gib, 8})
	}
	return boxes
}

// checkGrant is after a new lease.
func (w *world) checkGrant(seed, step int) {
	w.t.Helper()
	fail := func(format string, a ...any) {
		w.t.Helper()
		w.t.Fatalf("seed %d step %d: granted %s", seed, step, fmt.Sprintf(format, a...))
	}
	for _, g := range w.v.Guards {
		if !g.Open() {
			fail("while %s is %v", g.Guard, g.State)
		}
	}
	for _, at := range []struct {
		time.Time
		most time.Duration
	}{{w.v.At, 10 * time.Second}, {w.v.Usage.At, 20 * time.Second}, {w.pool.At, 10 * time.Second}} {
		if age := w.now.Sub(at.Time); age < 0 || age > at.most {
			fail("on something %v old", age)
		}
	}
	boxes := w.truth(func(Lease) bool { return true })
	if boxes.MemoryMiB > shareMiB || boxes.VCPU > shareVCPU {
		fail("past the share: %+v", boxes)
	}
	grown := w.baseMiB + w.pool.GrowMiB + boxes.MemoryMiB
	// A box without a lease that ended since it was listed told nobody: what
	// it used is free and also still counts as its own.
	for _, x := range w.v.Usage.Boxes {
		told := slices.ContainsFunc(w.s.Ended, func(e Ended) bool { return e.Run == x.Run })
		if w.boxes[x.Run] == nil && !told {
			grown -= x.UsedMiB
		}
	}
	kept := w.kept(boxes)
	if w.core.Config.Boxes.Reserve.anyOver() && boxes.fits(Amount{32 * gib, 8}) {
		if grown > memLimitMiB+1 {
			fail("in the reserve, to %d MiB of the host's %d", grown, memLimitMiB)
		}
		return
	}
	grown += kept.MemoryMiB - boxes.MemoryMiB + w.pool.Need.MemoryMiB + w.pool.Spare.MemoryMiB + gapMiB
	if grown > memLimitMiB+1 {
		fail("to %d MiB of the host's %d", grown, memLimitMiB)
	}
	all := w.pool.Held.plus(w.pool.Need).plus(w.pool.Spare).plus(kept)
	if all.MemoryMiB+gapMiB > w.pool.Room.MemoryMiB || all.VCPU > w.pool.Room.VCPU {
		fail("to %+v of the pool's room of %+v", all, w.pool.Room)
	}
}

// checkRoomTaken is after a look: were leases wanted back for the pool, and
// had it not had its need once everything on its way out was gone? It answers
// how many were.
func (w *world) checkRoomTaken(before State, seed, step int) (taken int) {
	w.t.Helper()
	for id, l := range w.s.Leases {
		if !l.WantedBack.IsZero() && before.Leases[id].WantedBack.IsZero() && l.WantedFor == "the pool needs this host's room" {
			taken++
		}
	}
	if taken == 0 {
		return 0
	}
	boxes := w.kept(w.truth(func(l Lease) bool { return before.Leases[l.ID].WantedBack.IsZero() }))
	all := w.pool.Held.plus(w.pool.Need).plus(boxes)
	// What others freed since the listing may look like the boxes' growth
	// since then, and only as far as they grew.
	grew := 0
	for run, b := range w.boxes {
		listed := 0
		for _, x := range w.usage.Boxes {
			if x.Run == run {
				listed = x.UsedMiB
			}
		}
		grew += max(0, b.UsedMiB-listed)
	}
	base := w.baseMiB + min(max(0, w.usage.baseMiB-w.baseMiB), grew)
	grown := base + w.pool.GrowMiB + w.pool.Need.MemoryMiB + boxes.MemoryMiB
	short := w.pool.Need.VCPU > 0 && all.VCPU > w.pool.Room.VCPU ||
		w.pool.Need.MemoryMiB > 0 && (all.MemoryMiB > w.pool.Room.MemoryMiB || grown+1 > memLimitMiB)
	if !short {
		w.t.Fatalf("seed %d step %d: %d leases wanted back for room that was there: boxes %+v, pool %+v, %d MiB of %d", seed, step, taken, boxes, w.pool, grown, memLimitMiB)
	}
	return taken
}

// checkTimes is after a look: nothing remembered is still to come.
func (w *world) checkTimes(seed, step int) {
	w.t.Helper()
	at := []Stamp{w.s.LastReclaim, w.s.OthersOpen}
	if w.s.Cooldown != nil {
		at = append(at, w.s.Cooldown.OpenSince)
	}
	for _, e := range w.s.Ended {
		at = append(at, e.At)
	}
	for _, l := range w.s.Leases {
		at = append(at, l.WantedBack, Stamp{l.Expires.Add(-1800 * time.Second)})
	}
	for _, a := range at {
		if a.After(w.now) {
			w.t.Fatalf("seed %d step %d: %v is after now, %v: %+v", seed, step, a, w.now, w.s)
		}
	}
}

// checkMarks compares the leases before and after a look. It answers how
// many protected leases stayed while another was taken.
func (w *world) checkMarks(before State, seed, step int) (kept int) {
	w.t.Helper()
	var live []Lease
	for _, l := range before.oldest() {
		if l.WantedBack.IsZero() && w.now.Before(l.Expires.Time) {
			live = append(live, l)
		}
	}
	mayTake, closed := false, false
	for _, g := range w.v.Guards {
		if g.State == hostguard.Closed {
			closed = true
			mayTake = mayTake || !w.core.spares(g)
		}
	}
	safe := w.core.protected(len(live))
	taken := 0
	forGuard := !w.s.LastReclaim.Equal(before.LastReclaim.Time) && !before.LastReclaim.After(w.now) // later: cut back
	for i, l := range live {
		if w.s.Leases[l.ID].WantedBack.IsZero() {
			continue
		}
		taken++
		if i < safe && !mayTake {
			w.t.Fatalf("seed %d step %d: protected lease %d of %d taken: %s", seed, step, i, len(live), w.s.Leases[l.ID].WantedFor)
		}
	}
	if forGuard && (!closed || !before.LastReclaim.IsZero() && w.now.Sub(before.LastReclaim.Time) < w.core.Config.Reclaim.Every) {
		w.t.Fatalf("seed %d step %d: a guard took a lease back too soon or while open", seed, step)
	}
	if taken > 0 {
		return safe
	}
	return 0
}

// playOn runs w, started again from the file, beside a copy of the run that
// went on: the same looks, asks and renewals to both. What w grants the
// other must grant too, at every step until their leases differ. It answers
// how many steps that was.
func (w *world) playOn(on *world, seed, step int, rnd uint64) (compared int) {
	w.t.Helper()
	a, b := *on, *w
	a.listings = slices.Clone(on.listings)
	r := rand.New(rand.NewPCG(rnd, 9))
	// The first looks of a new process have no rates yet. The rates stand
	// still meanwhile: one that passes its limit just then is seen by the run
	// that went on and by nobody else.
	blind := r.IntN(3)
	if len(on.unread) > 0 {
		blind = 0
	}
	for i := range 80 {
		a.drift(r)
		if i <= blind && blind > 0 {
			last := on.v.Readings
			a.cpu, a.pressure, a.iowait, a.net = value(last.CPU), value(last.CPUPressure), value(last.IOWait), value(last.Net)
			clear(a.unread)
		}
		b.baseMiB, b.cpu, b.pressure, b.iowait, b.net = a.baseMiB, a.cpu, a.pressure, a.iowait, a.net
		stated := b.pool.At
		b.pool, b.poolSilent, b.listingFails, b.lag = a.pool, a.poolSilent, a.listingFails, a.lag
		b.pool.At = stated
		b.unread = map[hostguard.Name]bool{}
		for g := range a.unread {
			b.unread[g] = true
		}
		if i < blind {
			for _, g := range []hostguard.Name{hostguard.CPU, hostguard.IOWait, hostguard.Net} {
				b.unread[g] = true
			}
		}
		if i > 0 || r.IntN(2) == 0 { // an ask may come before the first look
			a.tick()
			b.tick()
		}
		if !slices.Equal(a.marks(), b.marks()) || a.held() != b.held() {
			return compared // a guard took a lease back in one run, before the other had a rate
		}
		compared++
		mem, vcpu := 1+r.IntN(12), 1+r.IntN(4)
		x, y := a.core, b.core
		sa, wa := x.Grant(a.s, a.v, a.now, "00000000000000aa", request("probe", mem, vcpu))
		sb, wb := y.Grant(b.s, b.v, b.now, "00000000000000aa", request("probe", mem, vcpu))
		if wb.Status == 201 && wa.Status != 201 {
			w.t.Fatalf("seed %d step %d: %d looks after a restart it granted what the other refused: %s", seed, step, i, wa.Reason)
		}
		if wa.Status != wb.Status {
			return compared // the runs hold different leases from here on
		}
		a.s, b.s = sa, sb
		if r.IntN(3) == 0 {
			a.s, _ = x.Release(a.s, a.now, "00000000000000aa")
			b.s, _ = y.Release(b.s, b.now, "00000000000000aa")
		}
		for _, l := range a.s.oldest() {
			if r.IntN(3) == 0 {
				a.s, _ = x.Renew(a.s, a.now, l.ID, 120)
				b.s, _ = y.Renew(b.s, b.now, l.ID, 120)
			}
		}
	}
	return compared
}

func value(r hostguard.Reading) float64 { v, _ := r.Value(); return v }

// marks is each lease, oldest first, and whether it is wanted back.
func (w *world) marks() (out []string) {
	for _, l := range w.s.oldest() {
		out = append(out, fmt.Sprint(l.ID, l.WantedBack.IsZero()))
	}
	return out
}
