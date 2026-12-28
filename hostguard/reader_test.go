package hostguard

import (
	"errors"
	"fmt"
	"math"
	"testing"
	"testing/fstest"
	"time"
)

const (
	meminfo = `MemTotal:       10000000 kB
MemFree:          100000 kB
MemAvailable:    3750000 kB
Buffers:          200000 kB
SwapTotal:       2000000 kB
`
	pressure = `some avg10=1.50 avg60=12.34 avg300=7.00 total=987654
full avg10=0.10 avg60=0.20 avg300=0.30 total=1234
`
	// user nice system idle iowait irq softirq steal guest guest_nice, then
	// each processor's own line.
	stat1 = `cpu  1000 100 500 8000 300 40 50 10 700 60
cpu0 1000 100 500 8000 300 40 50 10 700 60
intr 5
`
	stat2 = `cpu  1600 150 700 8900 500 60 70 20 1200 90
cpu0 1600 150 700 8900 500 60 70 20 1200 90
intr 9
`
	netDev1 = `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 999999999    100    0    0    0     0          0         0 999999999    100    0    0    0     0       0          0
 net01: 555555555    100    0    0    0     0          0         0        5      1    0    0    0     0       0          0
  net0: 10000000    100    0    0    0     0          0         0 77777777    100    0    0    0     0       0          0
`
	netDev2 = `Inter-|   Receive                                                |  Transmit
 face |bytes    packets errs drop fifo frame compressed multicast|bytes    packets errs drop fifo colls carrier compressed
    lo: 1999999999   100    0    0    0     0          0         0 999999999    100    0    0    0     0       0          0
  net0:35000000    200    0    0    0     0          0         0 99999999    100    0    0    0     0       0          0
`
)

type files map[string]string

func (f files) root() fstest.MapFS {
	m := fstest.MapFS{}
	for name, s := range f {
		m[name] = &fstest.MapFile{Data: []byte(s)}
	}
	return m
}

var t0 = time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)

func at(s float64) time.Time { return t0.Add(time.Duration(s * float64(time.Second))) }

func allGuards(window time.Duration) Config {
	l := &Limit{Close: 60, Reopen: 40}
	return Config{Memory: l, CPU: l, CPUPressure: l, IOWait: l, Net: &NetLimit{"net0", *l}, Window: window}
}

// host is a Reader over files a test may change between looks.
type host struct {
	*Reader
	fs fstest.MapFS
}

func newHost(t *testing.T, c Config, f files) host {
	t.Helper()
	root := f.root()
	r, err := NewReader(c, root)
	if err != nil {
		t.Fatal(err)
	}
	return host{r, root}
}

func (h host) set(name, s string) { h.fs[name] = &fstest.MapFile{Data: []byte(s)} }

func wantValue(t *testing.T, what string, r Reading, want float64) {
	t.Helper()
	if v, err := r.Value(); err != nil || math.Abs(v-want) > 1e-9 {
		t.Errorf("%s = %v %v, want %v", what, v, err, want)
	}
}

func wantNoRate(t *testing.T, what string, r Reading) {
	t.Helper()
	if v, err := r.Value(); !errors.Is(err, ErrNoRate) {
		t.Errorf("%s = %v %v, want no rate yet", what, v, err)
	}
}

func wantFailed(t *testing.T, what string, r Reading) {
	t.Helper()
	if v, err := r.Value(); err == nil || errors.Is(err, ErrNoRate) {
		t.Errorf("%s = %v %v, want a failed reading", what, v, err)
	}
}

