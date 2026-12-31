package poolview_test

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/poolview"
	"github.com/sengirunners/potluck/protocol"
	"github.com/sengirunners/potluck/runtarget/rt"
)

var now = time.Date(2026, 12, 31, 20, 15, 0, 0, time.UTC)

func ptr[T any](v T) *T { return &v }

// example is a pool of two lenders (one refusing work, one gone quiet),
// the pool machine's own box, sandboxes and jobs: the docs' example.
func example() poolview.Input {
	refused := &protocol.HostStatus{Mode: protocol.HostAuto, State: protocol.HostAccepting, Refused: &protocol.HostRefusal{
		Reason: "no room on this host now: the owner's build runs", At: "2026-12-31T20:10:00Z", Until: "2026-12-31T20:20:00Z",
		Since: "2026-12-31T19:40:00Z", Pushed: 3}}
	box := func(name, host, class, size, os string, cpu, mem int, avail bool, why string, slots *computeapi.RunTargetSlots, h *protocol.HostStatus) computeapi.RunTargetView {
		return computeapi.RunTargetView{RunTarget: computeapi.RunTarget{Name: name, Kind: computeapi.RunTargetKindBox}, Host: host, HostClass: class,
			Describe: &computeapi.RunTargetDescribe{Available: avail, Why: why, Size: &computeapi.RunTargetSize{Name: size, OS: os, CPU: cpu, MemoryMB: mem},
				Slots: slots, Host: h}}
	}
	return poolview.Input{Pool: "bakery", Machine: "pool-mac", Now: now,
		Targets: []computeapi.RunTargetView{
			box("linux-c4m8", "pool-mac", "trusted", "c4m8", "linux", 4, 8192, true, "", &computeapi.RunTargetSlots{OS: "linux", Total: 2, Free: 1}, nil),
			box("mac-c4m8@studio", "studio", "trusted", "c4m8-mac", "macos", 4, 8192, false, "no room on this host now: the owner's build runs",
				&computeapi.RunTargetSlots{OS: "macos", Total: 2, Free: 2}, refused),
			{RunTarget: computeapi.RunTarget{Name: "db", Kind: computeapi.RunTargetKindDB}, Host: "pool-mac"},
		},
		Hosts: map[string]bool{"old-laptop": false, "studio": true},
		Sandboxes: []rt.LiveBox{
			{Handle: computeapi.RunTargetHandle{Handle: "box:linux-c4m8/01JH0000000000000000000001", Target: "linux-c4m8", Kind: "box", State: "ready",
				Area: "team", Actor: "human:alice", Size: "c4m8", Created: "2026-12-31T19:00:00Z", ExpiresAt: "2026-12-31T21:00:00Z"}},
			{Handle: computeapi.RunTargetHandle{Handle: "box:mac-c4m8@studio/01JH0000000000000000000002", Target: "mac-c4m8@studio", Kind: "box",
				State: "stopped", Area: "team", Actor: "human:bob", Persist: true, Created: "2026-12-31T18:00:00Z", ExpiresAt: "2027-01-07T18:00:00Z",
				Started: "2026-12-31T18:30:00Z"},
				Stopped: true},
			{Handle: computeapi.RunTargetHandle{Handle: "box:linux-c4m8/01JH0000000000000000000003", Target: "linux-c4m8", Kind: "box", State: "ready",
				Area: "team", Actor: "human:zm-runners", Size: "c4m8", RequestID: "3f2a9c01de-job-41", Created: "2026-12-31T20:01:30Z",
				ExpiresAt: "2026-12-31T22:01:30Z"}},
			{Handle: computeapi.RunTargetHandle{Target: "linux-c4m8", Kind: "box", State: "acquiring", Area: "team", Actor: "human:alice",
				RequestID: "8b51e0a7c2-cli-7", Created: "2026-12-31T20:14:50Z", ExpiresAt: "2026-12-31T20:24:50Z"}, Starting: true},
		},
		Jobs: &poolview.JobSet{Jobs: []poolview.Job{
			{ID: 41, Phase: poolview.JobRunning, State: "serving", Repo: "acme/app", Run: 7, Name: "test (linux)", Workflow: "CI", RunAttempt: 1,
				URL: "https://github.com/acme/app/actions/runs/7/job/41", Area: "team", Target: "linux-c4m8", Size: "", OS: "linux",
				Sandbox: "box:linux-c4m8/01JH0000000000000000000003", QueuedAt: "2026-12-31T20:01:00Z", StartedAt: "2026-12-31T20:02:00Z", RanHere: ptr(true)},
			{ID: 42, Phase: poolview.JobQueued, State: "waiting", Why: "no box took it: studio is full", Repo: "acme/app", Run: 7, Name: "test (macos)",
				Workflow: "CI", RunAttempt: 1, URL: "https://github.com/acme/app/actions/runs/7/job/42", Area: "team", Size: "c4m8-mac", OS: "macos",
				QueuedAt: "2026-12-31T20:01:00Z"},
			{ID: 39, Phase: poolview.JobFailed, State: "lost", Why: "its box on studio was lost", Repo: "acme/app", Run: 6, Name: "build",
				Workflow: "CI", RunAttempt: 1, URL: "https://github.com/acme/app/actions/runs/6/job/39", Area: "team", Size: "c4m8-mac", OS: "macos",
				QueuedAt: "2026-12-31T19:50:00Z", StartedAt: "2026-12-31T19:51:00Z", FailedAt: "2026-12-31T19:55:00Z", RanHere: ptr(true)},
			{ID: 40, Phase: poolview.JobEnded, State: "done", Repo: "acme/app", Run: 6, Name: "lint", Workflow: "CI", RunAttempt: 1,
				URL: "https://github.com/acme/app/actions/runs/6/job/40", Area: "team", Target: "mac-c4m8@studio", OS: "linux",
				QueuedAt: "2026-12-31T19:50:00Z", StartedAt: "2026-12-31T19:51:00Z", EndedAt: "2026-12-31T19:58:00Z", Conclusion: "failure", RanHere: ptr(true)},
			{ID: 30, Phase: poolview.JobEnded, State: "done", Repo: "acme/app", Run: 3, Name: "lint", Workflow: "CI", RunAttempt: 1,
				URL: "https://github.com/acme/app/actions/runs/3/job/30", Area: "team", Target: "linux-c4m8", OS: "linux",
				QueuedAt: "2026-12-31T09:00:00Z", StartedAt: "2026-12-31T09:01:00Z", EndedAt: "2026-12-31T09:04:00Z", Conclusion: "success", RanHere: ptr(true)},
		}}}
}

