package admitd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/hostguard"
)

// script writes down what a world does as a scenario for Simulate, with what
// came of it as each step's expect.
type script struct {
	config  string
	steps   []map[string]any
	atMS    int64
	stopped bool
}

// stop ends a script whose test goes on to do what no host can.
func (s *script) stop() {
	if s != nil {
		s.stopped = true
	}
}

func (s *script) start(w *world, config string) {
	if s != nil {
		s.config, s.atMS = config, w.now.UnixMilli()
		s.add(w, map[string]any{"host": w.core.Machine})
	}
}

func (s *script) add(w *world, step map[string]any) {
	if s == nil || s.stopped {
		return
	}
	if wait := w.now.UnixMilli() - s.atMS; wait != 0 {
		step["wait_s"] = float64(wait) / 1000
		s.atMS += wait
	}
	s.steps = append(s.steps, step)
}

func (s *script) request(w *world, did string, req any, a Answer) {
	expect := map[string]any{"status": a.Status}
	if a.RetryS > 0 {
		expect["retry_s"] = a.RetryS
	}
	if !a.ExpiresAt.IsZero() {
		expect["expires_in_s"] = a.ExpiresAt.Sub(w.now).Seconds()
	}
	s.add(w, map[string]any{did: req, "expect": expect})
}

func (s *script) look(w *world, l Look) {
	if s == nil {
		return
	}
	readings := map[hostguard.Name]*float64{}
	for name, r := range map[hostguard.Name]hostguard.Reading{hostguard.Memory: l.Readings.Memory, hostguard.CPU: l.Readings.CPU,
		hostguard.CPUPressure: l.Readings.CPUPressure, hostguard.IOWait: l.Readings.IOWait, hostguard.Net: l.Readings.Net} {
		readings[name] = nil
		if v, err := r.Value(); err == nil {
			readings[name] = &v
		}
	}
	back, leases := map[string]string{}, []string{}
	for _, x := range w.s.oldest() {
		leases = append(leases, x.Holder)
		if !x.WantedBack.IsZero() {
			back[x.Holder] = x.WantedFor
		}
	}
	step := map[string]any{"look": true, "readings": readings, "expect": map[string]any{"held": w.held(), "leases": leases, "wanted_back": back}}
	if !l.Usage.At.IsZero() {
		boxes := []simBox{}
		for _, b := range l.Usage.Boxes {
			x := simBox{Run: b.Run, Amount: b.Limits, UsedMiB: &b.UsedMiB}
			if b.UsedUnknown {
				x.UsedMiB = nil
			}
			boxes = append(boxes, x)
		}
		step["boxes"], step["listed_s_ago"] = boxes, l.At.Sub(l.Usage.At).Seconds()
	}
	if p := l.Tenants["the pool"]; !w.poolSilent {
		step["statements"] = map[string]any{"the pool": map[string]any{"held": p.Held, "need": p.Need, "spare": p.Spare, "room": p.Room, "grow_mib": p.GrowMiB}}
		if !p.valid() {
			s.stopped = true // the door refuses it
		}
	}
	s.add(w, step)
}

func (s *script) replay(t *testing.T) {
	t.Helper()
	var in, out bytes.Buffer
	enc := json.NewEncoder(&in)
	for _, step := range s.steps {
		if err := enc.Encode(step); err != nil {
			t.Fatal(err)
		}
	}
	wrong, err := Simulate(mustConfig(t, s.config), &in, &out)
	if err != nil {
		t.Fatal("as a scenario:", err)
	}
	if wrong > 0 {
		for line := range strings.Lines(out.String()) {
			if strings.Contains(line, `"expected"`) {
				t.Fatalf("as a scenario, %d steps come out otherwise, the first: %s", wrong, line)
			}
		}
	}
}

