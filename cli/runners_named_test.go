package cli

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/tailnet/tailnettest"
)

// brokerWith turns m's broker on for a new pool, with one linked account and
// one waiting job of repo in area.
func brokerWith(t *testing.T, m *machine, pool, area, repo string) *client.Client {
	t.Helper()
	m.ok(t, "create", pool)
	p, ok := m.dm.Deps.Projects.Lookup(pool)
	if !ok {
		t.Fatalf("no project %s after create", pool)
	}
	m.ok(t, "runners", "setup", pool, "--url", "https://"+pool+".example")
	db := m.dm.Deps.Store.Registry()
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{`INSERT INTO runners_links (installation,account,account_type,project,area,linked_by,token_id,created) VALUES (7,'acme','Organization',?,?,'judy','test',1)`, []any{p.ID, area}},
		{`INSERT INTO runners_repos (repo,repo_id,installation,by,created) VALUES (?,1,7,'judy',1)`, []any{repo}},
		{`INSERT INTO runners_jobs (job,installation,repo,run,labels,state,why,created,updated) VALUES (9,7,?,8,'[]','waiting',?,1,2)`, []any{repo, "waits at " + pool}},
	} {
		if _, err := db.Exec(q.sql, q.args...); err != nil {
			t.Fatal(err)
		}
	}
	return client.NewUnix(m.dm.Deps.Config.SocketPath())
}

