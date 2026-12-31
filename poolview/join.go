package poolview

import (
	"cmp"
	"slices"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/protocol"
	"github.com/sengirunners/potluck/runtarget/rt"
)

// EndedWithin is how far back the view lists every ended job (up to
// MaxEndedJobs) and counts them (JobCounts.Ended).
const EndedWithin = time.Hour

// Input is what the view is joined from, each part as its owner answered it
// for the caller: nothing in it is wider than the caller may read.
type Input struct {
	Pool string
	// Machine is the pool's machine (the one answering): a binding with no
	// other host is its.
	Machine string
	Now     time.Time
	// Targets are the pool's bindings, described (GET /v0/run_targets
	// ?describe=1); only box bindings are read. Filling is that list's. Nil
	// when the list could not be read: the machines are not known then.
	Targets []computeapi.RunTargetView
	Filling bool
	// Sandboxes are the live boxes the caller may see (rt.Service.LiveBoxes);
	// nil when they could not be read.
	Sandboxes []rt.LiveBox
	// Hosts are the machines enrolled to lend to the pool, and whether each
	// is heard from now (nil: the caller is not told of a machine that lends
	// nothing now).
	Hosts map[string]bool
	// Jobs is nil when the jobs are not known.
	Jobs *JobSet
	// Unknown are the lines for parts not known ("jobs: ...").
	Unknown []string
}

// JobSet is the jobs as the runner broker answers them for the view: every
// open one (queued, running, failed) up to MaxOpenJobs, then the ended ones
// of the last EndedWithin up to MaxEndedJobs. A job's Target is the box
// binding that runs or ran it, when one of the pool's did; Size and OS are
// what its labels ask for. Join fills Machine, and Size from that box.
type JobSet struct {
	Jobs      []Job
	Truncated bool
}

// Join is the view of in. A part in does not know is left nil in the view
// (absent from its JSON, no series in its Prometheus text).
func Join(in Input) View {
	v := View{Version: Version, Pool: in.Pool, At: in.Now.UTC().Format(time.RFC3339), Filling: in.Filling, Unknown: in.Unknown}
	machinesKnown := in.Targets != nil
	machines := map[string]*Machine{}
	machine := func(name string) {
		if machinesKnown && machines[name] == nil {
			machines[name] = &Machine{Name: name, Boxes: []Box{}}
		}
	}
	boxes := map[string]Box{}         // by target
	boxMachine := map[string]string{} // by target
	refusedAt := map[string]string{}  // a machine's latest refusal's At
	for _, t := range in.Targets {
		if t.Kind != computeapi.RunTargetKindBox {
			continue
		}
		name := cmp.Or(t.Host, in.Machine)
		machine(name)
		m := machines[name]
		m.Up = true
		if m.Class == "" {
			m.Class = t.HostClass
		}
		b := Box{Target: t.Name, Why: t.Error}
		if d := t.Describe; d != nil {
			avail := d.Available
			b.Available, b.Why = &avail, d.Why
			if s := d.Size; s != nil {
				b.Size, b.OS, b.CPU, b.MemoryMB = s.Name, s.OS, s.CPU, s.MemoryMB
			}
			if s := d.Slots; s != nil {
				b.Slots = &Slots{OS: s.OS, Total: s.Total, Free: s.Free}
			}
			if h := protocol.CleanHost(d.Host); h != nil {
				if m.State == "" {
					m.State = h.State
				}
				if r := h.Refused; r != nil && r.StandsAt(in.Now) && r.At > refusedAt[name] {
					refusedAt[name] = r.At
					m.Refusing = &Refusal{Reason: r.Reason, Until: r.Until, Since: cmp.Or(r.Since, r.At), Pushed: r.Pushed}
				}
			}
		}
		m.Boxes = append(m.Boxes, b)
		boxes[t.Name], boxMachine[t.Name] = b, name
	}
	// machineOf is the machine of box binding target: as listed, else as its
	// name says (a machine that is down advertises nothing), else this one.
	machineOf := func(target string) string {
		if m, ok := boxMachine[target]; ok {
			return m
		}
		if _, m, ok := rt.SplitRemoteName(target); ok {
			return m
		}
		return in.Machine
	}
	sandbox := map[string]int{} // by handle, its index in v.Sandboxes
	if in.Sandboxes != nil {
		v.Sandboxes = []Sandbox{}
		for _, lb := range in.Sandboxes {
			h, state, started := lb.Handle, SandboxRunning, cmp.Or(lb.Handle.Started, lb.Handle.Created)
			switch {
			case lb.Starting:
				state, started = SandboxStarting, ""
			case lb.Stopped:
				state = SandboxStopped
			}
			name := machineOf(h.Target)
			machine(name)
			v.Sandboxes = append(v.Sandboxes, Sandbox{Handle: h.Handle, RequestID: h.RequestID, Target: h.Target, Machine: name,
				Size: cmp.Or(h.Size, boxes[h.Target].Size), State: state, Detail: h.State, Persist: h.Persist, Area: h.Area, Holder: h.Actor,
				Created: h.Created, ExpiresAt: h.ExpiresAt, StartedAt: started})
		}
		slices.SortStableFunc(v.Sandboxes, func(a, b Sandbox) int { return cmp.Compare(b.Created, a.Created) })
		for i, sb := range v.Sandboxes {
			if sb.Handle != "" {
				sandbox[sb.Handle] = i
			}
		}
	}
	for name, up := range in.Hosts {
		machine(name)
		if m := machines[name]; m != nil && up {
			m.Up = true
		}
	}
	if in.Jobs != nil {
		v.Jobs, v.JobCounts = []Job{}, &JobCounts{Truncated: in.Jobs.Truncated}
		endedSince := in.Now.Add(-EndedWithin).UTC().Format(time.RFC3339)
		for _, j := range in.Jobs.Jobs {
			if j.Target != "" {
				j.Machine = machineOf(j.Target)
				machine(j.Machine)
				if b, ok := boxes[j.Target]; ok && b.Size != "" {
					j.Size, j.OS = b.Size, cmp.Or(b.OS, j.OS)
				}
			}
			// The job and its box name each other only for a caller who
			// sees both.
			if i, ok := sandbox[j.Sandbox]; ok && j.Sandbox != "" {
				v.Sandboxes[i].Job = j.ID
			} else {
				j.Sandbox = ""
			}
			v.JobCounts.add(j, endedSince)
			v.Jobs = append(v.Jobs, j)
		}
	}
	if machinesKnown {
		v.Machines = []Machine{}
		for _, m := range machines {
			slices.SortFunc(m.Boxes, func(a, b Box) int { return cmp.Compare(a.Target, b.Target) })
			v.Machines = append(v.Machines, *m)
		}
		slices.SortFunc(v.Machines, func(a, b Machine) int { return cmp.Compare(a.Name, b.Name) })
	}
	return v
}

// add counts j; an ended one only when it ended at or after endedSince
// (RFC 3339), or when (a row from before ends were kept) it does not say.
func (c *JobCounts) add(j Job, endedSince string) {
	switch j.Phase {
	case JobQueued:
		c.Queued++
		if c.OldestQueuedAt == "" || j.QueuedAt < c.OldestQueuedAt {
			c.OldestQueuedAt = j.QueuedAt
		}
	case JobRunning:
		c.Running++
	case JobFailed:
		c.Failed++
	case JobEnded:
		if j.EndedAt == "" || j.EndedAt >= endedSince {
			c.Ended++
		}
	default:
		c.Unknown++
	}
}