func TestSimulate(t *testing.T) {
	read := func(name string) string {
		b, err := os.ReadFile("testdata/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	cfg := mustConfig(t, read("uplink.toml"))
	run := func(scenario string) (string, int, error) {
		var out bytes.Buffer
		wrong, err := Simulate(cfg, strings.NewReader(scenario), &out)
		return out.String(), wrong, err
	}
	out, wrong, err := run(read("uplink.jsonl"))
	if err != nil || wrong != 0 || strings.Count(out, "\n") != 15 {
		t.Fatal(out, wrong, err)
	}
	const host = `{"host": {"memory_mib": 131072, "vcpu": 32}}` + "\n"
	const ask = `{"wait_s": 2.5, "ask": {"holder": "zm:t/<a>", "vcpu": 2, "memory_mib": 4096, "ttl_s": 600}, "expect": {"status": 201, "retry_s": 5, "cat": 1}}`
	want := `{"step":2,"at_s":2.5,"did":"ask","holder":"zm:t/<a>","status":409,"reason":"this host's controller is starting","retry_s":5,"expected":{"cat":1,"status":201}}` + "\n"
	if out, wrong, err := run(host + ask); out != want || wrong != 1 || err != nil {
		t.Fatalf("got  %swant %s%d %v", out, want, wrong, err)
	}
	// Neither a restart nor other guards leave the last look or statements good.
	const state = `"readings": {"net": 0}, "boxes": [], "statements": {"the CI pool": {"held": {"memory_mib": 0, "vcpu": 0}, "need": {"memory_mib": 0, "vcpu": 0}, "spare": {"memory_mib": 0, "vcpu": 0}, "room": {"memory_mib": 131072, "vcpu": 32}, "grow_mib": 0}}`
	refusedFor := func(reason string) string {
		return `{"ask": {"holder": "zm:t/a", "vcpu": 2, "memory_mib": 4096, "ttl_s": 600}, "expect": {"status": 409, "reason": "` + reason + `"}}`
	}
	guards, _ := json.Marshal(strings.Replace(read("uplink.toml"), "close = 90", "close = 95", 1))
	for _, scenario := range []string{
		host + `{` + state + `, "look": true} {"restart": true, "boxes": [], "look": true}` + refusedFor("the CI pool has not said lately what it needs of this host"),
		host + `{` + state + `, "look": true} {"config": ` + string(guards) + `}` + refusedFor("this host's controller is starting"),
	} {
		if out, wrong, err := run(scenario); wrong != 0 || err != nil {
			t.Error(out, wrong, err)
		}
	}
	for _, c := range []struct{ scenario, why string }{
		{"", "no step decides anything"},
		{host + `{"note": "nothing"}`, "no step decides anything"},
		{ask, "step 1: the first step, and no other, gives the host's size"},
		{host + host, "step 2: the first step, and no other"},
		{host + `{"loook": true}`, "step 2:"},
		{host + `{"look": true, "ask": {}}`, "a step of their own"},
		{host + `{"expect": {"status": 201}}`, "decides nothing"},
		{host + `{"readings": {"memory": 3}}`, `"memory" is no guard`},
		{host + `{"statements": {"the CI pool": {}}}`, "is required"},
		{host + `{"config": "[listen]"}`, "addr is required"},
		{host + `{"wait_s": `, "step 2: unexpected EOF"},
		{`{"host": {"memory_mib": 1024, "vcpu": 2}}`, "gap_mem_mib"},
	} {
		if _, _, err := run(c.scenario); err == nil || !strings.Contains(err.Error(), c.why) {
			t.Errorf("%s: %v, want %q", c.scenario, err, c.why)
		}
	}
}

// Every scenario of testdata comes out as it says, on the config of its own
// name or else on host.toml.
func TestScenarios(t *testing.T) {
	files, err := filepath.Glob("testdata/*.jsonl")
	if err != nil || len(files) == 0 {
		t.Fatal(files, err)
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			config, err := os.ReadFile(strings.TrimSuffix(file, ".jsonl") + ".toml")
			if errors.Is(err, fs.ErrNotExist) {
				config, err = os.ReadFile("testdata/host.toml")
			}
			if err != nil {
				t.Fatal(err)
			}
			scenario, err := os.Open(file)
			if err != nil {
				t.Fatal(err)
			}
			defer scenario.Close()
			var out bytes.Buffer
			if wrong, err := Simulate(mustConfig(t, string(config)), scenario, &out); wrong != 0 || err != nil {
				t.Fatal(wrong, err, out.String())
			}
		})
	}
}

// The example config and scenario of docs/admission-controller.md work.
func TestDocumentedScenario(t *testing.T) {
	b, err := os.ReadFile("../docs/admission-controller.md")
	if err != nil {
		t.Fatal(err)
	}
	block := func(from string) string {
		_, rest, ok := strings.Cut(string(b), from)
		text, _, closed := strings.Cut(rest, "\n```")
		if !ok || !closed {
			t.Fatalf("the page has no %q", from)
		}
		return text
	}
	cfg := mustConfig(t, block("```toml\n"))
	var out bytes.Buffer
	if wrong, err := Simulate(cfg, strings.NewReader(`{"host": `+block("```json\n{\"host\": ")), &out); wrong != 0 || err != nil {
		t.Fatal(wrong, err, out.String())
	}
	if n := strings.Count(out.String(), "\n"); n != 5 {
		t.Fatal(n, out.String())
	}
}
