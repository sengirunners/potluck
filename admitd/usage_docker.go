package admitd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sengirunners/potluck/vmhost"
)

// DockerOptions is what a DockerUsage reads.
type DockerOptions struct {
	Engine  *http.Client                     // the engine's API at http://docker/, as vmhost.DockerClient's
	Cgroups fs.FS                            // the host's cgroup root: os.DirFS("/sys/fs/cgroup")
	Wait    time.Duration                    // the longest one Usage call may take
	Now     func() time.Time                 // nil: time.Now. The controller's clock
	Logf    func(format string, args ...any) // nil: no log
}

// DockerUsage is the UsageSource for boxes that are containers of a Docker
// engine: every container vmhost.BoxContainer knows that is not exited or
// dead, with or without a lease. A box and its lease share the run id, which
// the container carries in its name.
//
// A box's limits are its container's HostConfig (Memory; NanoCpus, or
// CpuQuota over CpuPeriod), and its host budget where vmhost gave it a cgroup
// parent of its own. Its real memory is its cgroup's, less the page cache on
// the kernel's file lists, which MemAvailable counts as free:
//
//   - cgroup v2: memory.current less active_file and inactive_file of
//     memory.stat, in its own parent, system.slice/docker-<id>.scope or
//     docker/<id>;
//   - cgroup v1: memory.usage_in_bytes less total_active_file and
//     total_inactive_file of memory.stat, in memory/docker/<id> or
//     memory/system.slice/docker-<id>.scope;
//   - with neither there: the same fields of the engine's one-shot stats
//     (memory_stats.usage and memory_stats.stats).
//
// Only the engine's list itself can fail a listing. A box whose own reads
// fail or hang is listed with what is not known left unknown, and one that is
// gone by the time it is read is left out.
type DockerUsage struct {
	opts DockerOptions

	mu      sync.Mutex
	last    Usage
	running chan dockerListing // nil when no listing is under way
	failed  string             // why the last one failed, logged once
	// sizes is what each container was made with, by id, once it is whole: it never changes.
	// Only the listing under way touches it.
	sizes map[string]dockerSize
}

type dockerListing struct {
	usage Usage
	err   error
}

// dockerSize is a container's limits, and its own cgroup parent's directory
// when it has one.
type dockerSize struct {
	limits Amount
	parent string
	// whole is that every part was there to read. Another is read again at
	// the next listing: a parent's budget may be written after the container
	// is made.
	whole bool
}

