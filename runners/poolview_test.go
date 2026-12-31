package runners_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/poolview"
)

// memberOf is a client of the pool as a member of area.
func (f *fixture) memberOf(t *testing.T, as, area string) *client.Client {
	t.Helper()
	tok, err := f.owner.MintToken(context.Background(), api.MintTokenRequest{As: as, Project: "pool", Area: area, Role: "member"})
	if err != nil {
		t.Fatal(err)
	}
	c := client.WithHandler(f.dm.Handler)
	c.Token, c.Project, c.ProjectFrom = tok.Secret, "pool", "flag"
	return c
}

// view is GET /v0/pool/view as c.
func view(t *testing.T, c *client.Client) poolview.View {
	t.Helper()
	var v poolview.View
	if err := c.Do(context.Background(), "GET", poolview.Path, nil, &v); err != nil {
		t.Fatalf("view: %v", err)
	}
	return v
}

// promText is the view as Prometheus text, as c.
func promText(t *testing.T, c *client.Client) string {
	t.Helper()
	resp, err := c.Stream(context.Background(), "GET", poolview.Path+"?format=prometheus", nil)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain; version=0.0.4") {
		t.Fatalf("prometheus: %d %s %s", resp.StatusCode, resp.Header.Get("Content-Type"), b)
	}
	return string(b)
}

// served is c over HTTP: the in-process client answers a stream only once it
// ends.
func served(t *testing.T, h http.Handler, c *client.Client) *client.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	r := client.NewRemote(srv.URL, nil)
	r.Token, r.Project, r.ProjectFrom = c.Token, c.Project, c.ProjectFrom
	return r
}

// phaseEvents collects the job phase events c receives until ctx ends: seen
// is how many so far, all waits for the end.
func phaseEvents(ctx context.Context, c *client.Client) (seen func() int, all func() []poolview.JobPhase) {
	var mu sync.Mutex
	var got []poolview.JobPhase
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = c.Events(ctx, api.EventQuery{Types: poolview.EventJobPhase, Project: "pool"}, func(e api.Event) error {
			var p poolview.JobPhase
			_ = json.Unmarshal(e.Data, &p)
			mu.Lock()
			got = append(got, p)
			mu.Unlock()
			return nil
		})
	}()
	seen = func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(got)
	}
	return seen, func() []poolview.JobPhase {
		<-done
		mu.Lock()
		defer mu.Unlock()
		return got
	}
}

