package admitd

import (
	"cmp"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/sengirunners/potluck/admissionapi"
	"github.com/sengirunners/potluck/hostguard"
)

// Core decides. It keeps nothing: what it must remember is in State.
type Core struct {
	Config  Config // one ParseConfig accepted
	Machine Amount // the whole host
	// Block, when set, refuses every new lease and is the reason.
	Block string
}

// Look is what a controller sees at one time.
type Look struct {
	At       time.Time
	Before   time.Time // when this process looked last; zero for never
	Readings hostguard.Readings
	Usage    Usage
	Tenants  map[string]Statement // by Tenant.Name; one left out was never made
	// ListedMemory is the host's memory when Usage was listed: the reading
	// taken nearest Usage.At.
	ListedMemory hostguard.Reading
}

// View is a look with each guard's answer. The zero View is no look yet: it
// grants nothing.
type View struct {
	Look
	Guards []hostguard.Status
	// Since is every tenant's last statement when a holder asks, which may
	// be newer than the look; nil for none. SinceMemory is the host's memory
	// when the last of them was made, or at the look when that was later: by
	// the look's own, what a tenant's work took since would be in no number.
	Since       map[string]Statement
	SinceMemory hostguard.Reading
}

// Answer is what a holder is told. Status is the HTTP status of package
// admissionapi's contract, 400 for a request that can never be granted.
type Answer struct {
	Status    int
	Lease     string    // with 200 and 201
	ExpiresAt time.Time // with 200 and 201
	Reason    string    // with every refusal
	RetryS    int       // with 409
}

func refused(status int, format string, a ...any) Answer {
	return Answer{Status: status, Reason: fmt.Sprintf(format, a...)}
}

// Step takes one look at the host: the guards answer, lapsed leases end, and
// leases are marked wanted back.
func (c Core) Step(s State, look Look) (State, View) {
	guards, err := hostguard.New(c.Config.Guards)
	if err != nil {
		panic(err) // ParseConfig refuses it
	}
	now := look.At
	s = s.clone()
	c.cutBack(&s, now)
	guards.SetPast(s.Past)
	v := View{Look: look, Guards: guards.Decide(look.Readings)}
	s.Past = guards.Past()

	s.sweep(now)
	s.Ended = slices.DeleteFunc(s.Ended, func(e Ended) bool { return look.Usage.At.After(e.At.Time) })
	c.reclaimForRoom(&s, v)
	c.watchGuards(&s, v)
	c.reclaimForGuards(&s, v)
	return s, v
}

// cutBack makes every remembered time that is still to come now. The clock
// was set back, and each wait would last as much longer. Granted stays: only
// newLeases reads it.
func (c Core) cutBack(s *State, now time.Time) {
	s.LastReclaim, s.OthersOpen = s.LastReclaim.notAfter(now), s.OthersOpen.notAfter(now)
	if s.Cooldown != nil {
		s.Cooldown.OpenSince = s.Cooldown.OpenSince.notAfter(now)
	}
	for i := range s.Ended {
		s.Ended[i].At = s.Ended[i].At.notAfter(now)
	}
	for id, l := range s.Leases {
		l.WantedBack = l.WantedBack.notAfter(now)
		l.Expires = l.Expires.notAfter(until(now, c.longest(l)).Time)
		s.Leases[id] = l
	}
}

// longest is the most seconds a lease may be extended to: never below the
// TTL it was granted with, which its holder plans its renewals on.
func (c Core) longest(l Lease) int { return max(int(c.Config.Boxes.TTLMax/time.Second), l.TTLS) }

// sweep drops the leases nobody renewed in time. Nobody said that their boxes
// are gone, so one that is listed counts from now on as a box without a lease.
func (s *State) sweep(now time.Time) {
	maps.DeleteFunc(s.Leases, func(_ string, l Lease) bool { return !now.Before(l.Expires.Time) })
}