// TestFormulas checks each reading against its formula, worked out here from
// the fixtures' own numbers:
//
//	memory   = 100 * (MemTotal - MemAvailable) / MemTotal
//	total    = user + nice + system + idle + iowait + irq + softirq + steal
//	           (guest time is already inside user and nice)
//	cpu      = 100 * d(total - idle - iowait) / d(total)
//	iowait   = 100 * d(iowait) / d(total)
//	pressure = avg60 of the "some" line
//	net      = d(received bytes) * 8 / seconds / 1e6
//
// d is the change over the window.
func TestFormulas(t *testing.T) {
	h := newHost(t, allGuards(30*time.Second), files{meminfoFile: meminfo, pressureFile: pressure, statFile: stat1, netDevFile: netDev1})
	first := h.Read(at(0))
	h.set(statFile, stat2)
	h.set(netDevFile, netDev2)
	got := h.Read(at(10))

	wantValue(t, "memory, first look", first.Memory, 62.5)
	wantValue(t, "pressure, first look", first.CPUPressure, 12.34)
	wantNoRate(t, "cpu, first look", first.CPU)
	wantNoRate(t, "iowait, first look", first.IOWait)
	wantNoRate(t, "net, first look", first.Net)

	total1 := 1000 + 100 + 500 + 8000 + 300 + 40 + 50 + 10.0
	total2 := 1600 + 150 + 700 + 8900 + 500 + 60 + 70 + 20.0
	busy1, busy2 := total1-8000-300, total2-8900-500
	wantValue(t, "memory", got.Memory, 100*(10000000-3750000.0)/10000000)
	wantValue(t, "pressure", got.CPUPressure, 12.34)
	wantValue(t, "cpu", got.CPU, 100*(busy2-busy1)/(total2-total1)) // 45
	wantValue(t, "iowait", got.IOWait, 100*(500-300)/(total2-total1))
	wantValue(t, "net", got.Net, (35000000-10000000)*8/10.0/1e6) // 20
	wantValue(t, "cpu by hand", got.CPU, 45)
	wantValue(t, "iowait by hand", got.IOWait, 10)
	wantValue(t, "net by hand", got.Net, 20)
}

func cpuLine(busy, idle, iowait int) string {
	return fmt.Sprintf("cpu  %d 0 0 %d %d 0 0 0 0 0\n", busy, idle, iowait)
}

func netLine(rx int) string {
	return fmt.Sprintf("h1\nh2\n  net0: %d 0 0 0 0 0 0 0 0 0 0 0 0 0 0 0\n", rx)
}

func netConfig(window time.Duration) Config {
	return Config{Net: &NetLimit{"net0", Limit{Close: 60, Reopen: 40}}, Window: window}
}

func cpuConfig() Config {
	l := &Limit{Close: 60, Reopen: 40}
	return Config{CPU: l, IOWait: l, Window: 30 * time.Second}
}

// The rate is measured from the newest sample at least a window old, else
// from the oldest there is.
func TestWindow(t *testing.T) {
	const mbit = 1e6 / 8
	h := newHost(t, netConfig(10*time.Second), files{})
	for _, l := range []struct {
		at   float64
		rx   int
		want float64 // Mbit/s; -1: no rate
	}{
		{0, 0, -1},
		{0.5, 100 * mbit, -1},   // under a second
		{4, 100 * mbit, 25},     // from 0
		{8, 100 * mbit, 12.5},   // from 0
		{10.5, 100 * mbit, 0},   // 0.5 is now a window old
		{14, 135 * mbit, 3.5},   // from 4
		{100, 135 * mbit, 0},    // from 14, the newest a window old
		{105, 226 * mbit, 1},    // still from 14: 100 is not a window old
		{110, 1135 * mbit, 100}, // from 100
	} {
		h.set(netDevFile, netLine(l.rx))
		r := h.Read(at(l.at)).Net
		if l.want < 0 {
			wantNoRate(t, fmt.Sprintf("at %v s", l.at), r)
			continue
		}
		wantValue(t, fmt.Sprintf("at %v s", l.at), r, l.want)
	}
}

func TestNetCounterStartsAgain(t *testing.T) {
	h := newHost(t, netConfig(30*time.Second), files{netDevFile: netLine(50_000_000)})
	h.Read(at(0))
	h.set(netDevFile, netLine(60_000_000))
	wantValue(t, "before", h.Read(at(10)).Net, 8)
	h.set(netDevFile, netLine(55_000_000)) // over the first sample, under the last
	wantNoRate(t, "the counter went back", h.Read(at(20)).Net)
	h.set(netDevFile, netLine(65_000_000))
	wantValue(t, "after", h.Read(at(30)).Net, 8)
}

func TestInterfaceVanishes(t *testing.T) {
	h := newHost(t, netConfig(30*time.Second), files{netDevFile: netLine(0)})
	h.Read(at(0))
	h.set(netDevFile, "h1\nh2\n  net1: 5 0 0\n")
	wantFailed(t, "no interface", h.Read(at(10)).Net)
	h.set(netDevFile, netLine(90_000_000))
	wantNoRate(t, "back", h.Read(at(20)).Net) // never measured across the gap
	h.set(netDevFile, netLine(100_000_000))
	wantValue(t, "a second sample", h.Read(at(30)).Net, 8)
}

