// Package hostguard reads how busy a Linux host really is and decides, for
// each guard its config names, whether the host is open to more work. It is
// meant for a host's admission controller (package admitd), which cannot
// count what else the host runs.
//
// The two halves are separate. Reader turns /proc into Readings. Guards
// turns Readings into one Status per configured guard, and touches nothing
// else, so any day can be replayed through it.
//
// A guard closes when its reading reaches Close and opens when it falls
// below Reopen; between the two it stays as it was, so it does not flap. It
// starts open: a first reading closes it only at Close or above. Readings
// are compared as measured, never rounded: 79.9 does not reach a Close of 80.
//
// No threshold has a default: a guard the config leaves out is off, and a
// guard without its thresholds is an error. A guard whose reading is missing
// is never open. It is Unreadable, or NoRate while a rate has only one
// sample. Status.Open says whether a guard lets more work in.
//
// Package hostmem is the lender's view of a machine's memory (pressure
// level and swap, for the menu bar). It decides nothing.
package hostguard

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
)

// Name is a guard.
type Name string

const (
	Memory      Name = "mem"          // memory in use, percent: MemTotal less MemAvailable, so page cache counts as free
	CPU         Name = "cpu"          // processors busy, percent: neither idle nor waiting for the disk
	CPUPressure Name = "cpu_pressure" // percent of the last minute some task waited for a processor (PSI "some avg60")
	IOWait      Name = "iowait"       // processor time idle while waiting for the disk, percent
	Net         Name = "net"          // receive rate of one interface, Mbit/s
)

// Config is which guards are on. A nil guard is off.
type Config struct {
	Memory      *Limit
	CPU         *Limit
	CPUPressure *Limit
	// CPUPressureBusy, when set, makes CPU pressure count only on a busy
	// host: from CPU busy percent Close until it falls below Reopen.
	// Pressure is host-wide, so a few tasks held to a few processors read
	// as high pressure on an idle host. Unset, pressure counts by itself.
	CPUPressureBusy *Limit
	IOWait          *Limit
	Net             *NetLimit

	// Window is how far back the rates (CPU, IOWait, Net and
	// CPUPressureBusy) are averaged. Required with any of them.
	Window time.Duration
}

// Limit is one guard's thresholds, in the unit of its reading.
type Limit struct {
	Close  float64 // closes at this or above
	Reopen float64 // opens below this; at most Close
}

// NetLimit is the network guard: a Limit in Mbit/s on one interface.
type NetLimit struct {
	Interface string
	Limit
}

// usesCPU is whether a configured limit needs /proc/stat.
func (c Config) usesCPU() bool { return c.CPU != nil || c.IOWait != nil || c.CPUPressureBusy != nil }

// Validate is every reason the config cannot work, nil when it can.
func (c Config) Validate() error {
	var errs []error
	percent := func(name string, l *Limit) {
		if l == nil {
			return
		}
		errs = append(errs, l.validate(name))
		if l.Close > 100 {
			errs = append(errs, fmt.Errorf("%s: close %v is over 100 percent, so it would never close", name, l.Close))
		}
	}
	percent(string(Memory), c.Memory)
	percent(string(CPU), c.CPU)
	percent(string(CPUPressure), c.CPUPressure)
	percent("cpu_pressure busy", c.CPUPressureBusy)
	percent(string(IOWait), c.IOWait)
	if c.CPUPressureBusy != nil && c.CPUPressure == nil {
		errs = append(errs, errors.New("cpu_pressure busy: set without the cpu_pressure guard it belongs to"))
	}
	if c.Net != nil {
		errs = append(errs, c.Net.validate(string(Net)))
		if c.Net.Interface == "" || strings.ContainsAny(c.Net.Interface, "/: \t\r\n") {
			errs = append(errs, fmt.Errorf("net: %q is no interface name", c.Net.Interface))
		}
	}
	if c.Window < 0 || (c.Window > 0 && c.Window < minSpan) {
		errs = append(errs, fmt.Errorf("window %v is under %v", c.Window, minSpan))
	}
	if c.Window == 0 && (c.usesCPU() || c.Net != nil) {
		errs = append(errs, errors.New("window: required with the cpu, iowait, net or cpu_pressure busy limits"))
	}
	return errors.Join(errs...)
}

// validate checks a limit alone. A threshold of 0 is one left out: no
// reading is below 0, so a guard with it could never be open.
func (l Limit) validate(name string) error {
	for _, t := range []struct {
		word string
		v    float64
	}{{"close", l.Close}, {"reopen", l.Reopen}} {
		if !(t.v > 0) || math.IsInf(t.v, 0) {
			return fmt.Errorf("%s: %s is required, a number over 0 (got %v)", name, t.word, t.v)
		}
	}
	if l.Reopen > l.Close {
		return fmt.Errorf("%s: reopen %v is over close %v", name, l.Reopen, l.Close)
	}
	return nil
}

// ErrNoRate is why a rate has no value yet: its counter has been read only
// once, or began again.
var ErrNoRate = errors.New("no rate yet: the counter needs a second sample")

var errNotRead = errors.New("not read")

// Reading is one measured value, or why there is none. The zero Reading is
// one nobody took, never the value 0.
type Reading struct {
	value float64
	ok    bool
	err   error
}

