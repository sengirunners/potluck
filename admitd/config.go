package admitd

import (
	"errors"
	"fmt"
	"math"
	"net/netip"
	"path/filepath"
	"slices"
	"time"

	"github.com/sengirunners/potluck/hostguard"
	"github.com/sengirunners/potluck/kit/project"
)

// Config is a controller's whole policy. ParseConfig makes it.
type Config struct {
	Listen         Listen
	LeaseFile      string        // see Store
	ListWait       time.Duration // the longest one listing of the Docker containers may take
	LookEvery      time.Duration // from the end of one look at the host to the start of the next
	ReadingsMaxAge time.Duration // no grant on a look at the host older than this
	Guards         hostguard.Config
	Tenants        []Tenant
	Boxes          Boxes
	Reclaim        *Reclaim // nil: a closed guard refuses leases but takes none back
	Pacing         *Pacing  // nil: grants do not wait for the uplink
}

// Listen is where the controller is served (Handler).
type Listen struct {
	Addr string // an IP address and a port
	// TokenFile holds the lease calls' bearer token (admissionapi.ReadToken);
	// "", only on a loopback address, lets every program of this host in.
	TokenFile string
}

// Tenant is other work on the host that comes before the boxes.
type Tenant struct {
	Name      string        // shown to holders in refusals
	TokenFile string        // the bearer token its statements carry
	MaxAge    time.Duration // no grant on a statement older than this
}

// Boxes is what the boxes may have.
type Boxes struct {
	// The most the boxes may hold, in percent of the host.
	ShareMemPct, ShareVCPUPct int
	// Reserve is the part of the share the other tenants do not plan on:
	// boxes get it while a tenant needs room, as long as the host's real
	// memory holds it. More than the share counts as the share.
	Reserve Amount
	// GapMiB is the memory a grant past the reserve leaves beyond what the
	// tenants need. With none, a grant that just fits is wanted back at the
	// next small change of the host's memory, and granted again at the one
	// after.
	GapMiB int
	// Protected is how many of the oldest leases are kept when leases are
	// wanted back for a tenant or by the guards in SparedBy.
	Protected   int
	SparedBy    []hostguard.Name
	UsageMaxAge time.Duration // no grant on a listing of the boxes older than this
	TTLMax      time.Duration
	Retry       time.Duration // when a refused holder may ask again, at the soonest
}

// share is the most the boxes may hold on a host of this size.
func (b Boxes) share(host Amount) Amount {
	return Amount{host.MemoryMiB * b.ShareMemPct / 100, host.VCPU * b.ShareVCPUPct / 100}
}

// Reclaim is how closed guards take leases back.
type Reclaim struct {
	Every time.Duration // one lease at most in this time
	// Cooldown is how long every guard must stay open after that before the
	// next grant (Core.oneBoxInHold has the exception). 0: no wait.
	Cooldown time.Duration
}

// Pacing holds a grant back until the uplink has room for one more box's
// downloads. A new box is not in the net guard's average yet, so without it
// a backlog is granted at once, closes the guard, and is taken back.
type Pacing struct {
	AdmitPct   float64       // the part of the net guard's close limit grants may plan on
	PerBoxMbit float64       // what one new box adds
	Ramp       time.Duration // how long a box counts as new
	// HoldBoxMbit lets one box at a time start during the cooldown when the
	// uplink has room for this much. 0: none.
	HoldBoxMbit float64
}

