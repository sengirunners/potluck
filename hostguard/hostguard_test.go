package hostguard

import (
	"errors"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
)

func mustNew(t *testing.T, c Config) *Guards {
	t.Helper()
	g, err := New(c)
	if err != nil {
		t.Fatal(err)
	}
	return g
}

// look is one reading, and the state it must give.
type look struct {
	r    Reading
	want State
}

func TestHysteresis(t *testing.T) {
	m := Measured
	bad := Failed(errors.New("gone"))
	wait := Failed(ErrNoRate)
	now := Limit{Close: 60, Reopen: 40}
	for _, c := range []struct {
		name  string
		limit Limit
		looks []look
	}{
		{"first reading just under close opens", now, []look{{m(59.9), Open}}},
		{"first reading at close closes", now, []look{{m(60), Closed}}},
		{"an open guard stays open just under close", now, []look{{m(10), Open}, {m(59.9), Open}}},
		{"an open guard closes at close", now, []look{{m(10), Open}, {m(60), Closed}}},
		{"a closed guard stays closed at reopen", now, []look{{m(60), Closed}, {m(40), Closed}}},
		{"a closed guard opens just under reopen", now, []look{{m(60), Closed}, {m(39.9), Open}}},
		{"between the two it stays as it was", now, []look{{m(10), Open}, {m(50), Open}, {m(70), Closed}, {m(50), Closed}, {m(10), Open}, {m(50), Open}}},
		{"readings are not rounded", Limit{Close: 60, Reopen: 40}, []look{{m(59.99), Open}, {m(60), Closed}, {m(40.01), Closed}, {m(39.99), Open}}},
		{"one threshold for both", Limit{Close: 60, Reopen: 60}, []look{{m(60), Closed}, {m(59.9), Open}, {m(60), Closed}}},
		{"no reading is never open", now, []look{{bad, Unreadable}, {m(10), Open}, {bad, Unreadable}, {wait, NoRate}, {m(10), Open}}},
		{"a missing reading keeps the side it was on", now, []look{{m(60), Closed}, {bad, Unreadable}, {m(50), Closed}, {m(10), Open}, {wait, NoRate}, {m(50), Open}}},
		{"a reading nobody took", now, []look{{Reading{}, Unreadable}}},
		{"values no host has", now, []look{{m(-1), Unreadable}, {m(math.NaN()), Unreadable}, {m(math.Inf(1)), Unreadable}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			g := mustNew(t, Config{Memory: &c.limit})
			for i, l := range c.looks {
				ss := g.Decide(Readings{Memory: l.r})
				if len(ss) != 1 {
					t.Fatalf("%d statuses, want 1", len(ss))
				}
				s := ss[0]
				if s.State != l.want || s.Open() != (l.want == Open) {
					t.Fatalf("look %d: %v (open %v), want %v", i, s.State, s.Open(), l.want)
				}
				if s.Guard != Memory || s.Limit != c.limit {
					t.Errorf("look %d: %+v", i, s)
				}
				v, err := l.r.Value()
				if got, gotErr := s.Reading.Value(); got != v || gotErr != err || s.Err != err {
					t.Errorf("look %d: reading %v %v, error %v, want %v %v", i, got, gotErr, s.Err, v, err)
				}
			}
		})
	}
}