func TestClockGoesBack(t *testing.T) {
	h := newHost(t, netConfig(30*time.Second), files{netDevFile: netLine(0)})
	h.Read(at(100))
	wantNoRate(t, "earlier than the last look", h.Read(at(50)).Net)
	wantValue(t, "later", h.Read(at(60)).Net, 0)
}

// Looks at one moment keep one sample, the latest.
func TestClockStandsStill(t *testing.T) {
	h := newHost(t, netConfig(30*time.Second), files{netDevFile: netLine(0)})
	for i := range 100 {
		h.set(netDevFile, netLine(i*1_000_000))
		wantNoRate(t, "no time passed", h.Read(at(0)).Net)
	}
	if n := len(h.net.samples); n != 1 {
		t.Errorf("%d samples of one moment, want 1", n)
	}
	h.set(netDevFile, netLine(109_000_000))
	wantValue(t, "from the latest sample", h.Read(at(10)).Net, 8)
}

// Idle and iowait stepping back never makes a busy host read idle; any other
// step back is a counter that began again, which has no rate.
func TestCPUStepsBack(t *testing.T) {
	for _, c := range []struct {
		name               string
		busy, idle, iowait int     // the second look; the first is 1000, 1000, 100
		cpu, wait          float64 // -1: no rate
	}{
		{"idle", 1050, 990, 110, 100, 20},
		{"idle and iowait", 1100, 990, 90, 100, 0},
		{"iowait", 1010, 1100, 90, 10, 0},
		{"busy time, though the total grew", 500, 5000, 100, -1, -1},
		{"everything", 10, 10, 1, -1, -1},
	} {
		h := newHost(t, cpuConfig(), files{statFile: cpuLine(1000, 1000, 100)})
		h.Read(at(0))
		h.set(statFile, cpuLine(c.busy, c.idle, c.iowait))
		r := h.Read(at(10))
		if c.cpu < 0 {
			wantNoRate(t, c.name+": cpu", r.CPU)
			wantNoRate(t, c.name+": iowait", r.IOWait)
			continue
		}
		wantValue(t, c.name+": cpu", r.CPU, c.cpu)
		wantValue(t, c.name+": iowait", r.IOWait, c.wait)
	}
}

func TestCPUCounters(t *testing.T) {
	h := newHost(t, cpuConfig(), files{statFile: cpuLine(1000, 1000, 100)})
	h.Read(at(0))
	h.set(statFile, cpuLine(1050, 1050, 90)) // iowait stepped back, the total grew
	r := h.Read(at(10))
	wantValue(t, "iowait stepped back", r.IOWait, 0)
	wantValue(t, "cpu beside it", r.CPU, 100*50.0/90)
	h.set(statFile, cpuLine(10, 10, 0))
	r = h.Read(at(20))
	wantNoRate(t, "cpu began again", r.CPU)
	wantNoRate(t, "iowait began again", r.IOWait)
	r = h.Read(at(30))
	wantNoRate(t, "no tick since", r.CPU)
	h.set(statFile, cpuLine(40, 70, 10))
	r = h.Read(at(40))
	wantValue(t, "cpu after", r.CPU, 30)
	wantValue(t, "iowait after", r.IOWait, 10)
	delete(h.fs, statFile)
	r = h.Read(at(50))
	wantFailed(t, "no file", r.CPU)
	wantFailed(t, "no file", r.IOWait)
	h.set(statFile, cpuLine(400, 700, 100))
	wantNoRate(t, "back", h.Read(at(60)).CPU)
}