// fresh is whether something of time at is at most old at now. What is from
// the future is not: the clock was set back, and nobody knows its age.
func fresh(at, now time.Time, old time.Duration) bool {
	age := now.Sub(stampOf(at).Time)
	return age >= 0 && age <= old
}

// Grant answers a holder asking for room now, on the last look; both its
// statements and those made since must leave the room. id is the new lease's.
// The answer is good only once the State is saved.
func (c Core) Grant(s State, v View, now time.Time, id string, req admissionapi.LeaseRequest) (State, Answer) {
	ask := Amount{req.MemoryMiB, req.VCPU}
	switch {
	case ask.MemoryMiB <= 0 || ask.VCPU <= 0:
		return s, refused(http.StatusBadRequest, "vcpu and memory_mib must be over 0")
	case strings.TrimSpace(req.Holder) == "" || len(req.Holder) > maxHolder:
		return s, refused(http.StatusBadRequest, "holder is required, at most %d bytes", maxHolder)
	case req.TTLS <= 0:
		return s, refused(http.StatusBadRequest, "ttl_s must be over 0")
	}
	s = s.clone()
	s.sweep(now)
	for _, l := range s.Leases {
		if l.Holder != req.Holder {
			continue
		}
		// A holder that got no answer asks again: it has its lease already.
		if !l.WantedBack.IsZero() {
			a := refused(http.StatusConflict, "this lease is wanted back: %s", l.WantedFor)
			a.RetryS = c.retryS(s, now)
			return s, a
		}
		if l.size() != ask {
			return s, refused(http.StatusBadRequest, "holder %s has a lease of %d vCPU and %d MiB already", l.Holder, l.VCPU, l.MemoryMiB)
		}
		if exp := until(now, min(req.TTLS, c.longest(l))); exp.After(l.Expires.Time) {
			l.Expires = exp
			s.Leases[l.ID] = l
		}
		return s, Answer{Status: http.StatusOK, Lease: l.ID, ExpiresAt: l.Expires.Time}
	}
	if most := int(c.Config.Boxes.TTLMax / time.Second); req.TTLS > most {
		return s, refused(http.StatusBadRequest, "ttl_s %d is over this host's %d", req.TTLS, most)
	}
	if v.At.IsZero() {
		a := refused(http.StatusConflict, "this host's controller is starting")
		a.RetryS = startingRetryS
		return s, a
	}
	why := c.refusal(s, v, now, ask)
	if why == "" && v.Since != nil {
		v.Tenants, v.Readings.Memory = v.Since, v.SinceMemory
		why = c.refusal(s, v, now, ask)
	}
	if why == "" {
		why = c.paused(v)
	}
	if why != "" {
		a := refused(http.StatusConflict, "%s", why)
		a.RetryS = c.retryS(s, now)
		return s, a
	}
	l := Lease{ID: id, Holder: req.Holder, Run: runOf(req.Holder), VCPU: ask.VCPU, MemoryMiB: ask.MemoryMiB,
		TTLS: req.TTLS, Seq: s.nextSeq(), Granted: stampOf(now), Expires: until(now, req.TTLS)}
	s.Leases[id] = l
	return s, Answer{Status: http.StatusCreated, Lease: id, ExpiresAt: l.Expires.Time}
}

// paused is why a tenant wants no new lease given, "" when none does. Only
// its last statement counts, so that the next one without it ends it at once.
func (c Core) paused(v View) string {
	for _, t := range c.Config.Tenants {
		if why := v.Tenants[t.Name].Pause; why != "" {
			return t.Name + " wants no new box started now: " + why
		}
	}
	return ""
}

const (
	maxHolder      = 300
	startingRetryS = 5 // the first look is seconds away
)

func until(now time.Time, ttlS int) Stamp { return stampOf(now.Add(time.Duration(ttlS) * time.Second)) }

