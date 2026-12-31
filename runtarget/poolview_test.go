package runtarget_test

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/poolview"
	"github.com/sengirunners/potluck/runtarget"
)

// poolView is GET /v0/pool/view as c, its pool module's describe bound set
// to within.
func poolView(t *testing.T, rp *relayPair, c *client.Client, within time.Duration) poolview.View {
	t.Helper()
	for _, m := range rp.dm.Modules() {
		if pm, ok := m.(*poolview.Module); ok {
			pm.DescribeWithin = within
		}
	}
	var v poolview.View
	if err := c.Do(context.Background(), "GET", poolview.Path, nil, &v); err != nil {
		t.Fatalf("view: %v", err)
	}
	return v
}

// notJobs are the unknown lines but the jobs' (this daemon runs no broker).
func notJobs(unknown []string) []string {
	var out []string
	for _, u := range unknown {
		if !strings.HasPrefix(u, "jobs: ") {
			out = append(out, u)
		}
	}
	return out
}

func machineNamed(v poolview.View, name string) (poolview.Machine, bool) {
	for _, m := range v.Machines {
		if m.Name == name {
			return m, true
		}
	}
	return poolview.Machine{}, false
}

// One local driver that hangs costs the view that driver's boxes, not the
// pool's other machines: each local describe has its own bound, and the
// lender (read from its advert) is up, its enrollment read under no expired
// deadline.
func TestPoolViewASlowLocalDriverHidesNoLender(t *testing.T) {
	rp := newRelayPair(t)
	rp.svc.EnrollReading()
	ctx := context.Background()
	dir := t.TempDir()
	hang := filepath.Join(dir, "hang")
	slow := filepath.Join(dir, "zm-run-slow")
	if err := os.WriteFile(slow, []byte(fmt.Sprintf("#!/bin/sh\nif [ -e %q ]; then exec sleep 30; fi\nexec %q\n", hang, rp.drv)), 0o755); err != nil {
		t.Fatal(err)
	}
	rp.svc.SetLookPath(func(name string) (string, error) {
		if name == "slow" {
			return slow, nil
		}
		return rp.drv, nil
	})
	for _, name := range []string{"slow", "slower"} {
		if _, err := computeclient.BindRunTarget(ctx, rp.owner, computeapi.BindRunTargetRequest{Target: computeapi.RunTarget{
			Name: name, Driver: "slow", Kind: "box", Isolation: "ephemeral", Images: []string{refPin}, Config: map[string]string{"image_name": "xcode"}}}); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(hang, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	at := time.Now()
	v := poolView(t, rp, rp.owner, 700*time.Millisecond)
	if took := time.Since(at); took > 5*time.Second {
		t.Errorf("the view took %s: the two describes were not asked at once", took)
	}
	lender, ok := machineNamed(v, "lender")
	if !ok || !lender.Up || len(lender.Boxes) != 1 || lender.Boxes[0].Target != lent || lender.Boxes[0].Available == nil {
		t.Errorf("the lender behind a hanging local driver: %+v (machines %+v, unknown %v)", lender, v.Machines, v.Unknown)
	}
	mini, ok := machineNamed(v, "mini")
	if !ok || !mini.Up || len(mini.Boxes) != 2 {
		t.Fatalf("this machine: %+v", v.Machines)
	}
	for _, b := range mini.Boxes {
		if b.Available != nil || !strings.Contains(b.Why, "did not describe") {
			t.Errorf("a box whose driver hangs is not known: %+v", b)
		}
	}
	if u := notJobs(v.Unknown); len(u) != 0 {
		t.Errorf("unknown: %v", u)
	}
}

// A machine that lent to the pool is listed while it is away, down, for a
// reader of the whole pool: here a lender whose advert went stale.
func TestPoolViewListsALenderThatWentAway(t *testing.T) {
	rp := newRelayPair(t)
	if lender, ok := machineNamed(poolView(t, rp, rp.owner, time.Second), "lender"); !ok || !lender.Up {
		t.Fatalf("the lender while it beats: %+v", lender)
	}
	defer runtarget.SetAdvertStale(time.Nanosecond)()
	time.Sleep(time.Millisecond)
	v := poolView(t, rp, rp.owner, time.Second)
	if lender, ok := machineNamed(v, "lender"); !ok || lender.Up || len(lender.Boxes) != 0 {
		t.Errorf("the lender gone quiet: %+v (machines %+v)", lender, v.Machines)
	}
}

// A machine that stops lending but stays online is not down: one whose class
// the owner chose is listed up with no boxes, any other is no lender now.
func TestPoolViewAMachineThatStopsLendingIsNotDown(t *testing.T) {
	rp := newRelayPair(t)
	ctx := context.Background()
	p, err := rp.owner.GetProject(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	if err := rp.svc.Beat(ctx, p, "laptop", rp.svc.HostAdverts(ctx, rp.project)); err != nil {
		t.Fatal(err)
	}
	if m, ok := machineNamed(poolView(t, rp, rp.owner, time.Second), "laptop"); !ok || !m.Up {
		t.Fatalf("the laptop while it lends: %+v", m)
	}
	if err := rp.svc.Beat(ctx, p, "laptop", nil); err != nil {
		t.Fatal(err)
	}
	if m, ok := machineNamed(poolView(t, rp, rp.owner, time.Second), "laptop"); ok {
		t.Errorf("a machine that lends nothing now is listed: %+v", m)
	}
	if err := rp.svc.JoinReplica(ctx, rp.project, "laptop"); err != nil {
		t.Fatal(err)
	}
	if _, err := rp.dm.Deps.Store.Registry().Exec(`INSERT INTO team_machine_class (project, machine, class, node, set_by, set_at)
		VALUES (?, 'laptop', 'trusted', 'node-laptop', 'judy', 1)`, rp.project); err != nil {
		t.Fatal(err)
	}
	if m, ok := machineNamed(poolView(t, rp, rp.owner, time.Second), "laptop"); !ok || !m.Up || len(m.Boxes) != 0 {
		t.Errorf("a classed machine that is up and lends nothing: %+v (listed %v)", m, ok)
	}
}

// The 500-sandbox cut is made after the holder filter: a member is listed
// their own however many others hold, and not told how many those are.
func TestPoolViewCutsAfterTheHolderFilter(t *testing.T) {
	rp := newRelayPair(t)
	defer runtarget.SetListMaxForTest(2)()
	ctx := context.Background()
	for i := range 3 {
		rp.acquire(t, fmt.Sprintf("owner-%d", i), 300)
	}
	tok, err := rp.owner.MintToken(ctx, api.MintTokenRequest{As: "ana", Project: "acme", Role: "member"})
	if err != nil {
		t.Fatal(err)
	}
	ana := client.WithHandler(rp.dm.Handler)
	ana.Token, ana.Project, ana.ProjectFrom = tok.Secret, "acme", "flag"
	h, err := computeclient.AcquireRunTarget(ctx, ana, lent, computeapi.AcquireRunTargetRequest{RequestID: "ana-1", TTLS: 300})
	if err != nil {
		t.Fatal(err)
	}
	v := poolView(t, rp, ana, time.Second)
	if len(v.Sandboxes) != 1 || v.Sandboxes[0].Handle != h.Handle || len(notJobs(v.Unknown)) != 0 {
		t.Errorf("a member's view: sandboxes %+v, unknown %v", v.Sandboxes, v.Unknown)
	}
	o := poolView(t, rp, rp.owner, time.Second)
	if u := notJobs(o.Unknown); len(o.Sandboxes) != 2 || len(u) != 1 || !strings.HasPrefix(u[0], "sandboxes: more are live") {
		t.Errorf("the owner's view: sandboxes %d, unknown %v", len(o.Sandboxes), o.Unknown)
	}
}

// A lender's size and OS words are made one line and bounded where its
// advert is taken in, so every reader of the binding gets them so.
func TestAdvertSizeWordsAreCleaned(t *testing.T) {
	rp := newRelayPair(t)
	ctx := context.Background()
	p, err := rp.owner.GetProject(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	ads := rp.svc.HostAdverts(ctx, rp.project)
	long := strings.Repeat("x", 500)
	ads[0].Describe.Size.Name, ads[0].Describe.Size.OS = "big\n"+long, "linux\x1b[31m"+long
	ads[0].Describe.Slots = &computeapi.RunTargetSlots{OS: "mac\rOS" + long, Total: 1, Free: 1}
	if err := rp.svc.Beat(ctx, p, "other", ads); err != nil {
		t.Fatal(err)
	}
	l, err := computeclient.RunTargets(ctx, rp.owner, true)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, v := range l.Targets {
		if v.Host != "other" || v.Describe == nil {
			continue
		}
		found = true
		for _, w := range []string{v.Describe.Size.Name, v.Describe.Size.OS, v.Describe.Slots.OS} {
			if len(w) > 64 || strings.ContainsAny(w, "\n\r\x1b") {
				t.Errorf("an advert's word as listed: %q", w)
			}
		}
	}
	if !found {
		t.Fatalf("no advert of other: %+v", l.Targets)
	}
}
