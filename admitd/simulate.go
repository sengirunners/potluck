package admitd

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"reflect"
	"time"

	"github.com/sengirunners/potluck/admissionapi"
	"github.com/sengirunners/potluck/hostguard"
)

// simStep is one step of a scenario: a JSON object, one after the other. What
// a step says happens in the order of the fields here.
type simStep struct {
	Note string `json:"note"` // for people
	// Host is the host's size, in the first step and in no other.
	Host *Amount `json:"host"`
	// WaitS moves the clock, back when it is negative. Nothing else does.
	WaitS float64 `json:"wait_s"`
	// Config replaces the config: a whole config file as one string.
	Config string `json:"config"`
	// Restart starts the controller again from its lease file: it has seen
	// no look, listing or statement yet.
	Restart bool `json:"restart"`
	// Readings are the host's from now on, by guard; one left out stays as
	// it was, null cannot be read. At the start none can.
	Readings map[hostguard.Name]*float64 `json:"readings"`
	// Statements are the tenants' own, by name, made now, in the form
	// StatementPath takes. Like a real one each grows old.
	Statements map[string]json.RawMessage `json:"statements"`
	// Boxes is a new listing of all boxes, which every look sees until the
	// next one. It began ListedSAgo seconds ago.
	Boxes      *[]simBox `json:"boxes"`
	ListedSAgo float64   `json:"listed_s_ago"`

	// At most one of these; each prints a line.
	Look    bool                       `json:"look"`
	Ask     *admissionapi.LeaseRequest `json:"ask"`
	Renew   *simLease                  `json:"renew"`
	Release *simLease                  `json:"release"`
	// Expect is what the step's line must say, for the keys it has.
	Expect map[string]any `json:"expect"`
}

// simBox is a Box; a limit left out or 0 is none that is known.
type simBox struct {
	Run string `json:"run"`
	Amount
	UsedMiB *int `json:"used_mib"` // null or left out: cannot be read
}

// simLease is a lease by its holder: the last one that holder was given.
type simLease struct {
	Holder string `json:"holder"`
	TTLS   int    `json:"ttl_s"`
}

// simLine is what a step that decided something prints.
type simLine struct {
	Step int     `json:"step"` // the first step is 1
	AtS  float64 `json:"at_s"` // since the start
	Did  string  `json:"did"`  // look, ask, renew or release
	*simAnswer
	*simLook
	// Expected is what of Expect came out otherwise.
	Expected map[string]any `json:"expected,omitempty"`
}

type simAnswer struct {
	Holder     string  `json:"holder"`
	Status     int     `json:"status"`
	Reason     string  `json:"reason,omitempty"`
	RetryS     int     `json:"retry_s,omitempty"`
	ExpiresInS float64 `json:"expires_in_s,omitempty"`
}

type simLook struct {
	NotOpen    map[hostguard.Name]string `json:"not_open"`    // each guard that is not open, and what it is
	Held       Amount                    `json:"held"`        // by all boxes and leases
	Leases     []string                  `json:"leases"`      // the holders, oldest first
	WantedBack map[string]string         `json:"wanted_back"` // of those, and why
	CooldownS  int                       `json:"cooldown_s"`
}

// Simulate plays a scenario against a config and prints a line of JSON for
// each decision. The decisions are Core's, as a Controller would make them;
// no clock, file, engine or /proc is used. wrong counts the steps that did not
// come out as they expect; a scenario without a decision is an error.
func Simulate(cfg Config, scenario io.Reader, out io.Writer) (wrong int, err error) {
	start := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	m := simulation{now: start, core: Core{Config: cfg}, statements: map[string]Statement{}, ids: map[string]string{}}
	d := json.NewDecoder(scenario)
	d.DisallowUnknownFields()
	enc := json.NewEncoder(out)
	enc.SetEscapeHTML(false)
	decided := 0
	for n := 1; ; n++ {
		var step simStep
		if err := d.Decode(&step); err == io.EOF {
			if decided == 0 {
				return 0, errors.New("no step decides anything: there is no look, ask, renew or release")
			}
			return wrong, nil
		} else if err != nil {
			return wrong, fmt.Errorf("step %d: %w", n, err)
		}
		if (step.Host != nil) != (n == 1) {
			return wrong, fmt.Errorf("step %d: the first step, and no other, gives the host's size", n)
		}
		line, err := m.play(step)
		if err != nil {
			return wrong, fmt.Errorf("step %d: %w", n, err)
		}
		if line == nil {
			continue
		}
		decided++
		line.Step, line.AtS = n, m.now.Sub(start).Seconds()
		if line.Expected, err = unlike(line, step.Expect); err != nil {
			return wrong, err
		}
		if len(line.Expected) > 0 {
			wrong++
		}
		if err := enc.Encode(line); err != nil {
			return wrong, err
		}
	}
}

// unlike is what of want line does not say.
func unlike(line *simLine, want map[string]any) (map[string]any, error) {
	b, err := json.Marshal(line)
	if err != nil {
		return nil, err
	}
	var got map[string]any
	if err := json.Unmarshal(b, &got); err != nil {
		return nil, err
	}
	out := map[string]any{}
	for k, v := range want {
		if !reflect.DeepEqual(got[k], v) {
			out[k] = v
		}
	}
	return out, nil
}

type simulation struct {
	now        time.Time
	core       Core
	state      State
	view       View
	readings   hostguard.Readings
	usage      Usage
	memory     memoryLog
	statements map[string]Statement
	since      hostguard.Reading // View.SinceMemory
	ids        map[string]string // holder -> its last lease
	granted    int
}

