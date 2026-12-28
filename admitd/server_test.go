package admitd

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"testing/fstest"
	"time"
)

// web is a controller behind its Handler.
type web struct {
	*host
	c   *Controller
	url string
}

const poolToken = "pool-secret" // newHost's

func newWeb(t *testing.T, config string) *web {
	h := newHost(t, config)
	w := &web{host: h, c: h.open()}
	srv := httptest.NewServer(w.c.Handler())
	t.Cleanup(srv.Close)
	w.url = srv.URL
	h.tick(w.c)
	return w
}

// call is one request; want is its status and a part of its body.
func (w *web) call(method, path, token, body string, code int, part string) (answer map[string]any) {
	w.t.Helper()
	req, err := http.NewRequest(method, w.url+path, strings.NewReader(body))
	if err != nil {
		w.t.Fatal(err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		w.t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != code || !strings.Contains(string(b), part) {
		w.t.Fatalf("%s %s: %d %s, want %d with %q", method, path, resp.StatusCode, b, code, part)
	}
	_ = json.Unmarshal(b, &answer)
	return answer
}

func leaseBody(run string, memGiB int) string {
	return fmt.Sprintf(`{"holder": "zm:t/%s", "memory_mib": %d, "vcpu": 2, "ttl_s": 120, "a_later_key": 1}`, run, memGiB*gib)
}

const quiet = `{"held": {"memory_mib": 0, "vcpu": 0}, "need": {"memory_mib": 0, "vcpu": 0}, "spare": {"memory_mib": 0, "vcpu": 0},
	"room": {"memory_mib": 409600, "vcpu": 80}, "grow_mib": 0}`

func TestLeasesOverHTTP(t *testing.T) {
	w := newWeb(t, memOnly)
	l := w.call("POST", "/leases", "", leaseBody("r1", 16), 201, `"expires_at"`)
	lease := "/leases/" + l["lease"].(string)
	if again := w.call("POST", "/leases", "", leaseBody("r1", 16), 200, ""); again["lease"] != l["lease"] {
		t.Fatal(again, l)
	}
	if exp, err := time.Parse(time.RFC3339, l["expires_at"].(string)); err != nil || !exp.Equal(w.now.Add(120*time.Second)) {
		t.Fatal(exp, err)
	}
	w.call("POST", lease+"/renew", "", `{"ttl_s": 120}`, 200, `{"expires_at":"`)
	w.call("POST", lease+"/renew", "", "", 200, `{"expires_at":"`)
	if a := w.call("POST", "/leases", "", leaseBody("r2", 40), 409, "share"); a["retry_s"] != 20.0 {
		t.Fatal(a)
	}

	for _, c := range []struct {
		method, path, body string
		code               int
		part               string
	}{
		{"POST", "/leases", `{"holder": "zm:t/r3", "memory_mib": 0, "vcpu": 2, "ttl_s": 120}`, 400, "must be over 0"},
		{"POST", "/leases", `{"holder": "zm:t/r3", "memory_mib": 1024, "vcpu": 1.5, "ttl_s": 120}`, 400, "not the JSON object"},
		{"POST", "/leases", `{"holder": "zm:t/r3"`, 400, "not the JSON object"},
		{"POST", "/leases", `[]`, 400, "not the JSON object"},
		{"POST", "/leases", ``, 400, "not the JSON object"},
		{"POST", "/leases", `{"holder": "` + strings.Repeat("x", maxBody) + `"}`, 413, "over 16384 bytes"},
		{"POST", lease + "/renew", `{"ttl_s": "long"}`, 400, "not the JSON object"},
		{"POST", "/leases/nothex/renew", `{}`, 404, "no such lease"},
		{"DELETE", "/leases/nothex", ``, 404, "no such lease"},
		{"POST", "/lease", leaseBody("r3", 1), 404, ""},
		{"GET", "/leases", ``, 405, ""},
	} {
		w.call(c.method, c.path, "", c.body, c.code, c.part)
	}

	w.used(75) // the mem guard takes it back
	w.now = w.now.Add(time.Second)
	w.tick(w.c)
	w.call("POST", lease+"/renew", "", `{"ttl_s": 120}`, 410, "wanted back: memory is at its limit")
	w.call("DELETE", lease, "", "", 204, "")
	w.call("DELETE", lease, "", "", 404, "")
	w.call("POST", lease+"/renew", "", `{"ttl_s": 120}`, 404, "")
	w.c.Close()
	w.call("POST", lease+"/renew", "", `{"ttl_s": 120}`, 503, "stopping")
	w.call("POST", "/leases", "", leaseBody("r1", 1), 503, "stopping")
}

// A page of another site, open in a browser on this host, gets nothing even
// where no token is needed.
func TestAWebPageGetsNoLease(t *testing.T) {
	w := newWeb(t, memOnly)
	req, _ := http.NewRequest("POST", w.url+"/leases", strings.NewReader(leaseBody("r1", 1)))
	req.Header.Set("Origin", "https://example.com")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 || len(w.c.state.Leases) != 0 {
		t.Fatal(resp.Status, w.c.state.Leases)
	}
}

// Nor does a site whose own name points at this host. With a lease token a
// host name is fine.
func TestHostNames(t *testing.T) {
	call := func(w *web, host, token string) int {
		req, _ := http.NewRequest("GET", w.url+"/status", nil)
		req.Host = host
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	open := newWeb(t, memOnly)
	for host, want := range map[string]int{"127.0.0.1:9000": 200, "127.0.0.1": 200, "[::1]:9000": 200, "[::1]": 200, "localhost:9000": 200, "LocalHost": 200,
		"example.com:9000": 403, "example.com": 403, "localhost.example.com:9000": 403, "127.0.0.1.example.com": 403} {
		if got := call(open, host, ""); got != want {
			t.Errorf("Host %s: %d, want %d", host, got, want)
		}
	}
	guarded, _, _ := twoTenants(t)
	if got := call(guarded, "ci-host.example.com:9000", "lease-secret"); got != 200 {
		t.Error("with the token:", got)
	}
}

// twoTenants is memOnly with a lease token and a second tenant, whose files
// are beside the first's.
func twoTenants(t *testing.T) (w *web, leaseToken, otherToken string) {
	h := newHost(t, memOnly)
	leaseToken, otherToken = h.poolToken+"-lease", h.poolToken+"-other"
	h.write(leaseToken, "lease-secret\n")
	h.write(otherToken, "other-secret")
	config := strings.Replace(memOnly, `addr = "127.0.0.1:9000"`, `addr = "127.0.0.1:9000"`+"\ntoken_file = \""+leaseToken+`"`, 1)
	config = strings.Replace(config, "[reclaim]", "[[tenant]]\nname = \"other\"\ntoken_file = \""+otherToken+"\"\nmax_age_s = 10\n[reclaim]", 1)
	h.write(h.opts.ConfigFile, config)
	w = &web{host: h, c: h.open()}
	srv := httptest.NewServer(w.c.Handler())
	t.Cleanup(srv.Close)
	w.url = srv.URL
	return w, leaseToken, otherToken
}

func TestTokens(t *testing.T) {
	w, leaseFile, otherFile := twoTenants(t)
	const bearer = "a valid bearer token is required"
	for _, token := range []string{"", "wrong", "lease-secre", "lease-secret2", poolToken, "other-secret"} {
		w.call("POST", "/leases", token, leaseBody("r1", 1), 401, bearer)
		w.call("POST", "/leases/x/renew", token, "", 401, bearer)
		w.call("DELETE", "/leases/x", token, "", 401, bearer)
		w.call("GET", "/status", token, "", 401, bearer)
	}
	for _, token := range []string{"", "wrong", "lease-secret"} {
		w.call("PUT", "/statement", token, quiet, 401, bearer)
	}
	w.call("POST", "/leases", "lease-secret", leaseBody("r1", 1), 409, "starting")

	// Each tenant's statement is its own: one says nothing for the other.
	needs := strings.Replace(quiet, `"held": {"memory_mib": 0`, `"held": {"memory_mib": 7`, 1)
	w.call("PUT", "/statement", "other-secret", needs, 200, "held")
	if err := w.c.Tick(); err != nil {
		t.Fatal(err)
	}
	w.call("POST", "/leases", "lease-secret", leaseBody("r1", 1), 409, "the pool has not said lately")
	w.call("PUT", "/statement", poolToken, quiet, 200, "held")
	if err := w.c.Tick(); err != nil {
		t.Fatal(err)
	}
	r1 := w.call("POST", "/leases", "lease-secret", leaseBody("r1", 1), 201, "")
	st := w.c.Status()
	if st.Tenants[0].Held.MemoryMiB != 0 || st.Tenants[1].Held.MemoryMiB != 7 {
		t.Fatalf("%+v", st.Tenants)
	}

	// A new token takes the old one's place without a restart; one that
	// cannot be read, or is another's, leaves the old ones good and lets no
	// new lease out.
	w.write(leaseFile, "new-secret")
	if err := w.c.Reload(); err != nil {
		t.Fatal(err)
	}
	renew := "/leases/" + r1["lease"].(string) + "/renew"
	w.call("POST", renew, "lease-secret", "", 401, bearer)
	w.call("POST", renew, "new-secret", "", 200, "")
	for _, bad := range []struct{ token, why string }{{"other-secret", "each needs its own"}, {" \n", "must hold one token"}, {"two words", "must hold one token"}} {
		w.write(leaseFile, bad.token)
		if err := w.c.Reload(); err == nil || !strings.Contains(err.Error(), bad.why) || strings.Contains(err.Error(), "secret") {
			t.Errorf("%q: %v", bad.token, err)
		}
		w.call("POST", renew, "new-secret", "", 200, "")
		w.call("POST", "/leases", "new-secret", leaseBody("r2", 1), 409, "config does not load")
	}
	w.write(leaseFile, "new-secret")
	if err := os.Chmod(otherFile, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := w.c.Reload(); err == nil || !strings.Contains(err.Error(), "must be 0600") {
		t.Error(err)
	}
	if log := strings.Join(w.log, "\n"); strings.Contains(log, "secret") {
		t.Error("a token is in the log:", log)
	}
}

func TestStatement(t *testing.T) {
	w := newWeb(t, strings.Replace(memOnly, "protected", "", 1)+"reserve_mem_mib = 8192\nreserve_vcpu = 4\n")
	w.call("POST", "/leases", "", leaseBody("r1", 16), 201, "")
	w.usage = []Box{{Run: "r1", Limits: Amount{16 * gib, 2}, UsedMiB: 6 * gib}, {Run: "r2", Limits: Amount{4 * gib, 1}}}
	w.tick(w.c)
	got := w.call("PUT", "/statement", poolToken, quiet, 200, "")
	got["listed_at"] = got["listed_at"] != nil
	want := map[string]any{"held": map[string]any{"memory_mib": 20480.0, "vcpu": 3.0}, "reserve": map[string]any{"memory_mib": 8192.0, "vcpu": 4.0},
		"grow_mib": 14336.0, "listed_at": true}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("got  %v\nwant %v", got, want)
	}
	for _, c := range []struct{ line, by, why string }{
		{`, "grow_mib": 0`, ``, "grow_mib is required"},
		{`"need": {"memory_mib": 0, "vcpu": 0}, `, ``, "need.memory_mib is required"},
		{`"grow_mib": 0`, `"grow_mb": 0`, "grow_mb"},
		{`"grow_mib": 0`, `"grow_mib": -1`, "grow_mib must be 0 to"},
		{`"room": {"memory_mib": 409600`, `"room": {"memory_mib": 9999999999`, "room.memory_mib must be 0 to"},
		{`"grow_mib": 0}`, `"grow_mib": 0} {}`, "more than one JSON value"},
		{`"grow_mib": 0`, `"grow_mib": 0, "tenant": "other"`, "tenant"},
		{`"grow_mib": 0`, `"grow_mib": 0, "pause": " "`, "pause must be the reason"},
		{`"grow_mib": 0`, `"grow_mib": 0, "pause": "\u200b"`, "pause must be the reason"},
		{`"grow_mib": 0`, `"grow_mib": 0, "pause": "\u2800"`, "pause must be the reason"},
		{`"grow_mib": 0`, `"grow_mib": 0, "pause": "a\nb"`, "pause must be the reason"},
		{`"grow_mib": 0`, `"grow_mib": 0, "pause": "a\u2028b"`, "pause must be the reason"},
		{`"grow_mib": 0`, `"grow_mib": 0, "pause": "` + strings.Repeat("a", maxPause+1) + `"`, "pause must be the reason"},
	} {
		w.call("PUT", "/statement", poolToken, set(t, quiet, c.line, c.by), 400, c.why)
	}
	if st := w.c.Status(); st.Tenants[0].Room.MemoryMiB != 409600 {
		t.Fatal("a refused statement counts:", st.Tenants)
	}

	// A pause shows until the next statement without one.
	since := w.now
	w.call("PUT", "/statement", poolToken, set(t, quiet, `"grow_mib": 0`, `"grow_mib": 0, "pause": "some are starting"`), 200, "")
	w.now = w.now.Add(time.Second)
	w.call("PUT", "/statement", poolToken, set(t, quiet, `"grow_mib": 0`, `"grow_mib": 0, "pause": "many \u200bare starting"`), 200, "")
	w.call("POST", "/leases", "", leaseBody("r3", 1), 409, "the pool wants no new box started now: many are starting")
	if x := w.c.Status().Tenants[0]; x.Pause != "many are starting" || !x.PausedSince.Equal(since) {
		t.Fatalf("%+v", x)
	}
	w.call("PUT", "/statement", poolToken, quiet, 200, "")
	if x := w.c.Status().Tenants[0]; x.Pause != "" || !x.PausedSince.IsZero() {
		t.Fatalf("%+v", x)
	}

	// What it needs is acted on at the next look, and is stale after its age.
	w.call("PUT", "/statement", poolToken, set(t, quiet, `"need": {"memory_mib": 0`, `"need": {"memory_mib": 55296`), 200, "")
	if err := w.c.Tick(); err != nil {
		t.Fatal(err)
	}
	if l := w.c.Status().Leases[0]; l.WantedFor != "the pool needs this host's room" {
		t.Fatalf("%+v", l)
	}
	w.call("PUT", "/statement", poolToken, quiet, 200, "")
	for range 2 {
		if err := w.c.Tick(); err != nil {
			t.Fatal(err)
		}
		w.now = w.now.Add(11 * time.Second)
	}
	if err := w.c.Tick(); err != nil {
		t.Fatal(err)
	}
	w.call("POST", "/leases", "", leaseBody("r3", 1), 409, "the pool has not said lately")
	if x := w.c.Status().Tenants[0]; x.Fresh || x.StatedAt.IsZero() {
		t.Fatalf("%+v", x)
	}
}

// A changed file is taken once it stands still, and a change that takes a
// restart is no config until there is one.
func TestPoll(t *testing.T) {
	w := newWeb(t, memOnly)
	sha := w.c.Status().Config.SHA256
	changed := strings.Replace(memOnly, "share_mem_pct = 50", "share_mem_pct = 40", 1)
	guards := strings.Index(changed, "[[guard]]")
	w.write(w.opts.ConfigFile, changed[:guards]+changed[strings.Index(changed, "[boxes]"):strings.Index(changed, "gap_mem_mib")]) // whole, without its guards and tenant
	w.c.Poll()
	w.write(w.opts.ConfigFile, changed)
	w.c.Poll()
	if st := w.c.Status(); st.Config.SHA256 != sha || st.Config.Error != "" || len(st.Guards) != 1 {
		t.Fatalf("a file still being written is in effect: %+v", st)
	}
	w.c.Poll()
	st := w.c.Status()
	if st.Config.SHA256 == sha || st.Boxes.Share.MemoryMiB != 40*gib {
		t.Fatalf("%+v", st)
	}
	log := len(w.log)
	w.write(w.opts.ConfigFile, strings.Replace(changed, "127.0.0.1:9000", "127.0.0.1:9001", 1))
	for range 4 {
		w.c.Poll()
	}
	if now := w.c.Status(); now.Config.SHA256 != st.Config.SHA256 || !strings.Contains(now.Config.Error, "listen.addr changed, which takes a restart") {
		t.Fatalf("%+v", now.Config)
	}
	if len(w.log) != log+1 {
		t.Fatalf("a bad config is logged at every look: %q", w.log[log:])
	}
	w.call("POST", "/leases", "", leaseBody("r1", 1), 409, "config does not load")
	w.write(w.opts.ConfigFile, changed)
	w.c.Poll()
	w.c.Poll()
	w.call("POST", "/leases", "", leaseBody("r1", 1), 201, "")

	w.write(w.poolToken, "new-secret") // a token file alone
	w.c.Poll()
	w.c.Poll()
	w.call("PUT", "/statement", poolToken, quiet, 401, "")
	w.call("PUT", "/statement", "new-secret", quiet, 200, "")
}

func TestStatus(t *testing.T) {
	w := newWeb(t, memOnly)
	w.call("POST", "/leases", "", leaseBody("r1", 16), 201, "")
	w.call("POST", "/leases", "", leaseBody("r2", 40), 409, "")
	w.used(75)
	w.tick(w.c)
	s := w.call("GET", "/status", "", "", 200, "")
	b, _ := json.Marshal(s)
	for _, part := range []string{`"last_refusal":{"at":`, `"holder":"zm:t/r2"`, `"status":409`, `"wanted_for":"memory is at its limit of 69.5%"`,
		`"guard":"mem","reading":75,"reopen":64.5,"state":"closed"`, `"name":"the pool"`, `"fresh":true`, `"cooldown_s":300`, `"sha256":"`,
		`"share":{"memory_mib":51200,"vcpu":20}`, `"held":{"memory_mib":16384,"vcpu":2}`} {
		if !strings.Contains(string(b), part) {
			t.Errorf("no %s in %s", part, b)
		}
	}
	if strings.Contains(string(b), poolToken) {
		t.Error("a token is in the status")
	}
}

func TestCheck(t *testing.T) {
	h := newHost(t, memOnly)
	e := newEngine(t)
	at := Host{Root: h.opts.Root, Cgroups: e.opts.Cgroups, Engine: e.opts.Engine}
	root := h.opts.Root.(fstest.MapFS)
	root["proc/meminfo"] = &fstest.MapFile{Data: []byte("MemTotal: 104857600 kB\nMemAvailable: 94371840 kB\n")}
	root["proc/stat"] = &fstest.MapFile{Data: []byte("cpu  1 1 1 1 1 1 1 1\ncpu0 1\ncpu1 1\n")}
	check := func(want ...string) {
		t.Helper()
		got := Check(at, h.opts.ConfigFile)
		if len(got) != len(want) {
			t.Fatalf("%q, want %q", got, want)
		}
		for i := range want {
			if !strings.Contains(got[i], want[i]) || strings.Contains(got[i], "\n") {
				t.Errorf("%q, want %q", got[i], want[i])
			}
		}
	}
	check()
	if _, err := os.Stat(h.leaseFile); !os.IsNotExist(err) {
		t.Error("a check made the lease file")
	}
	if _, err := os.Stat(h.leaseFile + ".lock"); !os.IsNotExist(err) {
		t.Error("a check took the lock")
	}

	h.write(h.leaseFile, "{")
	h.write(h.poolToken, "")
	e.set(func() { e.bodies[listPath] = "500" })
	h.write(h.opts.ConfigFile, strings.Replace(strings.Replace(memOnly, "gap_mem_mib = 500", "gap_mem_mib = 60000", 1),
		"[[tenant]]", "[[guard]]\nname = \"net\"\ninterface = \"net0\"\nclose = 9\nreopen = 8\n[[tenant]]", 1)+"")
	check("window: required")
	h.write(h.opts.ConfigFile, strings.Replace(strings.Replace(memOnly, "gap_mem_mib = 500", "gap_mem_mib = 60000", 1),
		"[[tenant]]", "[[guard]]\nname = \"cpu_pressure\"\nclose = 9\nreopen = 8\n[[tenant]]", 1))
	check("must hold one token", "is no lease file", "gap_mem_mib 60000 is not under", `guard "cpu_pressure" cannot be read here`, "the boxes cannot be listed")
	h.write(h.opts.ConfigFile, "[listen]\nadr = 1\n[boxes]\nshare_mem_pct = 101\n")
	if got := Check(at, h.opts.ConfigFile); len(got) < 10 {
		t.Errorf("one line for each problem: %q", got)
	}
}