// Each guard reads its own reading, and a guard left out says nothing.
func TestEachGuardIsItsOwn(t *testing.T) {
	limit := &Limit{Close: 60, Reopen: 40}
	c := Config{Memory: limit, CPU: limit, CPUPressure: limit, IOWait: limit, Net: &NetLimit{"net0", *limit}, Window: 10 * time.Second}
	order := []Name{Memory, CPU, CPUPressure, IOWait, Net}
	for i, hot := range order {
		r := [5]Reading{}
		for j := range r {
			r[j] = Measured(10)
		}
		r[i] = Measured(90)
		ss := mustNew(t, c).Decide(Readings{Memory: r[0], CPU: r[1], CPUPressure: r[2], IOWait: r[3], Net: r[4]})
		if len(ss) != len(order) {
			t.Fatalf("%d statuses", len(ss))
		}
		for j, s := range ss {
			if s.Guard != order[j] || s.Open() != (order[j] != hot) {
				t.Errorf("%s hot: %s is %v", hot, s.Guard, s.State)
			}
		}
	}
	if ss := mustNew(t, Config{}).Decide(Readings{}); len(ss) != 0 {
		t.Errorf("no guards: %+v", ss)
	}
	if ss := mustNew(t, Config{Memory: limit}).Decide(Readings{}); len(ss) != 1 || ss[0].Open() {
		t.Errorf("a configured guard with no reading: %+v", ss)
	}
	if (Status{}).Open() {
		t.Error("the zero Status is open")
	}
}

// Pressure counts only on a busy host when a busy limit is set, and each of
// the two keeps its own hysteresis.
func TestPressureNeedsABusyHost(t *testing.T) {
	m := Measured
	g := mustNew(t, Config{CPUPressure: &Limit{Close: 30, Reopen: 20}, CPUPressureBusy: &Limit{Close: 60, Reopen: 40}, Window: 10 * time.Second})
	for i, l := range []struct {
		pressure, busy Reading
		want           State
		ignored        bool
	}{
		{m(90), Failed(ErrNoRate), NoRate, false}, // may be a busy host: not open
		{m(10), Failed(ErrNoRate), Open, false},   // no pressure, whatever the rest
		{m(90), m(59), Open, true},
		{m(90), m(60), Closed, false},
		{m(90), m(40), Closed, false}, // still busy: over its reopen
		{m(90), m(39), Open, true},
		{m(25), m(50), Open, true}, // pressure is still past its reopen
		{m(25), m(60), Closed, false},
		{m(19), m(60), Open, false},
		{m(25), m(60), Open, false},
		{Failed(errors.New("gone")), m(10), Unreadable, false},
		{m(90), Failed(errors.New("gone")), Unreadable, false},
	} {
		s := g.Decide(Readings{CPUPressure: l.pressure, CPU: l.busy})
		if len(s) != 1 || s[0].Guard != CPUPressure || s[0].State != l.want || s[0].Ignored != l.ignored {
			t.Fatalf("look %d: %+v, want %v, ignored %v", i, s, l.want, l.ignored)
		}
		if missing := l.want == NoRate || l.want == Unreadable; (s[0].Err != nil) != missing {
			t.Errorf("look %d: error %v", i, s[0].Err)
		}
	}
}

// A limit's side is lost with the process unless it is carried over: between
// Close and Reopen no reading tells it.
func TestPastCarriesTheSides(t *testing.T) {
	limit := &Limit{Close: 60, Reopen: 40}
	c := Config{Memory: limit, CPUPressure: limit, CPUPressureBusy: limit, Window: 10 * time.Second}
	at := func(v float64) Readings {
		return Readings{Memory: Measured(0), CPU: Measured(v), CPUPressure: Measured(v)}
	}
	old := mustNew(t, c)
	if old.Decide(at(50)); len(old.Past()) != 0 {
		t.Fatal(old.Past())
	}
	old.Decide(at(60))
	past := old.Past()
	if want := []string{"cpu_pressure", "cpu_pressure_busy"}; !slices.Equal(past, want) {
		t.Fatalf("%v, want %v", past, want)
	}
	fresh := mustNew(t, c)
	if s := fresh.Decide(at(50))[1]; s.State != Open {
		t.Fatal("without it:", s.State)
	}
	fresh.SetPast(append(past, "net")) // a guard this config has not
	if s := fresh.Decide(at(50))[1]; s.State != Closed {
		t.Fatal("with it:", s.State)
	}
	if fresh.SetPast(nil); len(fresh.Past()) != 0 {
		t.Fatal(fresh.Past())
	}
}

