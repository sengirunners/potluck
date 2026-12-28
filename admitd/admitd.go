// Package admitd is a host admission controller, the server side of package
// admissionapi: a host that runs other work beside Potluck boxes asks it
// before each box starts.
//
// The host's memory and processors are shared between the boxes, each
// holding a lease, and the host's other tenants (a CI pool, its owner's
// jobs), which come first and state what they hold and want (Statement).
//
// Core is the decision, with no clock, file or process in it: a State, a
// look at the host and a request go in, a new State and an Answer come out.
// Step takes a look: it ends lapsed leases and marks leases wanted back.
// Grant, Renew and Release answer a holder between looks. Controller joins
// Core to the lease file (Store), the config file and its token files, /proc,
// the UsageSource and the tenants' statements. A new State is saved before a
// grant is answered. Serve puts it on HTTP (Handler). Simulate plays a scenario
// against Core alone. The command potluck admission runs all of it
// (docs/admission-controller.md).
//
// A lease is wanted back, newest first, for one of three reasons, and its
// next renewal then answers 410:
//
//   - a tenant's need does not fit beside the boxes. The oldest leases
//     (boxes.protected) and what lies inside the reserve are spared. A
//     grant leaves boxes.gap_mem_mib more than this needs, so that a small
//     change of the host's memory does not take the new box back;
//   - a guard is closed: one lease per reclaim.every_s, and none while the
//     last one is still on its way out. The protected leases are spared only
//     while every closed guard is one of boxes.spared_by;
//   - the boxes are over their share, because it was lowered or a box
//     without a lease appeared. This spares none.
//
// The boxes are listed now and then, so a run whose lease was given back is
// still listed for a while. It is remembered (Marks.Ended) and counts as on
// its way out until a listing begun after its end; otherwise a healthy box
// would be taken back in its place. A lease that lapsed says nothing about its
// box, which counts on like any box without a lease.
//
// Every limit is the config's (ParseConfig); none has a default here.
package admitd

import "time"

// Amount is memory and processors, in the units of a lease.
type Amount struct {
	MemoryMiB int `json:"memory_mib"`
	VCPU      int `json:"vcpu"`
}

func (a Amount) plus(b Amount) Amount  { return Amount{a.MemoryMiB + b.MemoryMiB, a.VCPU + b.VCPU} }
func (a Amount) minus(b Amount) Amount { return Amount{a.MemoryMiB - b.MemoryMiB, a.VCPU - b.VCPU} }

// atLeast is the larger of the two, in each part.
func (a Amount) atLeast(b Amount) Amount {
	return Amount{max(a.MemoryMiB, b.MemoryMiB), max(a.VCPU, b.VCPU)}
}

// anyOver is whether any part is above zero; fits, whether a is within b.
func (a Amount) anyOver() bool      { return a.MemoryMiB > 0 || a.VCPU > 0 }
func (a Amount) fits(b Amount) bool { return !a.minus(b).anyOver() }
func (a Amount) negative() bool     { return a.MemoryMiB < 0 || a.VCPU < 0 }

// Box is one running box as the host sees it.
type Box struct {
	// Run is the box's run id, the last part of its lease's holder; "" when
	// the box does not say.
	Run string
	// Limits is what the box may use at most. A part that is 0 has no limit,
	// or one that could not be read.
	Limits Amount
	// UsedMiB is the real memory it holds now, without page cache.
	UsedMiB int
	// UsedUnknown is that UsedMiB could not be read. For a grant the box then
	// has all of its limit still to take; no lease is taken back for that.
	UsedUnknown bool
}

// Usage is every box on the host at one time, with or without a lease. The
// zero Usage was never read. At is when the listing began: a box that ended
// before it is not in it.
type Usage struct {
	At    time.Time
	Boxes []Box
}

// Statement is what another tenant says about itself. Every amount is a
// total, not a change since the last one, so a lease granted or ended since
// At does not make it wrong. The zero Statement was never made.
type Statement struct {
	At   time.Time
	Held Amount // what its work holds
	// Need is what it waits for beyond Held, with any room it always wants
	// kept free. Leases are wanted back for it.
	Need Amount
	// Spare is what it may start beyond Held and Need before its next
	// statement. No lease is granted from it, and none is wanted back for it.
	Spare Amount
	// Room is the most its work and the boxes may hold together.
	Room Amount
	// GrowMiB is the real memory its running work may still take.
	GrowMiB int
	// Pause, when set, is why no new lease is to be given, not even inside
	// the reserve. No lease is wanted back for it.
	Pause string
	// PausedSince is when the first of its statements in a row with a Pause
	// was made, for people only.
	PausedSince time.Time
}

func (s Statement) valid() bool {
	return !s.Held.negative() && !s.Need.negative() && !s.Spare.negative() && !s.Room.negative() && s.GrowMiB >= 0
}

// UsageSource lists the boxes. It is asked just before each look, by one
// caller at a time and with no lease waiting for it, so it may take a while,
// but must answer within a limit of its own: the last whole listing when this
// one failed or hangs, whose At then grows old.
type UsageSource interface{ Usage() Usage }