// What cannot be read fails, and fails alone.
func TestUnreadable(t *testing.T) {
	good := files{meminfoFile: meminfo, pressureFile: pressure, statFile: stat1, netDevFile: netDev1}
	pick := map[string]func(Readings) Reading{
		meminfoFile:  func(r Readings) Reading { return r.Memory },
		pressureFile: func(r Readings) Reading { return r.CPUPressure },
		statFile:     func(r Readings) Reading { return r.CPU },
		netDevFile:   func(r Readings) Reading { return r.Net },
	}
	for file, texts := range map[string][]string{
		meminfoFile: {"", "MemTotal: 100 kB\n", "MemAvailable: 100 kB\n", "MemTotal: 0 kB\nMemAvailable: 0 kB\n",
			"MemTotal: 100 kB\nMemAvailable: 101 kB\n", "MemTotal: 100 kB\nMemAvailable: x kB\n", "MemTotal: 100 kB\nMemAvailable:\n"},
		pressureFile: {"", "full avg10=0.00 avg60=0.00 avg300=0.00 total=0\n", "some avg10=0.00\n", "some avg60=x\n", "some avg60=NaN\n", "some avg60=-1\n"},
		statFile:     {"", "cpu 1 2 3\n", "cpu0 1 2 3 4 5 6 7 8\n", "cpu 1 2 3 4 x 6 7 8\n", "cpu 1 2 3 -4 5 6 7 8\n"},
		netDevFile:   {"", "h1\nh2\n net01: 5 0\n", "  net0:\n", "  net0: x 0\n"},
	} {
		for _, text := range append(texts, "missing") {
			t.Run(file+" "+text, func(t *testing.T) {
				h := newHost(t, allGuards(30*time.Second), good)
				h.set(file, text)
				if text == "missing" {
					delete(h.fs, file)
				}
				r := h.Read(at(0))
				for f, reading := range pick {
					if f == file {
						wantFailed(t, f, reading(r))
					} else if _, err := reading(r).Value(); err != nil && !errors.Is(err, ErrNoRate) {
						t.Errorf("%s failed with it: %v", f, err)
					}
				}
			})
		}
	}
}

// The reader reads for exactly the guards that are on, the busy limit of the
// pressure guard included.
func TestReadsOnlyWhatIsOn(t *testing.T) {
	l := &Limit{Close: 60, Reopen: 40}
	h := newHost(t, Config{Memory: l}, files{meminfoFile: meminfo})
	r := h.Read(at(0))
	wantValue(t, "memory", r.Memory, 62.5)
	if r.CPU != (Reading{}) || r.CPUPressure != (Reading{}) || r.IOWait != (Reading{}) || r.Net != (Reading{}) {
		t.Errorf("read more than the memory: %+v", r)
	}
	h = newHost(t, Config{CPUPressure: l, CPUPressureBusy: l, Window: time.Second}, files{pressureFile: pressure, statFile: stat1})
	h.Read(at(0))
	h.set(statFile, stat2)
	wantValue(t, "cpu for the busy limit", h.Read(at(5)).CPU, 45)
}

// From files to decisions: the rate guards are not open until they have a
// rate, and close on what they then read.
func TestReaderAndGuards(t *testing.T) {
	c := netConfig(30 * time.Second)
	h := newHost(t, c, files{netDevFile: netLine(0)})
	g := mustNew(t, c)
	for i, l := range []struct {
		dev  string
		want State
	}{
		{netLine(0), NoRate},
		{netLine(12_500_000), Open},    // 10 Mbit/s
		{netLine(200_000_000), Closed}, // 80
		{"h1\nh2\n", Unreadable},
		{netLine(200_000_000), NoRate},
		{netLine(262_500_000), Closed}, // 50: still over reopen
		{netLine(262_500_000), Open},   // 25
	} {
		h.set(netDevFile, l.dev)
		now := at(float64(10 * i))
		if s := g.Decide(h.Read(now)); len(s) != 1 || s[0].State != l.want {
			t.Fatalf("look %d: %+v, want %v", i, s, l.want)
		}
	}
}

func TestReadSize(t *testing.T) {
	for _, c := range []struct {
		name, meminfo, stat string
		mib, vcpu           int // 0: an error
	}{
		{"a host", "MemTotal: 131072 kB\nMemAvailable: 1 kB\n", "cpu  1 2\ncpu0 1 2\ncpu1 1 2\ncpu17 1 2\nintr 5\ncpufreq 1\n", 128, 3},
		{"no processors", "MemTotal: 131072 kB\n", "cpu  1 2\n", 0, 0},
		{"no memory", "MemAvailable: 1 kB\n", "cpu0 1 2\n", 0, 0},
	} {
		mib, vcpu, err := ReadSize(files{meminfoFile: c.meminfo, statFile: c.stat}.root())
		if mib != c.mib || vcpu != c.vcpu || (err == nil) != (c.mib > 0) {
			t.Errorf("%s: %d MiB, %d vCPU, %v", c.name, mib, vcpu, err)
		}
	}
	if _, _, err := ReadSize(files{}.root()); err == nil {
		t.Error("read the size of a host without /proc")
	}
}