func TestValidate(t *testing.T) {
	ok := Limit{Close: 60, Reopen: 40}
	limit := func(edit func(*Limit)) *Limit { l := ok; edit(&l); return &l }
	const w = 10 * time.Second
	for _, c := range []struct {
		name string
		c    Config
		err  string // "" is valid
	}{
		{"nothing", Config{}, ""},
		{"memory needs no window", Config{Memory: &ok}, ""},
		{"pressure needs no window", Config{CPUPressure: &ok}, ""},
		{"equal thresholds", Config{Memory: &Limit{Close: 60, Reopen: 60}}, ""},
		{"everything", Config{Memory: &ok, CPU: &ok, CPUPressure: &ok, CPUPressureBusy: &ok, IOWait: &ok, Net: &NetLimit{"net0", ok}, Window: w}, ""},
		{"a rate over 100 Mbit/s", Config{Net: &NetLimit{"net0", Limit{Close: 5000, Reopen: 4000}}, Window: w}, ""},
		{"no thresholds", Config{Memory: &Limit{}}, "mem: close is required"},
		{"no close", Config{Memory: limit(func(l *Limit) { l.Close = 0 })}, "mem: close is required"},
		{"no reopen", Config{CPUPressure: limit(func(l *Limit) { l.Reopen = 0 })}, "cpu_pressure: reopen is required"},
		{"negative", Config{Memory: limit(func(l *Limit) { l.Reopen = -1 })}, "mem: reopen is required"},
		{"not a number", Config{Memory: limit(func(l *Limit) { l.Close = math.NaN() })}, "mem: close is required"},
		{"infinite", Config{Memory: limit(func(l *Limit) { l.Close = math.Inf(1) })}, "mem: close is required"},
		{"reopen over close", Config{Memory: limit(func(l *Limit) { l.Reopen = 61 })}, "mem: reopen 61 is over close 60"},
		{"over 100 percent", Config{IOWait: limit(func(l *Limit) { l.Close = 101 }), Window: w}, "iowait: close 101 is over 100"},
		{"cpu without a window", Config{CPU: &ok}, "window: required"},
		{"iowait without a window", Config{IOWait: &ok}, "window: required"},
		{"net without a window", Config{Net: &NetLimit{"net0", ok}}, "window: required"},
		{"busy without a window", Config{CPUPressure: &ok, CPUPressureBusy: &ok}, "window: required"},
		{"a window under a second", Config{CPU: &ok, Window: time.Millisecond}, "window 1ms"},
		{"a negative window", Config{Memory: &ok, Window: -w}, "window -10s"},
		{"busy without pressure", Config{CPUPressureBusy: &ok, Window: w}, "cpu_pressure busy: set without"},
		{"a bad busy limit", Config{CPUPressure: &ok, CPUPressureBusy: &Limit{Close: 60}, Window: w}, "cpu_pressure busy: reopen is required"},
		{"no interface", Config{Net: &NetLimit{"", ok}, Window: w}, `net: "" is no interface`},
		{"a path for an interface", Config{Net: &NetLimit{"../net0", ok}, Window: w}, "is no interface"},
		{"net without thresholds", Config{Net: &NetLimit{Interface: "net0"}, Window: w}, "net: close is required"},
	} {
		t.Run(c.name, func(t *testing.T) {
			_, errGuards := New(c.c)
			_, errReader := NewReader(c.c, nil)
			for _, err := range []error{c.c.Validate(), errGuards, errReader} {
				if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
					t.Errorf("error %v, want %q", err, c.err)
				}
			}
		})
	}
	err := Config{Memory: &Limit{}, IOWait: &ok}.Validate()
	if err == nil || !strings.Contains(err.Error(), "mem:") || !strings.Contains(err.Error(), "window:") {
		t.Errorf("every reason at once: %v", err)
	}
}