// The design check: what Mezze's Compute draws, field by field, is in one
// read with no string to take apart.
func TestJoinAnswersTheComputePanel(t *testing.T) {
	v := poolview.Join(example())
	names := []string{}
	for _, m := range v.Machines {
		names = append(names, m.Name)
	}
	if strings.Join(names, ",") != "old-laptop,pool-mac,studio" {
		t.Fatalf("machines %v, want old-laptop (enrolled, quiet), pool-mac, studio", names)
	}
	laptop, mac, studio := v.Machines[0], v.Machines[1], v.Machines[2]
	if laptop.Up || len(laptop.Boxes) != 0 || laptop.Refusing != nil {
		t.Errorf("a quiet machine: %+v", laptop)
	}
	if !mac.Up || len(mac.Boxes) != 1 || mac.Boxes[0].Size != "c4m8" || mac.Boxes[0].Slots.Free != 1 || *mac.Boxes[0].Available != true {
		t.Errorf("the pool's machine (a db binding is no box): %+v", mac)
	}
	r := studio.Refusing
	if !studio.Up || studio.Class != "trusted" || r == nil || r.Until != "2026-12-31T20:20:00Z" || r.Since != "2026-12-31T19:40:00Z" || r.Pushed != 3 ||
		!strings.HasPrefix(r.Reason, "no room") || studio.State != "accepting" {
		t.Errorf("a refusing machine: %+v %+v", studio, r)
	}
	if len(v.Sandboxes) != 4 {
		t.Fatalf("sandboxes %+v", v.Sandboxes)
	}
	starting, runner, s0, s1 := v.Sandboxes[0], v.Sandboxes[1], v.Sandboxes[2], v.Sandboxes[3]
	if s0.Machine != "pool-mac" || s0.State != poolview.SandboxRunning || s0.Detail != "ready" || s0.Holder != "human:alice" || s0.Area != "team" ||
		s0.ExpiresAt == "" || s0.Size != "c4m8" || s0.StartedAt != "2026-12-31T19:00:00Z" || s0.Job != 0 {
		t.Errorf("a running sandbox: %+v", s0)
	}
	if s1.Machine != "studio" || s1.State != poolview.SandboxStopped || !s1.Persist || s1.Size != "c4m8-mac" || s1.StartedAt != "2026-12-31T18:30:00Z" {
		t.Errorf("a stopped sandbox takes its size from its box, and its start from its last start: %+v", s1)
	}
	if starting.State != poolview.SandboxStarting || starting.Handle != "" || starting.RequestID != "8b51e0a7c2-cli-7" || starting.StartedAt != "" {
		t.Errorf("a starting sandbox is told apart by its request id, and has not started: %+v", starting)
	}
	if runner.Job != 41 || runner.Holder != "human:zm-runners" {
		t.Errorf("a runner's box names its job: %+v", runner)
	}
	j := map[int64]poolview.Job{}
	for _, x := range v.Jobs {
		j[x.ID] = x
	}
	if x := j[41]; x.Machine != "pool-mac" || x.Size != "c4m8" || x.Phase != poolview.JobRunning || x.URL == "" || x.StartedAt == "" ||
		x.Sandbox != runner.Handle {
		t.Errorf("a running job: %+v", x)
	}
	if x := j[42]; x.Machine != "" || x.Size != "c4m8-mac" || x.Why == "" || x.QueuedAt == "" {
		t.Errorf("a waiting job has no machine, and the size it asks for: %+v", x)
	}
	if x := j[40]; x.Machine != "studio" || x.Conclusion != "failure" || x.EndedAt == "" {
		t.Errorf("an ended job: %+v", x)
	}
	if x := j[39]; x.Phase != poolview.JobFailed || x.FailedAt != "2026-12-31T19:55:00Z" {
		t.Errorf("a failed job says when: %+v", x)
	}
	if x := j[30]; x.Machine != "pool-mac" || x.Phase != poolview.JobEnded {
		t.Errorf("a machine's older ended job: %+v", x)
	}
	// Ended counts the last hour's: not job 30, listed as its machine's.
	c := v.JobCounts
	if c == nil || c.Queued != 1 || c.Running != 1 || c.Failed != 1 || c.Ended != 1 || c.OldestQueuedAt != "2026-12-31T20:01:00Z" {
		t.Errorf("counts %+v", c)
	}
	if v.Pool != "bakery" || v.Version != 1 || v.At != "2026-12-31T20:15:00Z" || v.Unknown != nil {
		t.Errorf("view %+v", v)
	}
}

