package admitd

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io/fs"
	"net/http"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/sengirunners/potluck/admissionapi"
	"github.com/sengirunners/potluck/hostguard"
)

// Options is what a Controller is made of.
type Options struct {
	ConfigFile string // ParseConfig's format
	Machine    Amount // the whole host
	Root       fs.FS  // the host's root directory (hostguard.NewReader)
	Usage      UsageSource
	Now        func() time.Time                 // nil: time.Now
	Logf       func(format string, args ...any) // nil: no log
}

// Controller is a Core with its files and sources. Safe for concurrent use.
type Controller struct {
	opts    Options
	looking sync.Mutex // one Tick at a time; taken before mu

	mu        sync.Mutex
	core      Core
	files     files     // what core and the doors run on
	applied   time.Time // when they were
	tried     string    // the key of the files last taken or refused
	next      string    // the key of files seen changed once (Poll)
	reader    *hostguard.Reader
	store     *Store
	state     State
	view      View
	statement map[string]Statement // each tenant's last, by name
	since     hostguard.Reading    // View.SinceMemory
	refusal   *Refusal             // the last one
	memory    memoryLog            // what listings are matched with
	// Why no new lease is granted: the config file does not load, the lease
	// file does not save. nil when fine.
	badConfig, unsaved error
}

// Open starts a controller. It needs a config that loads and a lease file no
// other controller holds; it grants nothing before the first Tick. A lease
// file that reads but does not save is no error: the leases in it must go on
// renewing, and nothing new is granted until a Tick saves.
func Open(o Options) (*Controller, error) {
	if o.Machine.MemoryMiB <= 0 || o.Machine.VCPU <= 0 {
		return nil, fmt.Errorf("the host's size is not known: %+v", o.Machine)
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	c := &Controller{opts: o, statement: map[string]Statement{}}
	if err := c.take(readFiles(o.ConfigFile)); err != nil {
		return nil, err
	}
	leases := c.core.Config.LeaseFile
	store, state, dropped, err := OpenStore(leases)
	if err != nil {
		return nil, err
	}
	for _, d := range dropped {
		o.Logf("lease file %s: left out %s", leases, d)
	}
	c.store = store
	c.logConfig()
	if err := c.keep(state); err != nil {
		o.Logf("no new leases, the lease file does not save: %v", err)
	}
	return c, nil
}

// now is the time, in a lease file's precision. Read it only with mu held:
// a time from before the wait for mu would be older than the last look.
func (c *Controller) now() time.Time { return stampOf(c.opts.Now()).Time }

// Addr is where the config says to serve. It never changes: a new address
// takes a restart.
func (c *Controller) Addr() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.core.Config.Listen.Addr
}

// Close gives the lease file up. The leases stay in it. After it every call
// fails, so that a holder asks again and reaches the next controller.
func (c *Controller) Close() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.store.Close()
}

// take puts files into effect, or changes nothing but badConfig.
func (c *Controller) take(f files) (err error) {
	defer func() {
		if err == nil && c.store != nil { // Open says it once it has the lease file
			c.logConfig()
		} else if err != nil && c.files.key != "" {
			c.opts.Logf("no new leases until this is fixed: %v", err)
		}
		c.badConfig, c.tried, c.next = err, f.key, ""
	}()
	cfg := f.config
	if err = f.err; err == nil {
		err = cfg.fitsHost(c.opts.Machine)
	}
	if err == nil && c.files.key != "" {
		err = c.core.Config.needsRestart(cfg)
	}
	if err != nil {
		return fmt.Errorf("config %s: %w", c.opts.ConfigFile, err)
	}
	// The reader keeps the samples its rates need: a new one only for new guards.
	if c.reader == nil || !reflect.DeepEqual(cfg.Guards, c.core.Config.Guards) {
		r, err := hostguard.NewReader(cfg.Guards, c.opts.Root)
		if err != nil {
			return err
		}
		c.reader = r
		c.view = View{} // the last look has no answer from the new guards
	}
	if c.files.sha256 != f.sha256 {
		c.applied = c.now()
	}
	c.core, c.files = Core{Config: cfg, Machine: c.opts.Machine}, f
	return nil
}