// The pool view joins the pool's machine, its boxes and the broker's jobs;
// a member of another area learns nothing of an area's jobs through the
// view, its Prometheus text or the phase event, and a member sees only the
// sandboxes they hold.
func TestPoolViewKeepsAreas(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	for _, a := range []string{"a", "b"} {
		if _, err := f.owner.AddArea(ctx, "pool", api.AddAreaRequest{Name: a}); err != nil {
			t.Fatal(err)
		}
	}
	var start struct {
		URL string `json:"authorize_url"`
	}
	if err := f.owner.Do(ctx, "POST", "/v0/runners/links", map[string]any{"installation_id": inst, "area": "a"}, &start); err != nil {
		t.Fatal(err)
	}
	if w := f.linkAs(t, start.URL, "good"); w.Code != http.StatusOK {
		t.Fatalf("link in area a: %d %s", w.Code, w.Body)
	}
	if _, err := f.allow("acme/app", false); err != nil {
		t.Fatal(err)
	}
	ann, bo := f.memberOf(t, "ann", "a"), f.memberOf(t, "bo", "b")

	evctx, cancel := context.WithCancel(ctx)
	defer cancel()
	annSeen, annEvents := phaseEvents(evctx, served(t, f.dm.Handler, ann))
	_, boEvents := phaseEvents(evctx, served(t, f.dm.Handler, bo))
	ownerSeen, ownerEvents := phaseEvents(evctx, served(t, f.dm.SocketHandler(), f.owner))
	time.Sleep(300 * time.Millisecond) // the streams subscribe
	f.svc.NotePhases(ctx)              // the first read learns, telling nothing

	f.deliver(t, "workflow_job", jobEvent("queued", 9301, 931, "acme/app", true, "self-hosted", "sengi"))
	eventuallyBox(t, "served", func() bool { return f.jobs(t)[9301].State == "serving" && f.svc.Undone(ctx) == 0 })
	f.svc.NotePhases(ctx)
	f.svc.NotePhases(ctx) // read again, nothing changed: no second event

	v := view(t, f.owner)
	if len(v.Machines) != 1 || v.Machines[0].Name != "mini" || !v.Machines[0].Up || len(v.Machines[0].Boxes) != 1 ||
		v.Machines[0].Boxes[0].Target != "small" || v.Machines[0].Boxes[0].Size != "small" {
		t.Errorf("machines: %+v", v.Machines)
	}
	if v.JobCounts == nil || v.JobCounts.Queued != 1 || len(v.Jobs) != 1 || v.Jobs[0].ID != 9301 || v.Jobs[0].Area != "a" ||
		v.Jobs[0].Phase != poolview.JobQueued || v.Jobs[0].State != "serving" || v.Jobs[0].Machine != "" || v.Jobs[0].Size != "small" {
		t.Errorf("the owner's jobs: %+v %+v", v.Jobs, v.JobCounts)
	}
	if len(v.Sandboxes) != 1 || v.Sandboxes[0].Target != "small" || v.Sandboxes[0].Machine != "mini" || v.Sandboxes[0].Area != "a" {
		t.Errorf("the owner sees the job's box: %+v", v.Sandboxes)
	}
	// The job and the box that boots for it name each other, for a caller
	// who sees both.
	if len(v.Sandboxes) == 1 && (v.Sandboxes[0].Job != 9301 || v.Sandboxes[0].Handle == "" || v.Jobs[0].Sandbox != v.Sandboxes[0].Handle) {
		t.Errorf("the job's box: %+v, the job's sandbox %q", v.Sandboxes[0], v.Jobs[0].Sandbox)
	}
	if a := view(t, ann); len(a.Jobs) != 1 || a.Jobs[0].ID != 9301 || len(a.Sandboxes) != 0 || a.Jobs[0].Sandbox != "" {
		t.Errorf("area a's member: jobs %+v, sandboxes %+v (another holder's)", a.Jobs, a.Sandboxes)
	}
	b := view(t, bo)
	if b.Jobs != nil || b.JobCounts != nil || len(b.Sandboxes) != 0 || len(b.Unknown) != 1 ||
		b.Unknown[0] != "jobs: no GitHub account is linked to an area you read" {
		t.Errorf("area b's member: %+v", b)
	}
	raw, _ := json.Marshal(b)
	if strings.Contains(string(raw), "9301") || strings.Contains(string(raw), "acme") {
		t.Errorf("area b's view names area a's job: %s", raw)
	}
	if text := promText(t, bo); strings.Contains(text, "potluck_pool_jobs{") || !strings.Contains(text, `potluck_pool_unknown{pool="pool",part="jobs"} 1`) {
		t.Errorf("area b's Prometheus text:\n%s", text)
	}
	if text := promText(t, ann); !strings.Contains(text, `potluck_pool_jobs{pool="pool",phase="queued"} 1`) {
		t.Errorf("area a's Prometheus text:\n%s", text)
	}
	if err := f.owner.Do(ctx, "GET", poolview.Path+"?format=yaml", nil, nil); !api.IsCode(err, api.CodeBadRequest) {
		t.Errorf("an unknown format: %v", err)
	}

	eventuallyBox(t, "the event heard", func() bool { return annSeen() > 0 && ownerSeen() > 0 })
	cancel()
	want := poolview.JobPhase{Pool: "pool", Job: 9301, Repo: "acme/app", From: "", Phase: poolview.JobQueued}
	if got := annEvents(); len(got) != 1 || got[0] != want {
		t.Errorf("area a's member's phase events: %+v, want one %+v", got, want)
	}
	if got := ownerEvents(); len(got) != 1 || got[0] != want {
		t.Errorf("the owner's phase events: %+v", got)
	}
	if got := boEvents(); len(got) != 0 {
		t.Errorf("area b's member heard of area a's job: %+v", got)
	}
}