// ParseConfig reads a config. A key it does not know, a required key left
// out and a value that cannot work are all errors. What is marked optional is
// off when left out.
//
//	[listen]
//	addr = "127.0.0.1:9000"
//	token_file = "/etc/admission/lease-token"  # optional on a loopback address
//
//	[leases]
//	file = "/var/lib/admission/leases.json"    # its directory exists
//
//	[docker]                     # the boxes are containers of this host's Docker engine
//	list_wait_s = 3
//
//	[readings]
//	look_every_s = 3             # with list_wait_s, under both max_age_s and usage_max_age_s
//	max_age_s = 10
//	window_s = 20                # with the cpu, iowait or net guard: what their rates are averaged over
//
//	[[guard]]                    # each optional: mem, cpu, cpu_pressure, iowait, net
//	name = "mem"
//	close = 69.5                 # percent; Mbit/s for net. Readings are not rounded: a limit tuned
//	reopen = 64.5                # against whole-number readings belongs 0.5 lower here
//	[[guard]]
//	name = "cpu_pressure"
//	close = 39.95
//	reopen = 24.95
//	busy_close = 59.5            # optional: pressure counts only on a host this busy (percent)
//	busy_reopen = 49.5
//	[[guard]]
//	name = "net"
//	interface = "eth0"
//	close = 199.5
//	reopen = 149.5
//
//	[[tenant]]                   # optional, any number
//	name = "the CI pool"
//	token_file = "/etc/admission/ci-token"
//	max_age_s = 10
//
//	[boxes]
//	share_mem_pct = 40
//	share_vcpu_pct = 40
//	reserve_mem_mib = 8192       # optional, both or neither; needs the mem guard
//	reserve_vcpu = 4
//	gap_mem_mib = 1024           # with a [[tenant]]: what a grant leaves free beyond the tenants' need. More
//	                             # than the host's memory use moves by itself, or boxes come and go with it,
//	                             # and less than share_mem_pct of the host
//	protected = 1                # optional
//	spared_by = ["net"]          # optional
//	usage_max_age_s = 20
//	ttl_max_s = 1800
//	retry_s = 20
//
//	[reclaim]                    # optional
//	every_s = 10
//	cooldown_s = 300             # optional
//
//	[pacing]                     # optional; needs the net guard
//	admit_pct = 60
//	per_box_mbit = 30
//	ramp_s = 60
//	hold_box_mbit = 90           # optional
func ParseConfig(src string) (Config, error) {
	doc, err := project.DecodeTOML(src)
	if err != nil {
		return Config{}, err
	}
	var c Config
	p := &parser{}
	root := p.table("config", doc)

	if t, ok := p.section(root, "listen", true); ok {
		c.Listen = Listen{Addr: t.str("addr"), TokenFile: t.path("token_file", optional)}
	}
	if t, ok := p.section(root, "leases", true); ok {
		c.LeaseFile = t.path("file", required)
	}
	if t, ok := p.section(root, "docker", true); ok {
		c.ListWait = t.seconds("list_wait_s", required)
	}
	if t, ok := p.section(root, "readings", true); ok {
		c.LookEvery = t.seconds("look_every_s", required)
		c.ReadingsMaxAge = t.seconds("max_age_s", required)
		c.Guards.Window = t.seconds("window_s", optional)
	}
	for i, m := range root.Tables("guard") {
		p.guard(p.table(fmt.Sprintf("[[guard]] #%d", i+1), m), &c.Guards)
	}
	for i, m := range root.Tables("tenant") {
		t := p.table(fmt.Sprintf("[[tenant]] #%d", i+1), m)
		x := Tenant{Name: t.str("name"), TokenFile: t.path("token_file", required), MaxAge: t.seconds("max_age_s", required)}
		if slices.ContainsFunc(c.Tenants, func(o Tenant) bool { return o.Name == x.Name }) {
			t.Fail("tenant %q is named twice", x.Name)
		}
		c.Tenants = append(c.Tenants, x)
	}
	if t, ok := p.section(root, "boxes", true); ok {
		b := &c.Boxes
		b.ShareMemPct = t.count("share_mem_pct", required, 100)
		b.ShareVCPUPct = t.count("share_vcpu_pct", required, 100)
		b.Reserve = Amount{t.count("reserve_mem_mib", optional, maxCount), t.count("reserve_vcpu", optional, maxCount)}
		b.GapMiB = t.count("gap_mem_mib", optional, maxCount)
		b.Protected = t.count("protected", optional, maxCount)
		for _, g := range t.key("spared_by").Strs("spared_by") {
			b.SparedBy = append(b.SparedBy, hostguard.Name(g))
		}
		b.UsageMaxAge = t.seconds("usage_max_age_s", required)
		b.TTLMax = t.seconds("ttl_max_s", required)
		b.Retry = t.seconds("retry_s", required)
	}
	if t, ok := p.section(root, "reclaim", false); ok {
		c.Reclaim = &Reclaim{Every: t.seconds("every_s", required), Cooldown: t.seconds("cooldown_s", optional)}
	}
	if t, ok := p.section(root, "pacing", false); ok {
		c.Pacing = &Pacing{AdmitPct: t.number("admit_pct", required), PerBoxMbit: t.number("per_box_mbit", required),
			Ramp: t.seconds("ramp_s", required), HoldBoxMbit: t.number("hold_box_mbit", optional)}
	}
	return c, errors.Join(p.done(), c.validate())
}