func (c *Controller) logConfig() {
	c.opts.Logf("config %s is in effect, sha256 %s", c.opts.ConfigFile, c.files.sha256)
}

// Reload reads the config file and its token files again. When that fails
// the last good ones stay, for the leases there are, and no new lease is
// granted until a reload succeeds.
func (c *Controller) Reload() error {
	f := readFiles(c.opts.ConfigFile)
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.take(f)
}

// Poll is Reload once the files have changed and stood still from one Poll
// to the next: half of a file being written may be a whole config that
// leaves a guard out.
func (c *Controller) Poll() {
	f := readFiles(c.opts.ConfigFile)
	c.mu.Lock()
	defer c.mu.Unlock()
	switch f.key {
	case c.tried:
		c.next = ""
	case c.next:
		_ = c.take(f) // logged, and in badConfig
	default:
		c.next = f.key
	}
}

// Tick takes a look at the host. Its caller calls it every few seconds, well
// inside readings.max_age_s (Serve).
func (c *Controller) Tick() error {
	c.looking.Lock()
	defer c.looking.Unlock()
	// Without mu: a holder renews and asks while the boxes are listed.
	before, used := stampOf(c.opts.Now()).Time, hostguard.ReadMemory(c.opts.Root)
	usage := c.opts.Usage.Usage()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store.closed() {
		return errClosed
	}
	c.memory.add(before, used)
	look := Look{Before: c.view.At, Usage: usage, Tenants: map[string]Statement{}}
	for _, t := range c.core.Config.Tenants {
		look.Tenants[t.Name] = c.statement[t.Name]
	}
	look.At = c.now() // after the listing and the statements, whose times must not be later
	look.Readings = c.reader.Read(look.At)
	c.memory.add(look.At, look.Readings.Memory)
	look.ListedMemory = c.memory.when(look.Usage.At, look.At, c.core.Config.Boxes.UsageMaxAge)
	state, view := c.core.Step(c.state, look)
	for id, l := range c.state.Leases {
		switch n, ok := state.Leases[id]; {
		case !ok:
			c.opts.Logf("lease %s (%s) lapsed", id, l.Holder)
		case l.WantedBack.IsZero() && !n.WantedBack.IsZero():
			c.opts.Logf("lease %s (%s, %d vCPU, %d MiB) is wanted back: %s", id, l.Holder, l.VCPU, l.MemoryMiB, n.WantedFor)
		}
	}
	c.view, c.since = view, look.Readings.Memory
	return c.keep(state)
}

// memoryLog is the host's memory lately, oldest first.
type memoryLog []memoryAt

type memoryAt struct {
	at   time.Time
	used hostguard.Reading
}

// add keeps a reading that was one.
func (m *memoryLog) add(at time.Time, used hostguard.Reading) {
	if _, err := used.Value(); err == nil {
		*m = append(*m, memoryAt{at, used})
	}
}

// when is the reading taken nearest a listing's start. It forgets the
// readings no listing in use can be near: too old for one of at most old, or
// from before the clock was set back.
func (m *memoryLog) when(listed, now time.Time, old time.Duration) hostguard.Reading {
	*m = slices.DeleteFunc(*m, func(x memoryAt) bool { return !fresh(x.at, now, 2*old) })
	if len(*m) == 0 {
		return hostguard.Reading{}
	}
	return slices.MinFunc(*m, func(a, b memoryAt) int {
		return cmp.Compare(a.at.Sub(listed).Abs(), b.at.Sub(listed).Abs())
	}).used
}

// keep makes s the state and saves it. A state that does not save still
// holds in this process, with no new lease until one does.
func (c *Controller) keep(s State) error {
	c.state = s
	c.unsaved = c.store.Save(s)
	return c.unsaved
}