func (m *simulation) play(step simStep) (*simLine, error) {
	if step.Host != nil {
		if step.Host.MemoryMiB <= 0 || step.Host.VCPU <= 0 {
			return nil, errors.New("host: memory_mib and vcpu must be over 0")
		}
		m.core.Machine = *step.Host
		if err := m.core.Config.fitsHost(m.core.Machine); err != nil {
			return nil, err
		}
	}
	m.now = stampOf(m.now.Add(sinceS(step.WaitS))).Time
	if step.Config != "" {
		cfg, err := ParseConfig(step.Config)
		if err == nil {
			err = cfg.fitsHost(m.core.Machine)
		}
		if err != nil {
			return nil, err
		}
		if !reflect.DeepEqual(cfg.Guards, m.core.Config.Guards) {
			m.view = View{}
		}
		m.core.Config = cfg
	}
	if step.Restart {
		b, err := m.state.encode()
		if err != nil {
			return nil, err
		}
		if m.state, _, err = decodeState(b); err != nil {
			return nil, err
		}
		m.view, m.usage, m.memory = View{}, Usage{}, nil
		clear(m.statements)
	}
	if err := m.read(step.Readings); err != nil {
		return nil, err
	}
	for name, raw := range step.Statements {
		s, err := parseStatement(raw)
		if err != nil {
			return nil, fmt.Errorf("statements: %s: %w", name, err)
		}
		s.At = m.now
		m.statements[name], m.since = s, m.readings.Memory
	}
	if step.Boxes != nil {
		m.usage = Usage{At: m.now.Add(-sinceS(step.ListedSAgo))}
		for _, b := range *step.Boxes {
			x := Box{Run: b.Run, Limits: b.Amount, UsedUnknown: b.UsedMiB == nil}
			if b.UsedMiB != nil {
				x.UsedMiB = *b.UsedMiB
			}
			m.usage.Boxes = append(m.usage.Boxes, x)
		}
	}
	return m.decide(step)
}

func sinceS(s float64) time.Duration { return time.Duration(s * float64(time.Second)) }

func (m *simulation) read(now map[hostguard.Name]*float64) error {
	for name, v := range now {
		at := map[hostguard.Name]*hostguard.Reading{hostguard.Memory: &m.readings.Memory, hostguard.CPU: &m.readings.CPU,
			hostguard.CPUPressure: &m.readings.CPUPressure, hostguard.IOWait: &m.readings.IOWait, hostguard.Net: &m.readings.Net}[name]
		switch {
		case at == nil:
			return fmt.Errorf("readings: %q is no guard", name)
		case v == nil:
			*at = hostguard.Reading{}
		default:
			*at = hostguard.Measured(*v)
		}
	}
	m.memory.add(m.now, m.readings.Memory)
	return nil
}

func (m *simulation) decide(step simStep) (*simLine, error) {
	var lines []*simLine
	answer := func(did, holder string, s State, a Answer) {
		m.state = s
		x := &simAnswer{Holder: holder, Status: a.Status, Reason: a.Reason, RetryS: a.RetryS}
		if !a.ExpiresAt.IsZero() {
			x.ExpiresInS = a.ExpiresAt.Sub(m.now).Seconds()
		}
		lines = append(lines, &simLine{Did: did, simAnswer: x})
	}
	if step.Look {
		lines = append(lines, &simLine{Did: "look", simLook: m.look()})
	}
	if r := step.Ask; r != nil {
		m.granted++
		view := m.view
		view.Since, view.SinceMemory = m.statements, m.since
		s, a := m.core.Grant(m.state, view, m.now, fmt.Sprintf("%016x", m.granted), *r)
		if a.Lease != "" {
			m.ids[r.Holder] = a.Lease
		}
		answer("ask", r.Holder, s, a)
	}
	if r := step.Renew; r != nil {
		s, a := m.core.Renew(m.state, m.now, m.ids[r.Holder], r.TTLS)
		answer("renew", r.Holder, s, a)
	}
	if r := step.Release; r != nil {
		s, a := m.core.Release(m.state, m.now, m.ids[r.Holder])
		answer("release", r.Holder, s, a)
	}
	switch {
	case len(lines) > 1:
		return nil, errors.New("look, ask, renew and release each take a step of their own")
	case len(lines) == 1:
		return lines[0], nil
	case step.Expect != nil:
		return nil, errors.New("expect: this step decides nothing")
	}
	return nil, nil
}

func (m *simulation) look() *simLook {
	look := Look{At: m.now, Before: m.view.At, Readings: m.readings, Usage: m.usage, Tenants: maps.Clone(m.statements),
		ListedMemory: m.memory.when(m.usage.At, m.now, m.core.Config.Boxes.UsageMaxAge)}
	m.state, m.view = m.core.Step(m.state, look)
	m.since = look.Readings.Memory
	out := &simLook{NotOpen: map[hostguard.Name]string{}, Held: m.core.books(m.state, m.view).held, Leases: []string{}, WantedBack: map[string]string{},
		CooldownS: seconds(m.core.cooldownLeft(m.state, m.now))}
	for _, g := range m.view.Guards {
		if !g.Open() {
			out.NotOpen[g.Guard] = g.State.String()
		}
	}
	for _, l := range m.state.oldest() {
		out.Leases = append(out.Leases, l.Holder)
		if !l.WantedBack.IsZero() {
			out.WantedBack[l.Holder] = l.WantedFor
		}
	}
	return out
}