// Measured is a reading of v. A v that no host can have (negative, not a
// number) is a failed reading.
func Measured(v float64) Reading {
	if !(v >= 0) || math.IsInf(v, 0) {
		return Failed(fmt.Errorf("%v is no reading", v))
	}
	return Reading{value: v, ok: true}
}

// Failed is a reading that could not be taken; ErrNoRate says it only needs
// more time.
func Failed(err error) Reading { return Reading{err: err} }

// Value is the measured value, or the error that explains its absence.
func (r Reading) Value() (float64, error) {
	switch {
	case r.ok:
		return r.value, nil
	case r.err != nil:
		return 0, r.err
	}
	return 0, errNotRead
}

// Readings is one look at the host. A guard that is off needs none.
type Readings struct {
	Memory, CPU, CPUPressure, IOWait, Net Reading
}

// State is what a guard says. The zero State is not Open.
type State int

const (
	Unreadable State = iota // its reading could not be taken
	NoRate                  // its rate has too few samples yet
	Closed
	Open
)

func (s State) String() string {
	switch s {
	case Unreadable:
		return "unreadable"
	case NoRate:
		return "no_rate"
	case Closed:
		return "closed"
	case Open:
		return "open"
	}
	return fmt.Sprintf("State(%d)", int(s))
}

// Status is one guard now.
type Status struct {
	Guard Name
	State State
	Limit Limit
	// Reading is what the guard measured; its Value answers an error when
	// that is missing.
	Reading Reading
	// Err is why State is Unreadable or NoRate: the guard's own reading, or
	// the CPU reading that Config.CPUPressureBusy needs.
	Err error
	// Ignored is CPU pressure past its limit on a host not busy enough for
	// it to count (Config.CPUPressureBusy).
	Ignored bool
}

// Open is whether the guard lets more work in: only an open guard does, not
// one that could not be read.
func (s Status) Open() bool { return s.State == Open }

// Guards holds each configured guard's side between readings. One
// goroutine uses it at a time.
type Guards struct {
	mem, cpu, pressure, busy, io, net *latch
}

// New is the guards of a valid config.
func New(c Config) (*Guards, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	g := &Guards{mem: newLatch(c.Memory), cpu: newLatch(c.CPU), pressure: newLatch(c.CPUPressure),
		busy: newLatch(c.CPUPressureBusy), io: newLatch(c.IOWait)}
	if c.Net != nil {
		g.net = newLatch(&c.Net.Limit)
	}
	return g, nil
}

// busyName is CPUPressureBusy's side in Past.
const busyName = string(CPUPressure) + "_busy"

func (g *Guards) latches() map[string]*latch {
	return map[string]*latch{string(Memory): g.mem, string(CPU): g.cpu, string(CPUPressure): g.pressure,
		busyName: g.busy, string(IOWait): g.io, string(Net): g.net}
}

// Past names, sorted, the limits the host has reached and not yet fallen
// back from. Between Close and Reopen only this memory tells the two sides
// apart, so a program that restarts keeps it and gives it to SetPast.
func (g *Guards) Past() []string {
	var out []string
	for name, l := range g.latches() {
		if l != nil && l.closed {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

// SetPast puts each limit on the side past says. A name of no configured
// limit is ignored: the config changed since.
func (g *Guards) SetPast(past []string) {
	for name, l := range g.latches() {
		if l != nil {
			l.closed = slices.Contains(past, name)
		}
	}
}

// Decide takes one look at the host and answers every configured guard,
// always in the same order. No guards, no statuses.
func (g *Guards) Decide(r Readings) []Status {
	var out []Status
	add := func(name Name, l *latch, r Reading) {
		if l != nil {
			out = append(out, l.status(name, r))
		}
	}
	add(Memory, g.mem, r.Memory)
	add(CPU, g.cpu, r.CPU)
	if g.pressure != nil {
		out = append(out, g.decidePressure(r))
	}
	add(IOWait, g.io, r.IOWait)
	add(Net, g.net, r.Net)
	return out
}

// decidePressure is the pressure guard behind its busy limit. Both step at
// every look, so each keeps its own hysteresis.
func (g *Guards) decidePressure(r Readings) Status {
	s := g.pressure.status(CPUPressure, r.CPUPressure)
	if g.busy == nil {
		return s
	}
	busy := g.busy.status(CPU, r.CPU)
	if s.State != Closed {
		return s
	}
	switch busy.State {
	case Closed: // busy enough: the pressure counts
	case Open:
		s.State, s.Ignored = Open, true
	default:
		s.State, s.Err = busy.State, fmt.Errorf("cpu busy: %w", busy.Err)
	}
	return s
}

// latch is one limit and which side of it the host is on.
type latch struct {
	limit  Limit
	closed bool
}

func newLatch(l *Limit) *latch {
	if l == nil {
		return nil
	}
	return &latch{limit: *l}
}

// status takes one reading. A missing one leaves the side as it was.
func (l *latch) status(name Name, r Reading) Status {
	s := Status{Guard: name, Limit: l.limit, Reading: r}
	v, err := r.Value()
	if err != nil {
		s.Err = err
		if errors.Is(err, ErrNoRate) {
			s.State = NoRate
		}
		return s
	}
	l.closed = v >= l.limit.Close || l.closed && v >= l.limit.Reopen
	s.State = Open
	if l.closed {
		s.State = Closed
	}
	return s
}