var stopping = Answer{Status: http.StatusServiceUnavailable, Reason: "this host's admission controller is stopping"}

// Grant answers POST /leases.
func (c *Controller) Grant(req admissionapi.LeaseRequest) (a Answer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store.closed() {
		return stopping
	}
	now, core := c.now(), c.core
	defer func() {
		if !admissionapi.Granted(a.Status) {
			c.refusal = &Refusal{At: now, Holder: req.Holder, Amount: Amount{req.MemoryMiB, req.VCPU}, Status: a.Status, Reason: a.Reason, RetryS: a.RetryS}
		}
	}()
	switch {
	case c.badConfig != nil:
		core.Block = "this host's admission config does not load; it takes no new boxes until that is fixed"
	case c.unsaved != nil:
		core.Block = "this host cannot save its leases"
	}
	view := c.view
	view.Since, view.SinceMemory = c.statement, c.since
	var state State
	state, a = core.Grant(c.state, view, now, newID(), req)
	if !admissionapi.Granted(a.Status) {
		c.opts.Logf("refused %q %d vCPU %d MiB: %d %s", req.Holder, req.VCPU, req.MemoryMiB, a.Status, a.Reason)
		return a
	}
	before := c.state
	if err := c.keep(state); err != nil && a.Status == http.StatusCreated {
		// Never hand out room the file does not hold.
		c.state = before
		a = Answer{Status: http.StatusConflict, Reason: "this host cannot save its leases", RetryS: core.retryS(before, now)}
	}
	c.opts.Logf("lease %s for %q, %d vCPU, %d MiB: %d %s", a.Lease, req.Holder, req.VCPU, req.MemoryMiB, a.Status, a.Reason)
	return a
}

// Renew answers POST /leases/{id}/renew. One that does not save still holds:
// refusing it would end a healthy box.
func (c *Controller) Renew(id string, req admissionapi.RenewRequest) Answer {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store.closed() {
		return stopping
	}
	state, a := c.core.Renew(c.state, c.now(), id, req.TTLS)
	_ = c.keep(state)
	return a
}

// Release answers DELETE /leases/{id}.
func (c *Controller) Release(id string) Answer {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.store.closed() {
		return stopping
	}
	state, a := c.core.Release(c.state, c.now(), id)
	_ = c.keep(state)
	c.opts.Logf("lease %s given back: %d", id, a.Status)
	return a
}

// State takes a tenant's statement about itself, made now, and answers what
// it plans beside. Its name is one of the config's.
func (c *Controller) State(tenant string, s Statement) BoxesRoom {
	c.mu.Lock()
	defer c.mu.Unlock()
	s.At = c.now()
	if s.Pause != "" {
		s.PausedSince = s.At
		if was := c.statement[tenant]; was.Pause != "" {
			s.PausedSince = was.PausedSince
		}
	}
	c.statement[tenant], c.since = s, hostguard.ReadMemory(c.opts.Root)
	return c.boxesRoom()
}

func (c *Controller) boxesRoom() BoxesRoom {
	b := c.core.books(c.state, c.view)
	return BoxesRoom{Held: b.held, Reserve: b.reserve, GrowMiB: b.growMiB, ListedAt: c.view.Usage.At}
}

// BoxesRoom is what the boxes take of the host, for a tenant to leave free:
// the larger of Held and Reserve in each part.
type BoxesRoom struct {
	Held    Amount `json:"held"`    // all leases, and all boxes without one
	Reserve Amount `json:"reserve"` // kept for them, used or not
	// GrowMiB is the real memory they may take beyond what they had when
	// they were listed. What of the reserve is not held comes on top.
	GrowMiB int `json:"grow_mib"`
	// ListedAt is when the boxes were listed; left out before the first
	// listing, when only the leases are in Held.
	ListedAt time.Time `json:"listed_at,omitzero"`
}

func newID() string {
	var b [8]byte
	rand.Read(b[:]) // never fails
	return hex.EncodeToString(b[:])
}