// Renew extends a lease to ttlS from now, or to the TTL it has when ttlS is
// 0. A longer ttlS than allowed is shortened.
func (c Core) Renew(s State, now time.Time, id string, ttlS int) (State, Answer) {
	s = s.clone()
	s.sweep(now)
	l, ok := s.Leases[id]
	switch {
	case !ok:
		return s, refused(http.StatusNotFound, "no such lease: it lapsed or was given back")
	case !l.WantedBack.IsZero():
		return s, refused(http.StatusGone, "this lease is wanted back: %s", l.WantedFor)
	}
	if ttlS <= 0 {
		ttlS = l.TTLS
	}
	l.Expires = until(now, min(ttlS, c.longest(l)))
	s.Leases[id] = l
	return s, Answer{Status: http.StatusOK, Lease: id, ExpiresAt: l.Expires.Time}
}

// Release gives a lease back.
func (c Core) Release(s State, now time.Time, id string) (State, Answer) {
	l, ok := s.Leases[id]
	if !ok {
		return s, refused(http.StatusNotFound, "no such lease")
	}
	s = s.clone()
	s.end(l, now)
	return s, Answer{Status: http.StatusNoContent}
}

// refusal is why a lease of ask cannot be granted now, "" when it can.
// Reasons hold no changing numbers but the share's use, so that a holder
// asking again reads the same one.
func (c Core) refusal(s State, v View, now time.Time, ask Amount) string {
	cfg := c.Config
	if c.Block != "" {
		return c.Block
	}
	b := c.books(s, v)
	if !ask.fits(b.share) { // first: no sum below can overflow
		return "the box is larger than the boxes' share of this host"
	}
	if !fresh(v.At, now, cfg.ReadingsMaxAge) {
		return "this host has not been measured in the last few seconds"
	}
	var shut []string
	for _, g := range v.Guards {
		if !g.Open() {
			shut = append(shut, guardReason(g))
		}
	}
	if len(shut) > 0 {
		return "this host is closed to new boxes: " + strings.Join(shut, ", ")
	}
	if !fresh(v.Usage.At, now, cfg.Boxes.UsageMaxAge) {
		return "this host cannot list its boxes now"
	}
	if t := c.silent(v, now); t != "" {
		return t + " has not said lately what it needs of this host"
	}
	after := b.held.plus(ask)
	inReserve := after.fits(b.reserve)
	if owed, who := c.owed(b, v, now); owed.anyOver() && !inReserve {
		return who + " needs this host's room now"
	}
	if c.cooldownLeft(s, now) > 0 && !c.oneBoxInHold(s, v, now) {
		return "this host is settling after it took a box's room back"
	}
	if p := cfg.Pacing; p != nil && c.netMbit(v)+float64(c.newLeases(s, now)+1)*p.PerBoxMbit > c.netRoom() {
		return "this host is letting its uplink settle between new boxes"
	}
	if after.MemoryMiB > b.share.MemoryMiB {
		return fmt.Sprintf("the boxes' share of this host's memory is full (%d of %d MiB in use)", b.held.MemoryMiB, b.share.MemoryMiB)
	}
	if after.VCPU > b.share.VCPU {
		return fmt.Sprintf("the boxes' share of this host's processors is full (%d of %d vCPU in use)", b.held.VCPU, b.share.VCPU)
	}
	return c.noRoom(b, v, ask, inReserve)
}

// noRoom is the last check: what the other tenants leave, and the host's
// real memory once everything has grown. Inside the reserve only the real
// memory counts, since the tenants never planned on the rest. Past it the
// box also leaves the gap free, or it would soon be wanted back.
func (c Core) noRoom(b books, v View, ask Amount, inReserve bool) string {
	left, limited := c.memoryLeft(v, v.Readings.Memory)
	if _, err := v.Readings.Memory.Value(); limited && err != nil {
		return "this host's memory cannot be read" // the look read it, and the last statement's reading failed
	}
	left -= b.growMiB + ask.MemoryMiB
	if inReserve {
		if limited && left < 0 {
			return "this host's memory cannot hold the boxes' reserve now"
		}
		return ""
	}
	gap := c.Config.Boxes.GapMiB
	after := b.held.plus(ask).atLeast(b.reserve)
	for _, t := range c.Config.Tenants {
		st := v.Tenants[t.Name]
		if !st.Held.plus(st.Need).plus(st.Spare).plus(after).plus(Amount{MemoryMiB: gap}).fits(st.Room) {
			return "no room for boxes is left on this host after " + t.Name
		}
		left -= st.Need.MemoryMiB + st.Spare.MemoryMiB
	}
	left -= after.MemoryMiB - (b.held.MemoryMiB + ask.MemoryMiB) // the reserve not used yet
	if limited && left < gap {
		return "this host's memory has no room left for the box"
	}
	return ""
}

