package hostguard

import (
	"errors"
	"fmt"
	"io/fs"
	"strconv"
	"strings"
	"time"
)

// Where the kernel says it, under the host's root.
const (
	meminfoFile  = "proc/meminfo"
	statFile     = "proc/stat"
	pressureFile = "proc/pressure/cpu"
	netDevFile   = "proc/net/dev"
)

// minSpan is the shortest time a rate is taken over: under a second a few
// ticks or packets read as a flood.
const minSpan = time.Second

// Reader reads the host for one config. It keeps the counter samples its
// rates need, so one Reader serves one host for as long as it is watched,
// from one goroutine at a time.
type Reader struct {
	root fs.FS
	cfg  Config
	cpu  window[cpuTimes]
	net  window[uint64]
}

// NewReader reads the host whose root directory is root: os.DirFS("/") for
// this one. The network guard's interface must be in this process's network
// namespace, the only one /proc/net/dev shows.
func NewReader(c Config, root fs.FS) (*Reader, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if c.Net != nil {
		n := *c.Net
		c.Net = &n
	}
	return &Reader{root: root, cfg: c}, nil
}

// Read looks at the host now, reading only what the configured guards need.
// What cannot be read fails alone.
func (r *Reader) Read(now time.Time) Readings {
	var out Readings
	if r.cfg.Memory != nil {
		out.Memory = ReadMemory(r.root)
	}
	if r.cfg.CPUPressure != nil {
		out.CPUPressure = readFile(r.root, pressureFile, someAvg60)
	}
	if r.cfg.usesCPU() {
		out.CPU, out.IOWait = r.readCPU(now)
	}
	if r.cfg.Net != nil {
		out.Net = r.readNet(now)
	}
	return out
}

// ReadMemory is Readings.Memory alone, of the host whose root directory is
// root. It needs no earlier sample, so it may be taken at any time.
func ReadMemory(root fs.FS) Reading { return readFile(root, meminfoFile, memoryUsed) }

// ReadSize is the host's memory in MiB and its processors that are on,
// whatever share of either this process may use.
func ReadSize(root fs.FS) (memoryMiB, vcpu int, err error) {
	mem, err := fs.ReadFile(root, meminfoFile)
	if err != nil {
		return 0, 0, err
	}
	kb, err := meminfoKB(string(mem))
	if err != nil {
		return 0, 0, fmt.Errorf("%s: %w", meminfoFile, err)
	}
	stat, err := fs.ReadFile(root, statFile)
	if err != nil {
		return 0, 0, err
	}
	for line := range strings.Lines(string(stat)) {
		if n, ok := strings.CutPrefix(line, "cpu"); ok && n != "" && n[0] >= '0' && n[0] <= '9' {
			vcpu++
		}
	}
	memoryMiB = int(kb["MemTotal"] >> 10)
	if memoryMiB == 0 || vcpu == 0 {
		return 0, 0, fmt.Errorf("%s and %s show %d MiB and %d processors", meminfoFile, statFile, memoryMiB, vcpu)
	}
	return memoryMiB, vcpu, nil
}

func readFile(root fs.FS, name string, parse func(string) (float64, error)) Reading {
	b, err := fs.ReadFile(root, name)
	if err != nil {
		return Failed(err)
	}
	v, err := parse(string(b))
	if err != nil {
		return Failed(fmt.Errorf("%s: %w", name, err))
	}
	return Measured(v)
}

// meminfoKB is MemTotal and MemAvailable, in kB.
func meminfoKB(meminfo string) (map[string]uint64, error) {
	kb := map[string]uint64{}
	for line := range strings.Lines(meminfo) {
		key, rest, _ := strings.Cut(line, ":")
		if key != "MemTotal" && key != "MemAvailable" {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			return nil, fmt.Errorf("%s has no value", key)
		}
		n, err := strconv.ParseUint(f[0], 10, 64)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
		kb[key] = n
	}
	return kb, nil
}

// memoryUsed is 100 * (MemTotal - MemAvailable) / MemTotal.
func memoryUsed(meminfo string) (float64, error) {
	kb, err := meminfoKB(meminfo)
	if err != nil {
		return 0, err
	}
	total, avail := kb["MemTotal"], kb["MemAvailable"]
	if _, ok := kb["MemAvailable"]; !ok || total == 0 || avail > total {
		return 0, fmt.Errorf("no usable MemTotal (%d kB) and MemAvailable (%d kB)", total, avail)
	}
	return 100 * float64(total-avail) / float64(total), nil
}

// someAvg60 is avg60 of a pressure file's "some" line: "some avg10=0.00
// avg60=0.00 avg300=0.00 total=0".
func someAvg60(pressure string) (float64, error) {
	for line := range strings.Lines(pressure) {
		f := strings.Fields(line)
		if len(f) == 0 || f[0] != "some" {
			continue
		}
		for _, kv := range f[1:] {
			if v, ok := strings.CutPrefix(kv, "avg60="); ok {
				return strconv.ParseFloat(v, 64)
			}
		}
	}
	return 0, errors.New(`no "some" line with avg60`)
}