// validate is what one table cannot tell alone.
func (c Config) validate() error {
	var errs []error
	fail := func(format string, a ...any) { errs = append(errs, fmt.Errorf(format, a...)) }
	if err := c.Listen.validate(); err != nil {
		errs = append(errs, err)
	}
	if err := c.Guards.Validate(); err != nil {
		fail("guards: %w", err)
	}
	b := c.Boxes
	// A look waits for its listing, so the next one is this much later.
	if gap := c.LookEvery + c.ListWait; gap > 0 {
		if c.ReadingsMaxAge > 0 && c.ReadingsMaxAge <= gap {
			fail("[readings]: max_age_s must be over look_every_s and list_wait_s together, %v", gap)
		}
		if b.UsageMaxAge > 0 && b.UsageMaxAge <= gap {
			fail("[boxes]: usage_max_age_s must be over look_every_s and list_wait_s together, %v", gap)
		}
	}
	if (b.Reserve.MemoryMiB > 0) != (b.Reserve.VCPU > 0) {
		fail("[boxes]: a reserve needs both reserve_mem_mib and reserve_vcpu")
	}
	if b.Reserve.anyOver() && c.Guards.Memory == nil {
		fail("[boxes]: a reserve needs the mem guard: it is only real while the host's memory holds it")
	}
	if (b.GapMiB > 0) != (len(c.Tenants) > 0) {
		fail("[boxes]: gap_mem_mib is required, over 0, with a [[tenant]], and is for nothing else")
	}
	on := c.guardNames()
	for _, g := range b.SparedBy {
		if !slices.Contains(on, g) {
			fail("[boxes]: spared_by names %q, which is no configured guard", g)
		}
	}
	if c.Pacing != nil {
		if c.Guards.Net == nil {
			fail("[pacing]: needs the net guard")
		}
		if c.Pacing.AdmitPct > 100 {
			fail("[pacing]: admit_pct is over 100")
		}
	}
	return errors.Join(errs...)
}

func (l Listen) validate() error {
	if l.Addr == "" {
		return nil // said already
	}
	at, err := netip.ParseAddrPort(l.Addr)
	switch {
	case err != nil || at.Port() == 0:
		return fmt.Errorf("[listen]: addr %q is not an IP address and a port, such as 127.0.0.1:9000", l.Addr)
	case l.TokenFile == "" && !at.Addr().Unmap().IsLoopback():
		return fmt.Errorf("[listen]: addr %s can be reached from other machines, so token_file is required", l.Addr)
	}
	return nil
}

// needsRestart is why next cannot take c's place in a running controller.
func (c Config) needsRestart(next Config) error {
	for _, x := range []struct {
		key     string
		changed bool
	}{{"listen.addr", c.Listen.Addr != next.Listen.Addr}, {"leases.file", c.LeaseFile != next.LeaseFile},
		{"docker.list_wait_s", c.ListWait != next.ListWait}} {
		if x.changed {
			return fmt.Errorf("%s changed, which takes a restart of the controller", x.key)
		}
	}
	return nil
}

// fitsHost is what validate cannot tell without the host's size.
func (c Config) fitsHost(host Amount) error {
	if gap, share := c.Boxes.GapMiB, c.Boxes.share(host).MemoryMiB; gap > 0 && gap >= share {
		return fmt.Errorf("[boxes]: gap_mem_mib %d is not under the boxes' share of this host's memory, %d MiB", gap, share)
	}
	return nil
}

func (c Config) guardNames() []hostguard.Name {
	var out []hostguard.Name
	for _, g := range []struct {
		name hostguard.Name
		on   bool
	}{{hostguard.Memory, c.Guards.Memory != nil}, {hostguard.CPU, c.Guards.CPU != nil},
		{hostguard.CPUPressure, c.Guards.CPUPressure != nil}, {hostguard.IOWait, c.Guards.IOWait != nil},
		{hostguard.Net, c.Guards.Net != nil}} {
		if g.on {
			out = append(out, g.name)
		}
	}
	return out
}

