package poolview

// The view as Prometheus text (exposition format 0.0.4), for a scrape or a
// node exporter's textfile collector. Every label is low-cardinality: the
// pool, a machine, an OS, a phase or state, a part of the view. No job id,
// handle, repository or holder is ever a label. A part the view does not
// know writes no series (and potluck_pool_unknown names it), so an alert on
// it sees no data rather than a zero.

import (
	"bytes"
	"fmt"
	"slices"
	"strings"
	"time"
)

func writePrometheus(v View) ([]byte, error) {
	w := &promWriter{pool: v.Pool}
	if v.Machines != nil {
		w.family("potluck_pool_machine_up", "Whether the pool's machine heard from the machine in the last minute (1) or not (0).")
		for _, m := range v.Machines {
			w.sample(b2f(m.Up), "machine", m.Name)
		}
		w.family("potluck_pool_machine_refusing", "Whether the machine's admission controller refuses new work now; only for a machine that is up.")
		for _, m := range v.Machines {
			if m.Up {
				w.sample(b2f(m.Refusing != nil), "machine", m.Name)
			}
		}
		// Keyed by the labels as written, so two names that clean to one
		// label are one series.
		type slotKey struct{ machine, os string }
		total, free := map[slotKey]int{}, map[slotKey]int{}
		var keys []slotKey
		for _, m := range v.Machines {
			for _, b := range m.Boxes {
				if b.Slots == nil {
					continue
				}
				// Bindings that share a driver's state share its slots: the
				// largest says them, a sum would count them twice.
				k := slotKey{labelText(m.Name), osLabel(b.Slots.OS)}
				if _, ok := total[k]; !ok {
					keys = append(keys, k)
				}
				total[k], free[k] = max(total[k], b.Slots.Total), max(free[k], b.Slots.Free)
			}
		}
		w.family("potluck_pool_machine_slots", "Boxes of an OS the machine runs at once, as its driver says (os: linux, macos, windows or other).")
		for _, k := range keys {
			w.sample(float64(total[k]), "machine", k.machine, "os", k.os)
		}
		w.family("potluck_pool_machine_slots_free", "Boxes of an OS that may start on the machine now, as its driver says.")
		for _, k := range keys {
			w.sample(float64(free[k]), "machine", k.machine, "os", k.os)
		}
	}
	if v.Sandboxes != nil {
		// Every machine known has a count of each state, 0 included; a box
		// that serves a listed job is counted there, not here.
		type boxKey struct{ machine, state string }
		n := map[boxKey]int{}
		var names []string
		for _, m := range v.Machines {
			names = append(names, labelText(m.Name))
		}
		for _, s := range v.Sandboxes {
			names = append(names, labelText(s.Machine))
			if s.Job == 0 {
				n[boxKey{labelText(s.Machine), s.State}]++
			}
		}
		w.family("potluck_pool_sandboxes", "Live sandboxes the reader may see, by machine and state, not counting the boxes of the GitHub jobs the view lists.")
		for _, name := range names {
			for _, st := range SandboxStates {
				w.sample(float64(n[boxKey{name, st}]), "machine", name, "state", st)
			}
		}
	}
	if c := v.JobCounts; c != nil {
		w.family("potluck_pool_jobs", "GitHub jobs of the pool the reader may read, by phase (ended: those of the last hour).")
		for _, ph := range JobPhases {
			w.sample(float64(c.count(ph)), "phase", ph)
		}
		running := map[string]int{}
		var names []string
		for _, m := range v.Machines {
			names = append(names, labelText(m.Name))
		}
		for _, j := range v.Jobs {
			if j.Machine != "" && j.Phase == JobRunning {
				names = append(names, labelText(j.Machine))
				running[labelText(j.Machine)]++
			}
		}
		w.family("potluck_pool_machine_jobs_running", "GitHub jobs a box of the machine runs now.")
		for _, name := range names {
			w.sample(float64(running[name]), "machine", name)
		}
		w.family("potluck_pool_job_queued_oldest_seconds", "How long the job queued longest has waited (0: none waits).")
		w.sample(waited(v.At, c.OldestQueuedAt))
		w.family("potluck_pool_jobs_truncated", "Whether there were more open jobs than the view reads, so the counts are at least these.")
		w.sample(b2f(c.Truncated))
	}
	w.family("potluck_pool_unknown", "A part of the view the pool's machine could not read now.")
	for _, u := range v.Unknown {
		part, _, _ := strings.Cut(u, ":")
		w.sample(1, "part", part)
	}
	return w.buf.Bytes(), nil
}