// cpuTimes is the time all processors have spent since boot, in ticks.
type cpuTimes struct{ total, busy, iowait uint64 }

// parseCPU reads /proc/stat's first line: "cpu", then user nice system idle
// iowait irq softirq steal. The guest times after them are already inside
// user and nice.
func parseCPU(stat string) (cpuTimes, error) {
	line, _, _ := strings.Cut(stat, "\n")
	f := strings.Fields(line)
	if len(f) < 9 || f[0] != "cpu" {
		return cpuTimes{}, errors.New("the first line is not the cpu line with 8 times")
	}
	var t cpuTimes
	var idle uint64
	for i, s := range f[1:9] {
		n, err := strconv.ParseUint(s, 10, 64)
		if err != nil {
			return cpuTimes{}, err
		}
		t.total += n
		switch i {
		case 3:
			idle = n
		case 4:
			t.iowait = n
		}
	}
	t.busy = t.total - idle - t.iowait
	return t, nil
}

// readCPU is the busy and the iowait percent of the window.
func (r *Reader) readCPU(now time.Time) (busy, iowait Reading) {
	fail := func(err error) (Reading, Reading) { return Failed(err), Failed(err) }
	b, err := fs.ReadFile(r.root, statFile)
	if err != nil {
		r.cpu.reset()
		return fail(err)
	}
	t, err := parseCPU(string(b))
	if err != nil {
		r.cpu.reset()
		return fail(fmt.Errorf("%s: %w", statFile, err))
	}
	// Busy time and the total only grow while the counters run on.
	if last, ok := r.cpu.last(); ok && (t.total < last.total || t.busy < last.busy) {
		r.cpu.reset()
	}
	first, _, ok := r.cpu.add(now, t, r.cfg.Window)
	total := t.total - first.total
	if !ok || total == 0 {
		return fail(ErrNoRate)
	}
	// iowait and idle can step back a little on a healthy host (proc(5) for
	// iowait), which leaves the other parts more than the total grew by.
	percent := func(now, then uint64) Reading {
		return Measured(min(100, max(0, 100*(float64(now)-float64(then))/float64(total))))
	}
	return percent(t.busy, first.busy), percent(t.iowait, first.iowait)
}

// received is an interface's received bytes in /proc/net/dev.
func received(netDev, iface string) (uint64, error) {
	for line := range strings.Lines(netDev) {
		name, rest, ok := strings.Cut(line, ":")
		if !ok || strings.TrimSpace(name) != iface {
			continue
		}
		f := strings.Fields(rest)
		if len(f) == 0 {
			return 0, fmt.Errorf("interface %s has no counters", iface)
		}
		return strconv.ParseUint(f[0], 10, 64)
	}
	return 0, fmt.Errorf("no interface %s", iface)
}

// readNet is the interface's receive rate over the window. An interface
// that went away, or whose counter went back, starts its samples again.
func (r *Reader) readNet(now time.Time) Reading {
	b, err := fs.ReadFile(r.root, netDevFile)
	if err != nil {
		r.net.reset()
		return Failed(err)
	}
	rx, err := received(string(b), r.cfg.Net.Interface)
	if err != nil {
		r.net.reset()
		return Failed(fmt.Errorf("%s: %w", netDevFile, err))
	}
	if last, ok := r.net.last(); ok && rx < last {
		r.net.reset()
	}
	first, span, ok := r.net.add(now, rx, r.cfg.Window)
	if !ok {
		return Failed(ErrNoRate)
	}
	return Measured(float64(rx-first) * 8 / span.Seconds() / 1e6)
}

// window is a counter's recent samples, oldest first.
type window[T any] struct{ samples []sample[T] }

type sample[T any] struct {
	at time.Time
	v  T
}

func (w *window[T]) reset() { w.samples = nil }

func (w *window[T]) last() (T, bool) {
	if len(w.samples) == 0 {
		var none T
		return none, false
	}
	return w.samples[len(w.samples)-1].v, true
}

// add appends a sample and answers the one to measure from: the newest that
// is at least length old, else the oldest there is. ok is false while that
// one is under minSpan old. A sample at the last one's time replaces it, and a
// clock that went back starts over.
func (w *window[T]) add(now time.Time, v T, length time.Duration) (first T, span time.Duration, ok bool) {
	if n := len(w.samples); n > 0 {
		switch last := w.samples[n-1].at; {
		case now.Before(last):
			w.reset()
		case now.Equal(last):
			w.samples = w.samples[:n-1]
		}
	}
	w.samples = append(w.samples, sample[T]{now, v})
	for len(w.samples) > 1 && now.Sub(w.samples[1].at) >= length {
		w.samples = w.samples[1:]
	}
	first, span = w.samples[0].v, now.Sub(w.samples[0].at)
	return first, span, span >= minSpan
}