// A harness that wants "what runs on machine X" filters one read.
func TestJoinWhatRunsOnAMachine(t *testing.T) {
	v := poolview.Join(example())
	var running []string
	for _, s := range v.Sandboxes {
		if s.Machine == "pool-mac" && s.State == poolview.SandboxRunning {
			running = append(running, s.Handle)
		}
	}
	for _, j := range v.Jobs {
		if j.Machine == "pool-mac" && j.Phase == poolview.JobRunning {
			running = append(running, j.URL)
		}
	}
	if len(running) != 3 {
		t.Errorf("on pool-mac: %v", running)
	}
	// Counted once: a box that serves a listed job is the job's.
	boxes := 0
	for _, s := range v.Sandboxes {
		if s.Machine == "pool-mac" && s.Job == 0 {
			boxes++
		}
	}
	if boxes != 2 {
		t.Errorf("pool-mac's sandboxes that are no job's: %d", boxes)
	}
}

// A machine named only by what ran on it (gone quiet, not enrolled as far
// as the caller is told) is listed, down; jobs not known stay unknown, never
// an empty list; a refusal whose time has passed is not shown.
func TestJoinUnknownIsNotEmpty(t *testing.T) {
	in := example()
	in.Targets = in.Targets[:1]
	in.Hosts = nil
	in.Jobs = nil
	in.Unknown = []string{"jobs: the pool's machine runs no runner broker for it"}
	v := poolview.Join(in)
	if len(v.Machines) != 2 || v.Machines[1].Name != "studio" || v.Machines[1].Up {
		t.Errorf("machines %+v", v.Machines)
	}
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), `"jobs"`) || strings.Contains(string(b), `"job_counts"`) || !strings.Contains(string(b), `"unknown":["jobs: `) {
		t.Errorf("jobs not known: %s", b)
	}
	in = example()
	in.Now = now.Add(time.Hour)
	if v := poolview.Join(in); v.Machines[2].Refusing != nil {
		t.Errorf("a refusal past its until: %+v", v.Machines[2].Refusing)
	}
}