// osLabels are the os label's values beside "other": GitHub's runner OS
// names. A driver's darwin is macos (placement.OSFits).
var osLabels = []string{"linux", "macos", "windows"}

// osLabel is os as the os label says it: one of osLabels, else "other", so
// a lender's words never make a series of their own.
func osLabel(os string) string {
	os = strings.ToLower(strings.TrimSpace(os))
	if os == "darwin" {
		os = "macos"
	}
	if slices.Contains(osLabels, os) {
		return os
	}
	return "other"
}

// count is c's count of phase ph.
func (c *JobCounts) count(ph string) int {
	switch ph {
	case JobQueued:
		return c.Queued
	case JobRunning:
		return c.Running
	case JobFailed:
		return c.Failed
	case JobEnded:
		return c.Ended
	}
	return c.Unknown
}

// waited is the seconds from since to at (RFC 3339), 0 when since is unset.
func waited(at, since string) float64 {
	a, err1 := time.Parse(time.RFC3339, at)
	s, err2 := time.Parse(time.RFC3339, since)
	if since == "" || err1 != nil || err2 != nil || s.After(a) {
		return 0
	}
	return a.Sub(s).Seconds()
}

func b2f(b bool) float64 {
	if b {
		return 1
	}
	return 0
}

// promWriter writes families of gauges, each sample labelled with the pool.
type promWriter struct {
	buf  bytes.Buffer
	pool string
	name string
	seen map[string]bool // the current family's label sets written
}

// family starts a gauge family called name.
func (w *promWriter) family(name, help string) {
	w.name, w.seen = name, map[string]bool{}
	fmt.Fprintf(&w.buf, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
}

// sample writes one sample of the current family with labels (name, value
// pairs) after the pool's. A label set the family has already written is
// not written again: two values that clean to one label never make two
// identical series (the first stands; callers that count key their counts
// by the cleaned value).
func (w *promWriter) sample(v float64, labels ...string) {
	var set strings.Builder
	set.WriteString(`{pool="` + labelValue(w.pool) + `"`)
	for i := 0; i+1 < len(labels); i += 2 {
		set.WriteString("," + labels[i] + `="` + labelValue(labels[i+1]) + `"`)
	}
	set.WriteString("}")
	if w.seen[set.String()] {
		return
	}
	w.seen[set.String()] = true
	w.buf.WriteString(w.name + set.String())
	fmt.Fprintf(&w.buf, " %g\n", v)
}

// maxLabel bounds a label value, in bytes.
const maxLabel = 128

// labelText is s as a label says it: valid UTF-8, every control character
// made a space but the line feed (escaped when written), cut to maxLabel
// bytes. A name from outside cannot end the line or the value.
func labelText(s string) string {
	s = strings.ToValidUTF8(s, "")
	if len(s) > maxLabel {
		s = strings.ToValidUTF8(s[:maxLabel], "")
	}
	return strings.Map(func(r rune) rune {
		if r != '\n' && (r < 0x20 || r == 0x7f || (r >= 0x80 && r < 0xa0) || r == 0x2028 || r == 0x2029) {
			return ' '
		}
		return r
	}, s)
}

// labelValue is s as a label value is written: labelText, with backslash,
// double quote and line feed escaped as the format asks.
func labelValue(s string) string {
	return strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`).Replace(labelText(s))
}