func guardReason(g hostguard.Status) string {
	what := map[hostguard.Name]string{hostguard.Memory: "memory", hostguard.CPU: "processor use",
		hostguard.CPUPressure: "waiting for processors", hostguard.IOWait: "waiting for the disk", hostguard.Net: "uplink"}[g.Guard]
	switch g.State {
	case hostguard.Closed:
		unit := "%"
		if g.Guard == hostguard.Net {
			unit = " Mbit/s"
		}
		return fmt.Sprintf("%s is at its limit of %v%s", what, g.Limit.Close, unit)
	case hostguard.NoRate:
		return what + " is not measured yet"
	}
	return what + " cannot be read"
}

// silent is a tenant whose last statement is too old or makes no sense, ""
// when there is none.
func (c Core) silent(v View, now time.Time) string {
	for _, t := range c.Config.Tenants {
		if st := v.Tenants[t.Name]; !fresh(st.At, now, t.MaxAge) || !st.valid() {
			return t.Name
		}
	}
	return ""
}

// holding is what one lease and its box, or one box without a lease, takes.
type holding struct {
	lease   *Lease // nil for a box without one
	size    Amount
	growMiB int // real memory it could still take when it was listed
	// unreadMiB is what it may take besides, or have already: nobody could
	// read which.
	unreadMiB int
}

// grow sets what a holding of a known size may still take, by its listed box.
func (h *holding) grow(x Box) {
	h.growMiB, h.unreadMiB = max(0, h.size.MemoryMiB-x.UsedMiB), 0
	if x.UsedUnknown {
		h.growMiB, h.unreadMiB = 0, h.size.MemoryMiB
	}
}

// books is what the boxes hold and may hold.
type books struct {
	share, reserve Amount
	leases         []holding // oldest first
	ended          []holding // listed boxes of State.Ended
	held           Amount    // everything
	growMiB        int       // from the host's reading now
	// The boxes without a lease whose limits nobody knows count in held and
	// growMiB as the rest of the share. They are guesses, so no lease is
	// taken back for them: known and knownGrowMiB leave them out.
	known        Amount
	knownGrowMiB int // since the listing
	unknownUsed  int
	// endedUsedMiB is what the boxes of ended had taken when they were
	// listed: free by now, so no longer in the host's reading.
	endedUsedMiB int
}

