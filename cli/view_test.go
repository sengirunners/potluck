package cli

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/tailnet/tailnettest"
	"github.com/sengirunners/potluck/poolview"
)

// A member's machine reads a pool's view through the machine that runs the
// pool, which answers from its own services with the member's rights: the
// whole pool's member sees its jobs, an area's member whose area has no
// linked account is told the jobs are not known, and neither sees the
// member machine's own pool.
func TestViewReadsThePoolThroughItsMachine(t *testing.T) {
	ctx := context.Background()
	tn := tailnettest.New()
	mini := startMachine(t, tn, "mini", "judy@example.com")
	laptop := startMachine(t, tn, "laptop", "ana@example.com")
	guest := startMachine(t, tn, "guest", "carl@example.com")
	owner := brokerWith(t, mini, "shared", "", "acme/theirs")
	brokerWith(t, laptop, "home", "", "acme/mine")
	if _, err := owner.AddArea(ctx, "shared", api.AddAreaRequest{Name: "ci"}); err != nil {
		t.Fatal(err)
	}
	joinAs(t, owner, laptop, api.InviteRequest{Project: "shared", As: "ana", Role: api.RoleMember})
	joinAs(t, owner, guest, api.InviteRequest{Project: "shared", Area: "ci", As: "carl", Role: api.RoleMember})

	read := func(m *machine) poolview.View {
		t.Helper()
		var v poolview.View
		out := m.ok(t, "-P", "shared", "view", "--json")
		if err := json.Unmarshal([]byte(out), &v); err != nil {
			t.Fatalf("%s: %v\n%s", m.name, err, out)
		}
		return v
	}
	v := read(laptop)
	if v.Pool != "shared" || v.JobCounts == nil || v.JobCounts.Queued != 1 || len(v.Jobs) != 1 || v.Jobs[0].Repo != "acme/theirs" ||
		v.Machines == nil || v.Sandboxes == nil {
		t.Errorf("the pool's member, through the pool's machine: %+v", v)
	}
	g := read(guest)
	if g.Pool != "shared" || g.Jobs != nil || !slices.Contains(g.Unknown, "jobs: no GitHub account is linked to an area you read") {
		t.Errorf("an area's member: %+v", g)
	}
	for _, out := range []string{laptop.ok(t, "-P", "shared", "view", "--json"), guest.ok(t, "-P", "shared", "view", "--json")} {
		if strings.Contains(out, "acme/mine") || strings.Contains(out, `"pool": "home"`) {
			t.Errorf("the member machine's own pool in the view:\n%s", out)
		}
	}
	if text := laptop.ok(t, "-P", "shared", "view", "--format", "prometheus"); !strings.Contains(text, `potluck_pool_jobs{pool="shared",phase="queued"} 1`) {
		t.Errorf("the member's Prometheus text:\n%s", text)
	}
	if out := laptop.ok(t, "-P", "shared", "view"); !strings.Contains(out, "pool shared at ") || !strings.Contains(out, "acme/theirs") {
		t.Errorf("the member's view for a person:\n%s", out)
	}
	// This machine's own pool is read here.
	var home poolview.View
	if err := json.Unmarshal([]byte(laptop.ok(t, "-P", "home", "view", "--json")), &home); err != nil || len(home.Jobs) != 1 || home.Jobs[0].Repo != "acme/mine" {
		t.Errorf("the member machine's own pool: %+v %v", home, err)
	}
}