const (
	required = true
	optional = false
	maxCount = math.MaxInt32
)

// parser collects the first error of every key and of every table.
type parser struct{ readers []*project.TOMLReader }

func (p *parser) reader(where string, m map[string]any) *project.TOMLReader {
	r := project.NewTOMLReader(where, m)
	p.readers = append(p.readers, r)
	return r
}

type table struct {
	*project.TOMLReader // its unknown keys, and what is wrong with it as a whole
	p                   *parser
	where               string
	m                   map[string]any
}

func (p *parser) table(where string, m map[string]any) table {
	return table{p.reader(where, m), p, where, m}
}

// key is a reader of one key alone, so that its error hides no other's.
func (t table) key(k string) *project.TOMLReader {
	t.Mark(k)
	m := map[string]any{}
	if v, there := t.m[k]; there {
		m[k] = v
	}
	r := t.p.reader(t.where, m)
	r.Mark(k)
	return r
}

// section is the root table [name], false when it is not there.
func (p *parser) section(root table, name string, must bool) (table, bool) {
	r := root.key(name)
	v, there := root.m[name]
	m, ok := v.(map[string]any)
	switch {
	case there && !ok:
		r.Fail("%s must be one [%s] table", name, name)
	case !there && must:
		r.Fail("[%s] is required", name)
	}
	if !ok {
		return table{}, false
	}
	return p.table("["+name+"]", m), true
}

func (p *parser) done() error {
	var errs []error
	for _, r := range p.readers {
		errs = append(errs, r.Done())
	}
	return errors.Join(errs...)
}

// guard reads one [[guard]] into c.
func (p *parser) guard(t table, c *hostguard.Config) {
	name := hostguard.Name(t.str("name"))
	limit := &hostguard.Limit{Close: t.number("close", required), Reopen: t.number("reopen", required)}
	set := func(at **hostguard.Limit) {
		if *at != nil {
			t.Fail("guard %q is set twice", name)
		}
		*at = limit
	}
	switch name {
	case hostguard.Memory:
		set(&c.Memory)
	case hostguard.CPU:
		set(&c.CPU)
	case hostguard.IOWait:
		set(&c.IOWait)
	case hostguard.CPUPressure:
		set(&c.CPUPressure)
		_, a := t.m["busy_close"]
		_, b := t.m["busy_reopen"]
		if a || b {
			c.CPUPressureBusy = &hostguard.Limit{Close: t.number("busy_close", required), Reopen: t.number("busy_reopen", required)}
		}
	case hostguard.Net:
		if c.Net != nil {
			t.Fail("guard %q is set twice", name)
		}
		c.Net = &hostguard.NetLimit{Interface: t.str("interface"), Limit: *limit}
	default:
		t.Fail("%q is no guard", name)
	}
}

// str is a required string.
func (t table) str(k string) string {
	r := t.key(k)
	s := r.Str(k)
	if s == "" {
		r.Fail("%s is required", k)
	}
	return s
}

// path is an absolute path, "" when an optional one is left out.
func (t table) path(k string, must bool) string {
	r := t.key(k)
	s := r.Str(k)
	switch _, there := t.m[k]; {
	case must && s == "":
		r.Fail("%s is required", k)
	case there && !filepath.IsAbs(s):
		r.Fail("%s must be an absolute path", k)
	}
	return s
}

// number is a value over 0; an optional one may be left out or 0.
func (t table) number(k string, must bool) float64 {
	r := t.key(k)
	v := r.Float(k)
	t.check(r, k, v, must)
	return v
}

// count is a whole number up to most.
func (t table) count(k string, must bool, most int64) int {
	r := t.key(k)
	n := r.Int(k)
	t.check(r, k, float64(n), must)
	if n > most {
		r.Fail("%s is over %d", k, most)
		return 0
	}
	return int(n)
}

func (t table) seconds(k string, must bool) time.Duration {
	return time.Duration(t.count(k, must, maxCount)) * time.Second
}

func (t table) check(r *project.TOMLReader, k string, v float64, must bool) {
	_, there := t.m[k]
	switch {
	case must && !there:
		r.Fail("%s is required", k)
	case v < 0 || must && v == 0:
		r.Fail("%s must be over 0", k)
	}
}