func (c Core) books(s State, v View) books {
	cfg := c.Config.Boxes
	b := books{share: cfg.share(c.Machine)}
	b.reserve = Amount{min(cfg.Reserve.MemoryMiB, b.share.MemoryMiB), min(cfg.Reserve.VCPU, b.share.VCPU)}
	boxes := slices.Clone(v.Usage.Boxes)
	unread := 0
	add := func(h holding) {
		b.known = b.known.plus(h.size)
		b.knownGrowMiB += h.growMiB
		unread += h.unreadMiB
	}
	// join makes a lease and its own box one: the larger of the two.
	join := func(run string, h *holding) (listed bool) {
		i := slices.IndexFunc(boxes, func(x Box) bool { return x.Run != "" && x.Run == run })
		if i < 0 {
			return false
		}
		h.size = h.size.atLeast(boxes[i].Limits)
		h.grow(boxes[i])
		boxes = slices.Delete(boxes, i, i+1)
		return true
	}
	for _, l := range s.oldest() {
		h := holding{lease: &l, size: l.size(), growMiB: l.MemoryMiB}
		join(l.Run, &h)
		b.leases = append(b.leases, h)
		add(h)
	}
	for _, e := range s.Ended {
		if h := (holding{size: Amount{e.MemoryMiB, e.VCPU}}); join(e.Run, &h) {
			b.endedUsedMiB += h.size.MemoryMiB - h.growMiB
			h.unreadMiB = 0 // counted with endedUsedMiB
			b.ended = append(b.ended, h)
			add(h)
		}
	}
	var limits Amount
	unknown := false
	for _, x := range boxes {
		if x.Limits.MemoryMiB > 0 && x.Limits.VCPU > 0 {
			h := holding{size: x.Limits}
			h.grow(x)
			add(h)
			continue
		}
		unknown = true
		limits = limits.plus(x.Limits)
		b.unknownUsed += x.UsedMiB
	}
	b.held, b.growMiB = b.known, b.knownGrowMiB+b.endedUsedMiB+unread
	if unknown {
		rest := b.share.minus(b.known).atLeast(limits)
		b.held = b.held.plus(rest)
		b.growMiB += max(0, rest.MemoryMiB-b.unknownUsed)
	}
	return b
}

// memoryLeft is the real memory under the mem guard's limit at a reading,
// less what the tenants' running work will still take. The boxes' own growth
// is the caller's. limited is false without a mem guard.
func (c Core) memoryLeft(v View, at hostguard.Reading) (mib int, limited bool) {
	if c.Config.Guards.Memory == nil {
		return 0, false
	}
	used, err := at.Value()
	if err != nil {
		return 0, true
	}
	mib = int(math.Floor(float64(c.Machine.MemoryMiB) * (c.Config.Guards.Memory.Close - used) / 100))
	for _, t := range c.Config.Tenants {
		mib -= v.Tenants[t.Name].GrowMiB
	}
	return mib, true
}

// owed is what the tenants need and do not have, over zero in a part that
// is short, and the first tenant that waits for such a part. Nothing is owed on a
// statement too old to act on.
func (c Core) owed(b books, v View, now time.Time) (owed Amount, who string) {
	if c.silent(v, now) != "" {
		return Amount{}, ""
	}
	boxes := b.known.atLeast(b.reserve)
	var need int
	var waits string // the first tenant that waits for memory
	for _, t := range c.Config.Tenants {
		st := v.Tenants[t.Name]
		over := st.Held.plus(st.Need).plus(boxes).minus(st.Room)
		if st.Need.MemoryMiB > 0 {
			need += st.Need.MemoryMiB
			waits = cmp.Or(waits, t.Name)
		} else {
			over.MemoryMiB = 0
		}
		if st.Need.VCPU <= 0 {
			over.VCPU = 0
		}
		owed = owed.atLeast(over)
		if who == "" && over.anyOver() {
			who = t.Name
		}
	}
	_, errNow := v.Readings.Memory.Value()
	_, errListed := v.ListedMemory.Value()
	if errNow == nil && errListed == nil && need > 0 {
		// What a box took since it was listed is in the reading now, and
		// still to come by the listing: only the reading from then counts it
		// once. That one still holds what others freed since, so what
		// either reading has room for is no shortage.
		if left, limited := c.memoryLeft(v, v.ListedMemory); limited {
			leftNow, _ := c.memoryLeft(v, v.Readings.Memory)
			left = max(left, leftNow-b.endedUsedMiB)
			left -= b.knownGrowMiB + boxes.MemoryMiB - b.known.MemoryMiB
			if short := need - left - b.unknownUsed; short > 0 {
				owed.MemoryMiB = max(owed.MemoryMiB, short)
				who = cmp.Or(who, waits)
			}
		}
	}
	return owed, who
}

// protected is how many of n leases, the oldest, are protected.
func (c Core) protected(n int) int { return min(n, c.Config.Boxes.Protected) }