// NewDockerUsage needs a Wait well inside the controller's
// readings.max_age_s: no look is taken while a listing is under way.
func NewDockerUsage(o DockerOptions) (*DockerUsage, error) {
	if o.Engine == nil || o.Cgroups == nil || o.Wait <= 0 {
		return nil, errors.New("a Docker usage source needs an engine, the cgroup root and a wait over 0")
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Logf == nil {
		o.Logf = func(string, ...any) {}
	}
	return &DockerUsage{opts: o}, nil
}

// Usage lists the boxes now, or answers the last whole listing when that
// fails or is not done in time.
func (d *DockerUsage) Usage() Usage {
	d.mu.Lock()
	defer d.mu.Unlock()
	late := time.NewTimer(d.opts.Wait)
	defer late.Stop()
	if d.running != nil { // the last one outlived its Wait: never start a second beside it
		select {
		case l := <-d.running:
			d.take(l)
		default:
			return d.last
		}
	}
	d.running = make(chan dockerListing, 1)
	go func(done chan<- dockerListing) {
		// Reads that hang end a little before Wait, so that the boxes that
		// did answer are not lost with them.
		ctx, cancel := context.WithTimeout(context.Background(), d.opts.Wait*8/10)
		defer cancel()
		u, err := d.list(ctx)
		done <- dockerListing{u, err}
	}(d.running)
	select {
	case l := <-d.running:
		d.take(l)
	case <-late.C:
		d.fail(fmt.Errorf("no answer in %v", d.opts.Wait))
	}
	return d.last
}

// take ends the listing under way.
func (d *DockerUsage) take(l dockerListing) {
	d.running = nil
	if l.err != nil {
		d.fail(l.err)
		return
	}
	if d.failed != "" {
		d.opts.Logf("the boxes are listed again")
	}
	d.last, d.failed = l.usage, ""
}

func (d *DockerUsage) fail(err error) {
	if why := err.Error(); why != d.failed {
		d.failed = why
		d.opts.Logf("the boxes cannot be listed: %v", err)
	}
}

// dockerReads is how many boxes are read at once.
const dockerReads = 4

func (d *DockerUsage) list(ctx context.Context) (Usage, error) {
	u := Usage{At: stampOf(d.opts.Now()).Time}
	var cs []struct {
		ID, State string
		Names     []string
		Labels    map[string]string
	}
	if err := d.get(ctx, "/containers/json?all=1", &cs); err != nil {
		return Usage{}, err
	}
	if cs == nil {
		return Usage{}, errors.New("the engine's container list is no list")
	}
	type read struct {
		box  Box
		size dockerSize
		gone bool
	}
	reads := map[string]*read{}
	var wg sync.WaitGroup
	slots := make(chan struct{}, dockerReads)
	for _, c := range cs {
		if c.ID == "" {
			return Usage{}, errors.New("the engine's container list has an entry without an id")
		}
		run, box := "", false
		for _, name := range append(c.Names, "") { // "": one without a name has its labels still
			if r, ok := vmhost.BoxContainer(strings.TrimPrefix(name, "/"), c.Labels); ok && run == "" {
				run, box = r, true
			}
		}
		if !box || c.State == "exited" || c.State == "dead" || reads[c.ID] != nil {
			continue
		}
		r := &read{box: Box{Run: run}}
		reads[c.ID] = r
		wg.Go(func() {
			slots <- struct{}{}
			defer func() { <-slots }()
			// One box that hangs leaves time for the others.
			ctx, cancel := context.WithTimeout(ctx, d.opts.Wait/4)
			defer cancel()
			r.gone = !d.read(ctx, c.ID, c.State == "created", &r.box, &r.size)
		})
	}
	wg.Wait()
	d.sizes = map[string]dockerSize{}
	for id, r := range reads {
		if r.gone {
			continue
		}
		u.Boxes = append(u.Boxes, r.box)
		if r.size.whole {
			d.sizes[id] = r.size
		}
	}
	return u, nil
}

// read fills in one box, false when its container is gone.
func (d *DockerUsage) read(ctx context.Context, id string, created bool, b *Box, size *dockerSize) bool {
	known, ok := d.sizes[id]
	var err error
	if !ok {
		known, err = d.size(ctx, id)
	}
	if errors.Is(err, errGone) {
		return false
	}
	*size, b.Limits = known, known.limits
	if created { // nothing runs in it yet
		return true
	}
	used, usedErr := d.cgroupUsed(id, known.parent)
	if usedErr != nil && err == nil && known.parent == "" { // the stats of one with its own parent are its guest's
		used, usedErr = d.statsUsed(ctx, id)
	}
	b.UsedMiB, b.UsedUnknown = int(used>>20), usedErr != nil
	return !errors.Is(usedErr, errGone)
}

var errGone = errors.New("the engine answers 404: no such container")

// get reads one answer of the engine into out.
func (d *DockerUsage) get(ctx context.Context, path string, out any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://docker"+path, nil)
	if err != nil {
		return err
	}
	resp, err := d.opts.Engine.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusNotFound:
		return errGone
	default:
		return fmt.Errorf("GET %s: %s", path, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	if err := json.Unmarshal(b, out); err != nil {
		return fmt.Errorf("GET %s: %w", path, err)
	}
	return nil
}

func containerPath(id, what string) string { return "/containers/" + url.PathEscape(id) + "/" + what }

// size is what the container was made with. A part of its limits is 0 when
// it has none.
func (d *DockerUsage) size(ctx context.Context, id string) (dockerSize, error) {
	var c struct {
		HostConfig *struct {
			Memory, NanoCpus, CpuQuota, CpuPeriod int64
			CgroupParent                          string
		}
	}
	if err := d.get(ctx, containerPath(id, "json"), &c); err != nil {
		return dockerSize{}, err
	}
	h := c.HostConfig
	if h == nil {
		return dockerSize{}, errors.New("a container without a HostConfig")
	}
	s := dockerSize{limits: Amount{MemoryMiB: upTo(h.Memory, 1<<20), VCPU: upTo(h.NanoCpus, 1e9)}}
	if s.limits.VCPU == 0 {
		if h.CpuPeriod <= 0 {
			h.CpuPeriod = 100_000 // the kernel's
		}
		s.limits.VCPU = upTo(h.CpuQuota, h.CpuPeriod)
	}
	budget := s.limits
	if dir, ok := vmhost.OwnedHostParent(h.CgroupParent); ok {
		s.parent, budget = dir, d.budget(dir)
		s.limits = s.limits.atLeast(budget)
	}
	s.whole = budget.MemoryMiB > 0 && budget.VCPU > 0
	return s, nil
}

// upTo is n in whole units, a part of one as one; 0 for no n.
func upTo(n, unit int64) int {
	if n <= 0 {
		return 0
	}
	return int((n-1)/unit) + 1
}

// budget is a cgroup's own limits (v2), 0 where it has none to read.
func (d *DockerUsage) budget(dir string) (a Amount) {
	number := func(s string) int64 { // "max" is none
		n, _ := strconv.ParseInt(s, 10, 64)
		return n
	}
	if b, err := fs.ReadFile(d.opts.Cgroups, path.Join(dir, "memory.max")); err == nil {
		a.MemoryMiB = upTo(number(strings.TrimSpace(string(b))), 1<<20)
	}
	if b, err := fs.ReadFile(d.opts.Cgroups, path.Join(dir, "cpu.max")); err == nil {
		if quota, period, ok := strings.Cut(strings.TrimSpace(string(b)), " "); ok && number(period) > 0 {
			a.VCPU = upTo(number(quota), number(period))
		}
	}
	return a
}

// cgroupUsed is a container's memory in bytes by the host's own files.
func (d *DockerUsage) cgroupUsed(id, parent string) (uint64, error) {
	if parent != "" {
		return d.cgroupMemory(parent, "memory.current", "")
	}
	for _, at := range []struct{ dir, current, prefix string }{
		{"system.slice/docker-" + id + ".scope", "memory.current", ""},
		{"docker/" + id, "memory.current", ""},
		{"memory/docker/" + id, "memory.usage_in_bytes", "total_"},
		{"memory/system.slice/docker-" + id + ".scope", "memory.usage_in_bytes", "total_"},
	} {
		if used, err := d.cgroupMemory(at.dir, at.current, at.prefix); err == nil {
			return used, nil
		}
	}
	return 0, errors.New("no cgroup of it can be read")
}

func (d *DockerUsage) cgroupMemory(dir, current, prefix string) (uint64, error) {
	b, err := fs.ReadFile(d.opts.Cgroups, path.Join(dir, current))
	if err != nil {
		return 0, err
	}
	used, err := strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0, err
	}
	if b, err = fs.ReadFile(d.opts.Cgroups, path.Join(dir, "memory.stat")); err != nil {
		return 0, err
	}
	stat := map[string]uint64{}
	for line := range strings.Lines(string(b)) {
		k, v, _ := strings.Cut(strings.TrimSpace(line), " ")
		if n, err := strconv.ParseUint(v, 10, 64); err == nil {
			stat[k] = n
		}
	}
	return lessCache(used, stat, prefix)
}

// lessCache takes the page cache off. Without both of its numbers nobody
// knows how much of used is real.
func lessCache(used uint64, stat map[string]uint64, prefix string) (uint64, error) {
	active, a := stat[prefix+"active_file"]
	inactive, b := stat[prefix+"inactive_file"]
	if !a || !b {
		return 0, errors.New("no page cache numbers")
	}
	return used - min(used, active+inactive), nil
}

// statsUsed is a container's memory in bytes by the engine's own reading,
// for a host whose cgroups are laid out in another way.
func (d *DockerUsage) statsUsed(ctx context.Context, id string) (uint64, error) {
	var s struct {
		Memory struct {
			Usage *uint64
			Stats map[string]uint64
		} `json:"memory_stats"`
	}
	if err := d.get(ctx, containerPath(id, "stats?stream=false&one-shot=true"), &s); err != nil {
		return 0, err
	}
	if s.Memory.Usage == nil {
		return 0, errors.New("stats without memory")
	}
	// cgroup v1 has both; usage goes with the totals.
	if used, err := lessCache(*s.Memory.Usage, s.Memory.Stats, "total_"); err == nil {
		return used, nil
	}
	return lessCache(*s.Memory.Usage, s.Memory.Stats, "")
}