// A job and its box name each other only when the caller sees both: a
// job whose box the caller does not see names none, and no box names a job
// the caller does not read.
func TestJoinLinksAJobAndItsBoxOnlyWhenBothAreSeen(t *testing.T) {
	in := example()
	in.Sandboxes = slices.DeleteFunc(in.Sandboxes, func(b rt.LiveBox) bool { return b.Handle.Actor == "human:zm-runners" })
	v := poolview.Join(in)
	for _, j := range v.Jobs {
		if j.Sandbox != "" {
			t.Errorf("job %d names a box the caller does not see: %s", j.ID, j.Sandbox)
		}
	}
	in = example()
	in.Jobs = nil
	in.Unknown = []string{"jobs: no GitHub account is linked to an area you read"}
	for _, s := range poolview.Join(in).Sandboxes {
		if s.Job != 0 {
			t.Errorf("a box names job %d the caller does not read", s.Job)
		}
	}
}

// A part that could not be read is absent from the JSON and writes no
// series: never [] or 0. A part known to be empty is [] (and 0).
func TestJoinUnknownPartsAreAbsent(t *testing.T) {
	in := example()
	in.Targets, in.Sandboxes = nil, nil
	in.Unknown = []string{"machines: internal error", "sandboxes: internal error"}
	v := poolview.Join(in)
	if v.Machines != nil || v.Sandboxes != nil {
		t.Fatalf("parts not known: machines %+v sandboxes %+v", v.Machines, v.Sandboxes)
	}
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), `"machines"`) || strings.Contains(string(b), `"sandboxes"`) || !strings.Contains(string(b), `"jobs":[`) {
		t.Errorf("parts not known in the JSON: %s", b)
	}
	var back poolview.View
	if err := json.Unmarshal(b, &back); err != nil || back.Machines != nil || back.Sandboxes != nil || len(back.Jobs) != len(v.Jobs) {
		t.Errorf("read back: %+v %v", back, err)
	}
	text := prometheus(t, v)
	for _, never := range []string{"potluck_pool_machine_up{", "potluck_pool_machine_slots{", "potluck_pool_sandboxes{", "potluck_pool_machine_refusing{"} {
		if strings.Contains(text, never) {
			t.Errorf("%s written for a part not known:\n%s", never, text)
		}
	}
	for _, want := range []string{`potluck_pool_unknown{pool="bakery",part="machines"} 1`, `potluck_pool_unknown{pool="bakery",part="sandboxes"} 1`,
		`potluck_pool_machine_jobs_running{pool="bakery",machine="pool-mac"} 1`} {
		if !strings.Contains(text, want+"\n") {
			t.Errorf("no %s in:\n%s", want, text)
		}
	}

	in = example()
	in.Targets, in.Sandboxes, in.Hosts, in.Jobs = []computeapi.RunTargetView{}, []rt.LiveBox{}, nil, &poolview.JobSet{Jobs: []poolview.Job{}}
	v = poolview.Join(in)
	b, _ = json.Marshal(v)
	for _, want := range []string{`"machines":[]`, `"sandboxes":[]`, `"jobs":[]`} {
		if !strings.Contains(string(b), want) {
			t.Errorf("an empty part known: no %s in %s", want, b)
		}
	}
}

// The example JSON in docs/pool-view.md is this view: the doc and the code
// do not drift apart.
func TestDocsExampleIsTheView(t *testing.T) {
	b, err := json.MarshalIndent(poolview.Join(example()), "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	doc := readDoc(t)
	if !strings.Contains(doc, "```json\n"+string(b)+"\n```") {
		t.Errorf("docs/pool-view.md's example is not the view; it is now:\n%s", b)
	}
}