// reclaimForRoom marks leases wanted back, newest first, until giving them
// back covers what the tenants are owed and what is over the share. A lease
// pays a tenant only with its part past the reserve. On an old listing it
// takes nothing: the room may have been given back since.
func (c Core) reclaimForRoom(s *State, v View) {
	if !fresh(v.Usage.At, v.At, c.Config.Boxes.UsageMaxAge) {
		return
	}
	b := c.books(*s, v)
	owed, who := c.owed(b, v, v.At)
	over := b.known.minus(b.share)
	kept := b.known
	paid := func(size Amount) Amount {
		return kept.atLeast(b.reserve).minus(kept.minus(size).atLeast(b.reserve))
	}
	take := func(h holding) {
		owed, over, kept = owed.minus(paid(h.size)), over.minus(h.size), kept.minus(h.size)
	}
	for _, h := range b.ended {
		take(h)
	}
	var live []holding
	for _, h := range b.leases {
		if h.lease.WantedBack.IsZero() {
			live = append(live, h)
		} else {
			take(h) // on its way out: never ask for the same room twice
		}
	}
	safe := c.protected(len(live))
	for i, h := range slices.Backward(live) {
		pay := paid(h.size)
		helps := owed.MemoryMiB > 0 && pay.MemoryMiB > 0 || owed.VCPU > 0 && pay.VCPU > 0
		switch {
		case i >= safe && helps:
			s.wantBack(*h.lease, v.At, who+" needs this host's room")
		case over.anyOver():
			s.wantBack(*h.lease, v.At, "the boxes are over their share of this host")
		default:
			continue
		}
		take(h)
	}
}

func (s State) wantBack(l Lease, now time.Time, why string) {
	l.WantedBack, l.WantedFor = stampOf(now), why
	s.Leases[l.ID] = l
}

// watchGuards keeps the clocks that say how long the guards have been open.
// A guard that cannot be read stops them like a closed one: it may be
// hiding that.
func (c Core) watchGuards(s *State, v View) {
	now := v.At
	// It ended before this look, whatever this one sees. After a time nobody
	// looked, this look has to see the guards open first.
	if fresh(v.Before, now, c.Config.ReadingsMaxAge) && c.cooldownLeft(*s, now) <= 0 {
		s.Cooldown = nil
	}
	open, othersOpen, sparedOnly := true, true, true
	for _, g := range v.Guards {
		if g.Open() {
			continue
		}
		open = false
		othersOpen = othersOpen && g.Guard == hostguard.Net
		sparedOnly = sparedOnly && c.spares(g)
	}
	s.OthersOpen = since(s.OthersOpen, othersOpen, now)
	if s.Cooldown == nil {
		return
	}
	if !open && !s.Cooldown.OpenSince.IsZero() {
		s.Cooldown.OpenBeforeS += now.Sub(s.Cooldown.OpenSince.Time).Seconds()
	}
	if !sparedOnly {
		s.Cooldown.OpenBeforeS = 0
	}
	s.Cooldown.OpenSince = since(s.Cooldown.OpenSince, open, now)
	if c.cooldownLeft(*s, now) <= 0 {
		s.Cooldown = nil
	}
}

// since is the start of the stretch that on is true for, zero while it is not.
func since(start Stamp, on bool, now time.Time) Stamp {
	switch {
	case !on:
		return Stamp{}
	case start.IsZero():
		return stampOf(now)
	}
	return start
}

func (c Core) spares(g hostguard.Status) bool {
	return slices.Contains(c.Config.Boxes.SparedBy, g.Guard)
}

// renewGrace is how late past a third of its TTL a holder may hear that its
// lease is wanted back (the client's wait between renewals that fail).
const renewGrace = 5 * time.Second