func joinAs(t *testing.T, owner *client.Client, m *machine, req api.InviteRequest) {
	t.Helper()
	inv, err := owner.Invite(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	m.ok(t, "join", inv.Code)
}

// refused runs a command that must fail, print nothing on stdout and say
// want.
func (m *machine) refused(t *testing.T, want string, args ...string) {
	t.Helper()
	o, e, code := m.run(t, args...)
	if code == 0 || o != "" || !strings.Contains(e, want) {
		t.Errorf("%s: potluck %s: exit %d, want a refusal saying %q\nstdout:\n%s\nstderr:\n%s", m.name, strings.Join(args, " "), code, want, o, e)
	}
}

// With --pool, runners jobs and ls read the broker on the machine that runs
// the pool; without it, this machine's own, wherever they are run.
func TestRunnersReadTheNamedPoolsBroker(t *testing.T) {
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
	mini.ok(t, "create", "quiet")
	joinAs(t, owner, laptop, api.InviteRequest{Project: "shared", As: "ana", Role: api.RoleMember})
	joinAs(t, owner, laptop, api.InviteRequest{Project: "quiet", As: "ana", Role: api.RoleMember})
	joinAs(t, owner, guest, api.InviteRequest{Project: "shared", Area: "ci", As: "carl", Role: api.RoleMember})
	if _, err := client.NewUnix(laptop.dm.Deps.Config.SocketPath()).CreateProject(ctx, api.NewProjectRequest{Slug: "side"}); err != nil {
		t.Fatal(err)
	}

	has := func(out string, want, not []string) {
		t.Helper()
		for _, w := range want {
			if !strings.Contains(out, w) {
				t.Errorf("lacks %q:\n%s", w, out)
			}
		}
		for _, w := range not {
			if strings.Contains(out, w) {
				t.Errorf("shows %q:\n%s", w, out)
			}
		}
	}
	theirs, mine := []string{"acme/theirs"}, []string{"acme/mine"}

	// A member of the whole pool: its rows, under its name. An area named
	// with it hides nothing (the link is the whole pool's).
	for _, name := range []string{"shared", "shared/ci"} {
		has(laptop.ok(t, "-P", name, "runners", "jobs"), []string{"pool shared\n", "acme/theirs", "waits at shared"}, mine)
		has(laptop.ok(t, "-P", name, "runners", "jobs", "--json"), []string{`"pool": "shared"`, "acme/theirs"}, mine)
	}
	has(laptop.ok(t, "-P", "shared", "runners", "repos"), []string{"pool shared\n", "acme/theirs"}, mine)
	has(laptop.ok(t, "-P", "shared", "runners", "repos", "--json"), []string{`"pool": "shared"`, "acme/theirs"}, mine)
	has(laptop.ok(t, "runners", "repos"), mine, []string{"acme/theirs", "pool home"})
	has(laptop.ok(t, "-P", "shared", "runners", "ls"), []string{"pool        shared (settings: its owner's, on the machine that runs it)", "acme (organization)", "acme/theirs"},
		[]string{"acme/mine", "home", "public url", "listener"})
	has(laptop.ok(t, "-P", "shared", "runners", "ls", "--json"), []string{`"pool": "shared"`, `"setup": null`, "acme/theirs"}, []string{"acme/mine", "public_url"})

	// Naming a pool this machine runs reads its own broker, settings and all.
	has(laptop.ok(t, "-P", "home", "runners", "jobs"), []string{"pool home\n", "acme/mine"}, theirs)
	has(laptop.ok(t, "-P", "home", "runners", "ls"), []string{"pool        home (jobs ask", "public url  https://home.example", "acme/mine"}, theirs)

	// No name: this machine's broker, as before, in a joined pool's checkout
	// too, and for a client that only sends the project header.
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, ".zm"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, ".zm", "project.toml"), []byte("project = \"shared\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	has(laptop.ok(t, "runners", "jobs"), mine, []string{"acme/theirs", "pool home"})
	has(laptop.ok(t, "runners", "ls"), []string{"pool        home (jobs ask", "acme/mine"}, theirs)
	for _, from := range []string{"flag", "env"} {
		cl := client.NewUnix(laptop.dm.Deps.Config.SocketPath())
		cl.Project, cl.ProjectFrom, cl.Cwd = "shared", from, dir
		for _, path := range []string{"jobs", "links", "repos"} {
			var out map[string]any
			if err := cl.Do(ctx, "GET", "/v0/runners/"+path, nil, &out); err != nil || out["pool"] != nil {
				t.Errorf("%s with the header from %s: %v %v", path, from, out, err)
			}
		}
	}

	// Refusals: never this machine's rows instead.
	for _, verb := range []string{"jobs", "ls", "repos"} {
		laptop.refused(t, "pool quiet has no runner broker on the machine that runs it (mini)", "-P", "quiet", "runners", verb)
		laptop.refused(t, "pool side has no runner broker on the machine that runs it (laptop)", "-P", "side", "runners", verb)
		laptop.refused(t, `no project "nowhere"`, "-P", "nowhere", "runners", verb)
		laptop.refused(t, `no area "nope"`, "-P", "shared/nope", "runners", verb)
		guest.refused(t, "you may not read pool shared's runner broker", "-P", "shared", "runners", verb)
	}
	// Once an account is linked to the guest's area, its jobs are theirs to read.
	if _, err := mini.dm.Deps.Store.Registry().Exec(`UPDATE runners_links SET area = 'ci'`); err != nil {
		t.Fatal(err)
	}
	has(guest.ok(t, "-P", "shared", "runners", "jobs"), theirs, nil)
}

// A daemon that does not know a pool was named answers with its own rows,
// one with no broker with that, and one without the route with not_found: all
// are said to be old, and no row is shown.
func TestRunnersNamedPoolOnAnOlderDaemon(t *testing.T) {
	for name, serve := range map[string]http.HandlerFunc{
		"ignores the name": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"jobs":[{"job_id":1,"repo":"acme/mine"}],"links":[{"installation_id":7,"account":"acme"}]}`)
		},
		"has no broker": func(w http.ResponseWriter, _ *http.Request) {
			api.WriteError(w, api.Errorf(api.CodeUnavailable, "the runner broker is not set up on this machine").WithHint("potluck runners setup <pool>"))
		},
		"has no route": func(w http.ResponseWriter, r *http.Request) { api.WriteError(w, api.NoRoute(r.Method, r.URL.Path)) },
	} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(api.HeaderProtocol, api.Protocol)
			serve(w, r)
		}))
		for _, verb := range []string{"jobs", "ls", "repos"} {
			var out, errw bytes.Buffer
			h := remoteHost(t, srv, &out, &errw, false)
			h.Pool = func() string { return "shared" }
			if err := runCmd(h, "runners", verb); err == nil || !strings.Contains(err.Error(), "is older than this command") || out.Len() != 0 {
				t.Errorf("%s: runners %s: %v\n%s", name, verb, err, out.String())
			}
		}
		srv.Close()
	}
}
