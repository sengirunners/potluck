package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/menubar"
	"github.com/sengirunners/potluck/protocol"
	"github.com/sengirunners/potluck/runtarget"
	"github.com/sengirunners/potluck/runtarget/rt"
	"github.com/sengirunners/potluck/vmhost"
)

// potluck host jobs reads the jobs of the box sizes in this machine's
// bindings file from their state directories, with no daemon; a relayed
// job's pool is said to be unnamed while no daemon answers, and one the
// ledger does not hold is not known: a pool this machine runs may have
// asked for it, and only the daemon can say.
func TestHostJobsReadsStateDirectories(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	pl := filepath.Join(home, ".potluck")
	t.Setenv(EnvHome, pl)
	t.Setenv("ZM_MACHINE", "jobs-test")
	if err := os.MkdirAll(pl, 0o700); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(home, "state")
	if err := os.MkdirAll(state, 0o700); err != nil {
		t.Fatal(err)
	}
	box := computeapi.HostRunTarget{RunTarget: computeapi.RunTarget{Name: "small", Driver: "potluck-driver-tart", Kind: computeapi.RunTargetKindBox, Isolation: "ephemeral",
		Images: []string{"ghcr.io/o/a@sha256:" + strings.Repeat("ab", 32)}, Config: map[string]string{"state_dir": state}}, Share: []string{"01ARZ3NDEKTSV4RRFFQ69G5FAV"}}
	other := box // a second size on the same state directory: its jobs are listed once
	other.Name = "large"
	if err := os.WriteFile(filepath.Join(pl, "run_targets.toml"), []byte(rt.EncodeHostRunTargets([]computeapi.HostRunTarget{box, other})), 0o600); err != nil {
		t.Fatal(err)
	}
	// The jobs start an hour ago, but never before local midnight: the text
	// is asked for "Today", which an hour ago is not between 00:00 and 01:00.
	// In the first minute after midnight the second job starts up to a minute
	// ahead, still today and still in the last 12 hours.
	now := time.Now()
	start := now.Add(-time.Hour)
	if y, m, d := now.Date(); start.Before(time.Date(y, m, d, 0, 0, 0, 0, now.Location())) {
		start = time.Date(y, m, d, 0, 0, 0, 0, now.Location())
	}
	start = start.UTC().Truncate(time.Second)
	var lines []byte
	for _, j := range []vmhost.Job{
		{Handle: "box:small/a", Binding: "small", Kind: "box", Size: "small", CPU: 2, Start: start, End: start.Add(30 * time.Minute), UpS: 1800, State: "released"},
		{Handle: "box:small/b", Binding: "small", Kind: "box", Size: "small", CPU: 2, Start: start.Add(time.Minute), End: start.Add(2 * time.Minute), UpS: 60, State: "expired"},
	} {
		b, _ := json.Marshal(j)
		lines = append(append(lines, b...), '\n')
	}
	if err := os.WriteFile(filepath.Join(state, "jobs.jsonl"), lines, 0o600); err != nil {
		t.Fatal(err)
	}
	led := `{"version":2,"handles":{"box:small/a":{"project":"01ARZ3NDEKTSV4RRFFQ69G5FAV","at":"` + start.Format(time.RFC3339) + `"}}}`
	if err := os.WriteFile(filepath.Join(pl, "host_handles.json"), []byte(led), 0o600); err != nil {
		t.Fatal(err)
	}

	var o, er bytes.Buffer
	if code := Run(context.Background(), []string{"--json", "host", "jobs"}, strings.NewReader(""), &o, &er); code != 0 {
		t.Fatalf("host jobs: exit %d\n%s", code, er.String())
	}
	var v menubar.JobsView
	if err := json.Unmarshal(o.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Total != 2 || v.Last12h != 2 || v.Running != 0 || v.Energy.TotalWh != 2*0.5*menubar.WattsPerCore+2*(60.0/3600)*menubar.WattsPerCore {
		t.Fatalf("view %+v", v)
	}
	if v.Jobs[0].Handle != "box:small/b" || v.Jobs[0].Pool != "not known" || v.Jobs[0].Ended != "reached its time limit" ||
		!strings.Contains(v.Jobs[1].Pool, "could not be read") || !strings.Contains(v.Note, "not running") {
		t.Errorf("jobs %+v", v.Jobs)
	}

	o.Reset()
	if code := Run(context.Background(), []string{"host", "jobs"}, strings.NewReader(""), &o, &er); code != 0 {
		t.Fatalf("host jobs: exit %d\n%s", code, er.String())
	}
	for _, want := range []string{"2 started in the last 12 hours", "Electricity, estimated", "STARTED", "reached its time limit", "Today"} {
		if !strings.Contains(o.String(), want) {
			t.Errorf("text lacks %q:\n%s", want, o.String())
		}
	}
}

// A state directory a binding spells another way (a trailing slash, a
// symlink to it) is the driver's default one: its jobs are read once, in
// host jobs and in host status's count of what runs on while the daemon is
// down (zm-crjtz).
func TestHostJobsReadEachStateDirectoryOnce(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	pl := filepath.Join(home, ".potluck")
	t.Setenv(EnvHome, pl)
	t.Setenv("ZM_MACHINE", "jobs-once-test")
	if err := os.MkdirAll(pl, 0o700); err != nil {
		t.Fatal(err)
	}
	def := filepath.Join(home, ".potluck-driver-tart")
	if err := os.MkdirAll(filepath.Join(def, "runs"), 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "link")
	if err := os.Symlink(def, link); err != nil {
		t.Fatal(err)
	}
	binding := func(name, dir string) computeapi.HostRunTarget {
		return computeapi.HostRunTarget{RunTarget: computeapi.RunTarget{Name: name, Driver: "potluck-driver-tart", Kind: computeapi.RunTargetKindBox, Isolation: "ephemeral",
			Images: []string{"ghcr.io/o/a@sha256:" + strings.Repeat("ab", 32)}, Config: map[string]string{"state_dir": dir}}, Share: []string{"01ARZ3NDEKTSV4RRFFQ69G5FAV"}}
	}
	bs := []computeapi.HostRunTarget{binding("slash", def+"/"), binding("dots", filepath.Join(def, "runs", "..")), binding("linked", link)}
	if err := os.WriteFile(filepath.Join(pl, "run_targets.toml"), []byte(rt.EncodeHostRunTargets(bs)), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-20 * time.Minute).UTC().Format(time.RFC3339)
	for _, id := range []string{"a", "b"} {
		rec := `{"ID":"` + id + `","Handle":"box:slash/` + id + `","Target":"slash","Kind":"box","State":"ready","Start":"` + start +
			`","Supervisor":` + strconv.Itoa(os.Getpid()) + `,"Config":{"cpu":"2","memory":"4096"}}`
		if err := os.WriteFile(filepath.Join(def, "runs", id+".json"), []byte(rec), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	var o, er bytes.Buffer
	if code := Run(context.Background(), []string{"--json", "host", "jobs"}, strings.NewReader(""), &o, &er); code != 0 {
		t.Fatalf("host jobs: exit %d\n%s", code, er.String())
	}
	var v menubar.JobsView
	if err := json.Unmarshal(o.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.Total != 2 || v.Running != 2 || len(v.Jobs) != 2 {
		t.Errorf("host jobs counts each job once: %+v", v)
	}

	old := hostNow
	hostNow = func(owner, deadline int) (protocol.HostStatus, error) {
		return protocol.HostStatus{Mode: protocol.HostAuto, State: protocol.HostAccepting}, nil
	}
	t.Cleanup(func() { hostNow = old })
	o.Reset()
	if code := Run(context.Background(), []string{"--json", "host", "status"}, strings.NewReader(""), &o, &er); code != 0 {
		t.Fatalf("host status: exit %d\n%s", code, er.String())
	}
	var st menubar.Status
	if err := json.Unmarshal(o.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.Lending.Jobs != 2 || st.Lending.InUse != 4 || st.Menu.Title != "2 jobs running; Potluck is off" {
		t.Errorf("host status counts each running job once: %q %+v", st.Menu.Title, st.Lending)
	}
}

// A job a pool this machine runs asked for is named for that pool from the
// pool's own handles: its acquire reaches the driver here, so the host's
// ledger, which holds relayed ones, never has it. A handle the pool does not
// hold is "this Mac" on a size this machine serves itself, and not known on
// a size only the pool has; a conformance check is one of the setup's
// (zm-crjtz).
func TestHostJobsNameAPoolThisMachineRuns(t *testing.T) {
	m := onePoolMachine(t, refPin)
	if out := m.ok(t, "sandbox", "create", "--ttl", "5m"); !strings.Contains(out, " ready ") {
		t.Fatalf("sandbox create:\n%s", out)
	}
	ctx := context.Background()
	c := client.NewUnix(filepath.Join(m.home, "potluck.sock"))
	var pool, binding string
	var cfg map[string]string
	if _, err := eachServed(ctx, c, false, func(p string, v computeapi.RunTargetView) {
		if v.Kind == computeapi.RunTargetKindBox && p != "" {
			pool, binding, cfg = p, v.Name, v.Config
		}
	}); err != nil || pool == "" {
		t.Fatalf("no box size of a pool this machine runs (%v)", err)
	}
	hs, err := computeclient.ListHandles(ctx, inPool(c, pool), binding, computeclient.HandleFilter{})
	if err != nil || len(hs) != 1 {
		t.Fatalf("handles of %s in %s: %v %+v", binding, pool, err, hs)
	}
	dir, err := vmhost.StateDir(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	// A size this machine serves itself, on the same state directory: the
	// daemon reads its bindings file on each list.
	hostFile := filepath.Join(m.home, runtarget.HostFile)
	var own []computeapi.HostRunTarget
	if b, err := os.ReadFile(hostFile); err == nil {
		if own, _, err = rt.ParseHostRunTargets(string(b)); err != nil {
			t.Fatal(err)
		}
	}
	ps, err := c.LocalProjects(ctx)
	if err != nil || len(ps) != 1 {
		t.Fatalf("pools: %v %+v", err, ps)
	}
	own = append(own, computeapi.HostRunTarget{RunTarget: computeapi.RunTarget{Name: "mine", Driver: "potluck-driver-tart", Kind: computeapi.RunTargetKindBox,
		Isolation: "ephemeral", Images: []string{"ghcr.io/o/a@sha256:" + strings.Repeat("ab", 32)}, Config: map[string]string{"state_dir": dir}},
		Share: []string{ps[0].ID}})
	if err := os.WriteFile(hostFile, []byte(rt.EncodeHostRunTargets(own)), 0o600); err != nil {
		t.Fatal(err)
	}
	start := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	var lines []byte
	for _, j := range []vmhost.Job{
		{Handle: hs[0].Handle, Binding: binding, Kind: "box", CPU: 1, Start: start, End: start.Add(time.Minute), UpS: 60, State: "released"},
		{Handle: "box:" + binding + "/here", Binding: binding, Kind: "box", CPU: 1, Start: start, End: start.Add(time.Minute), UpS: 60, State: "released"},
		{Handle: "box:mine/here", Binding: "mine", Kind: "box", CPU: 1, Start: start, End: start.Add(time.Minute), UpS: 60, State: "released"},
		{Handle: "box:" + protocol.ConformanceTarget + "/check", Binding: protocol.ConformanceTarget, Kind: "box", CPU: 1,
			Start: start.AddDate(0, -3, 0), End: start.AddDate(0, -3, 0).Add(time.Minute), UpS: 60, State: "released"},
	} {
		b, _ := json.Marshal(j)
		lines = append(append(lines, b...), '\n')
	}
	if err := os.WriteFile(filepath.Join(dir, "jobs.jsonl"), lines, 0o600); err != nil {
		t.Fatal(err)
	}
	var v menubar.JobsView
	if err := json.Unmarshal([]byte(m.ok(t, "--json", "host", "jobs")), &v); err != nil {
		t.Fatal(err)
	}
	pools := map[string]string{}
	for _, j := range v.Jobs {
		pools[j.Handle] = j.Pool
	}
	if pools[hs[0].Handle] != pool || pools["box:"+binding+"/here"] != "not known" || pools["box:mine/here"] != "this Mac" || pools["box:"+protocol.ConformanceTarget+"/check"] != "a setup check" {
		t.Errorf("pools %q (want %s for %s), note %q", pools, pool, hs[0].Handle, v.Note)
	}
}

// A pool's list that holds only its newest handles says from when it holds
// them all; a whole list bounds nothing, and an unreadable time is not known.
func TestListedSince(t *testing.T) {
	hs := func(truncated bool, created ...string) computeapi.RunTargetHandles {
		l := computeapi.RunTargetHandles{Truncated: truncated}
		for _, c := range created {
			l.Handles = append(l.Handles, computeapi.RunTargetHandle{Handle: "box:s/" + c, Created: c})
		}
		return l
	}
	want := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		l    computeapi.RunTargetHandles
		at   time.Time
		ok   bool
	}{
		{"the newest only", hs(true, "2026-12-02T08:00:00.5Z", "2026-12-01T08:00:00Z"), want, true},
		{"every handle", hs(false, "2026-12-02T08:00:00Z", "2026-12-01T08:00:00Z"), time.Time{}, true},
		{"none", hs(true), time.Time{}, true},
		{"an unreadable time", hs(true, "2026-12-02T08:00:00Z", "yesterday"), time.Time{}, false},
	} {
		if at, ok := listedSince(c.l); !at.Equal(c.at) || ok != c.ok {
			t.Errorf("%s: %v %t, want %v %t", c.name, at, ok, c.at, c.ok)
		}
	}
}