// reclaimForGuards marks the newest lease wanted back while a guard is
// closed: what the boxes do to the processors, the disk or the uplink is in
// no room arithmetic.
func (c Core) reclaimForGuards(s *State, v View) {
	r, now := c.Config.Reclaim, v.At
	if r == nil {
		return
	}
	var closed []string
	spared := true
	for _, g := range v.Guards {
		if g.State == hostguard.Closed {
			closed = append(closed, guardReason(g))
			spared = spared && c.spares(g)
		}
	}
	if len(closed) == 0 || !s.LastReclaim.IsZero() && now.Sub(s.LastReclaim.Time) < r.Every {
		return
	}
	var live []Lease
	for _, l := range s.oldest() {
		if l.WantedBack.IsZero() {
			live = append(live, l)
			continue
		}
		if now.Sub(l.WantedBack.Time) < time.Duration(l.TTLS)*time.Second/3+renewGrace {
			return // on its way out, whatever it was wanted for: see what that does first
		}
	}
	safe := 0
	if spared {
		safe = c.protected(len(live))
	}
	if len(live) == safe {
		return
	}
	s.wantBack(live[len(live)-1], now, strings.Join(closed, ", "))
	s.LastReclaim = stampOf(now)
	if r.Cooldown > 0 {
		s.Cooldown = &Cooldown{}
	}
}

// cooldown is the configured wait, 0 for none.
func (c Core) cooldown() time.Duration {
	if c.Config.Reclaim == nil {
		return 0
	}
	return c.Config.Reclaim.Cooldown
}

func (c Core) cooldownLeft(s State, now time.Time) time.Duration {
	switch cd := s.Cooldown; {
	case cd == nil:
		return 0
	case cd.OpenSince.IsZero():
		return c.cooldown()
	default:
		return min(c.cooldown(), max(0, c.cooldown()-now.Sub(cd.OpenSince.Time)))
	}
}

// eased is whether the cooldown lets one box at a time start on a quiet
// uplink: every other guard has been open for the whole time, or all of them
// have in several stretches, so that blips which take nothing back do not
// keep every box out.
func (c Core) eased(s State, now time.Time) bool {
	if c.Config.Pacing == nil || c.Config.Pacing.HoldBoxMbit == 0 || c.cooldownLeft(s, now) <= 0 {
		return false
	}
	if !s.OthersOpen.IsZero() && now.Sub(s.OthersOpen.Time) >= c.cooldown() {
		return true
	}
	total := s.Cooldown.OpenBeforeS
	if !s.Cooldown.OpenSince.IsZero() {
		total += now.Sub(s.Cooldown.OpenSince.Time).Seconds()
	}
	return total >= c.cooldown().Seconds()
}

func (c Core) oneBoxInHold(s State, v View, now time.Time) bool {
	return c.eased(s, now) && c.newLeases(s, now) == 0 && c.netMbit(v)+c.Config.Pacing.HoldBoxMbit <= c.netRoom()
}

// netMbit is the uplink's reading; netRoom, how high grants may take it.
// Pacing needs the net guard, and a guard without a reading refuses first.
func (c Core) netMbit(v View) float64 {
	mbit, err := v.Readings.Net.Value()
	if err != nil {
		return math.Inf(1)
	}
	return mbit
}

func (c Core) netRoom() float64 { return c.Config.Guards.Net.Close * c.Config.Pacing.AdmitPct / 100 }

// newLeases is how many leases are too new for the uplink's reading to show
// their boxes.
func (c Core) newLeases(s State, now time.Time) (n int) {
	for _, l := range s.Leases {
		if l.WantedBack.IsZero() && now.Sub(l.Granted.Time).Abs() < c.Config.Pacing.Ramp { // before it: the clock was set back
			n++
		}
	}
	return n
}

// retryS is when to ask again: once the cooldown can be over, or soon while
// it lets single boxes through.
func (c Core) retryS(s State, now time.Time) int {
	wait := c.Config.Boxes.Retry
	if !c.eased(s, now) {
		wait = max(wait, c.cooldownLeft(s, now))
	}
	return seconds(wait)
}

// seconds is d in whole seconds, a part of one as one.
func seconds(d time.Duration) int { return int(math.Ceil(d.Seconds())) }
