package e2bgateway

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
)

// seen is one request the stand-in envd got.
type seen struct {
	method, uri, token, auth, body string
	enc                            string // its Accept-Encoding
	conn                           string // the connection it came on
}

// rule is what the stand-in does with one path instead of its own answer:
// answer status (0: its own), after hold is closed (nil: at once), with pad
// more bytes of headers, or with a body of fat bytes and more.
type rule struct {
	status int
	hold   chan struct{}
	pad    int
	fat    int
}

const fakeMetrics = `{"ts":1765000000,"cpu_count":2,"cpu_used_pct":12.5,"mem_total":4096,"mem_used":1024,"mem_cache":7,"disk_used":5,"disk_total":50,"cpu_possible":2}`

// fakeEnvd stands in for E2B's envd on a loopback port of this machine,
// which is where the reference driver's port channel connects. /init answers
// as envd 0.13.1 does, and like envd asks the token /init gave it of every
// route but /init, /health and /files; /process.Process/Start writes one
// line, waits for release, and writes another; /process.Process/StreamInput
// answers the body's first byte before it reads the rest; /metrics answers
// fakeMetrics; any other route answers its own method and URI.
type fakeEnvd struct {
	port    int
	release chan struct{}
	once    sync.Once

	srv    *httptest.Server
	mu     sync.Mutex
	reqs   []seen
	rules  map[string]rule
	tokens map[string]bool // those /init has given it
	shut   int             // requests it refused for their token
	conns  map[net.Conn]bool
}

func newFakeEnvd(t *testing.T) *fakeEnvd {
	t.Helper()
	f := &fakeEnvd{release: make(chan struct{}), rules: map[string]rule{}, tokens: map[string]bool{}, conns: map[net.Conn]bool{}}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// As envd: these routes ask no token, every other asks one it was given.
		f.mu.Lock()
		given := f.tokens[r.Header.Get("X-Access-Token")]
		if p := r.URL.Path; !given && p != "/init" && p != "/health" && p != "/files" {
			f.shut++
			f.mu.Unlock()
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		f.mu.Unlock()
		if r.URL.Path == "/process.Process/StreamInput" {
			_ = http.NewResponseController(w).EnableFullDuplex()
			first := make([]byte, 1)
			_, _ = io.ReadFull(r.Body, first)
			_, _ = io.WriteString(w, "got "+string(first)+"\n")
			w.(http.Flusher).Flush()
			rest, _ := io.ReadAll(r.Body)
			_, _ = io.WriteString(w, "got "+string(rest)+"\n")
			return
		}
		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, seen{r.Method, r.URL.RequestURI(), r.Header.Get("X-Access-Token"), r.Header.Get("Authorization"), string(body),
			r.Header.Get("Accept-Encoding"), r.RemoteAddr})
		rule := f.rules[r.URL.Path]
		f.mu.Unlock()
		if rule.hold != nil {
			select {
			case <-rule.hold:
			case <-r.Context().Done():
			}
		}
		if rule.pad > 0 {
			w.Header().Set("X-Pad", strings.Repeat("x", rule.pad))
		}
		if rule.fat > 0 {
			_, _ = io.WriteString(w, `{"fat":"`+strings.Repeat("x", rule.fat)+`"}`)
			return
		}
		switch {
		case r.URL.Path == "/init":
			w.Header().Set("X-Envd-Version", "0.13.1")
			if rule.status == 0 {
				rule.status = http.StatusNoContent
				var init struct{ AccessToken string }
				_ = json.Unmarshal(body, &init)
				f.mu.Lock()
				f.tokens[init.AccessToken] = true
				f.mu.Unlock()
			}
			w.WriteHeader(rule.status)
		case rule.status != 0:
			w.WriteHeader(rule.status)
			_, _ = io.WriteString(w, "{}") // as envd's errors, JSON
		default:
			f.answer(w, r)
		}
	}))
	srv.Config.ConnState = func(c net.Conn, st http.ConnState) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch st {
		case http.StateNew:
			f.conns[c] = true
		case http.StateClosed, http.StateHijacked:
			delete(f.conns, c)
		}
	}
	srv.Start()
	f.srv = srv
	t.Cleanup(srv.Close)
	t.Cleanup(f.letGo) // first, so no answer is still waiting when the server closes
	f.port = srv.Listener.Addr().(*net.TCPAddr).Port
	return f
}

// answer is the stand-in's own answer to a route that is not /init.
func (f *fakeEnvd) answer(w http.ResponseWriter, r *http.Request) {
	switch r.URL.Path {
	case "/process.Process/Start":
		_, _ = io.WriteString(w, "one\n")
		w.(http.Flusher).Flush()
		select {
		case <-f.release:
		case <-r.Context().Done():
		}
		_, _ = io.WriteString(w, "two\n")
	case "/metrics":
		_, _ = io.WriteString(w, fakeMetrics)
	default:
		_, _ = io.WriteString(w, r.Method+" "+r.URL.RequestURI())
	}
}

// letGo lets /process.Process/Start write its second line.
func (f *fakeEnvd) letGo() { f.once.Do(func() { close(f.release) }) }

func (f *fakeEnvd) seen() []seen {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]seen(nil), f.reqs...)
}

// set changes what /init answers: status (0 is envd's own 204), and hold, a
// channel /init waits on before it answers. setOn does the same for path.
func (f *fakeEnvd) set(status int, hold chan struct{}) { f.setOn("/init", status, hold) }

func (f *fakeEnvd) setOn(path string, status int, hold chan struct{}) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules[path] = rule{status: status, hold: hold}
}

// padOn has path answer with n more bytes of headers.
func (f *fakeEnvd) padOn(path string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules[path] = rule{pad: n}
}

// fatOn has path answer a JSON object of more than n bytes.
func (f *fakeEnvd) fatOn(path string, n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rules[path] = rule{fat: n}
}

// refused is how many requests the stand-in turned away for their token.
func (f *fakeEnvd) refused() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.shut
}

// closed fails unless the stand-in's connections are all closed within 15 s.
func (f *fakeEnvd) closed(t *testing.T, when string) {
	t.Helper()
	for end := time.Now().Add(15 * time.Second); f.open() != 0; time.Sleep(50 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%d connections to envd still open %s", f.open(), when)
		}
	}
}

// inits and calls are the /init requests the stand-in got, and the others.
func (f *fakeEnvd) inits() (out []seen) {
	for _, r := range f.seen() {
		if r.uri == "/init" {
			out = append(out, r)
		}
	}
	return out
}

func (f *fakeEnvd) calls() (out []seen) {
	for _, r := range f.seen() {
		if r.uri != "/init" {
			out = append(out, r)
		}
	}
	return out
}

// told fails unless every connection the stand-in got began with a POST
// /init that carried one of tokens and gave envd that token and the default
// user, and carried only that token after it.
func (f *fakeEnvd) told(t *testing.T, tokens ...string) {
	t.Helper()
	first := map[string]string{}
	for _, r := range f.seen() {
		tok, begun := first[r.conn]
		switch {
		case !begun && (r.method != "POST" || r.uri != "/init" || !slices.Contains(tokens, r.token)):
			t.Fatalf("a connection to envd began with %s %s (token %q), not /init with its sandbox's token", r.method, r.uri, r.token)
		case !begun:
			var init map[string]any
			_ = json.Unmarshal([]byte(r.body), &init)
			if init["accessToken"] != r.token || init["defaultUser"] != "box" || init["exposeLocalhostPorts"] != false {
				t.Fatalf("a connection to envd began with an /init that said %s", r.body)
			}
			first[r.conn] = r.token
		case r.uri == "/init" || r.token != tok:
			t.Fatalf("after /init a connection to envd carried %s %s with token %q, not %q", r.method, r.uri, r.token, tok)
		}
	}
}

func (f *fakeEnvd) open() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.conns)
}

// newEnvdHarness is a harness whose gateway runs with --envd, its boxes'
// envd being a fakeEnvd.
func newEnvdHarness(t *testing.T, bug string) (*harness, *fakeEnvd) {
	t.Helper()
	h := newHarnessBug(t, bug)
	f := newFakeEnvd(t)
	h.g.cfg.Envd, h.g.cfg.EnvdUser, h.g.cfg.EnvdPort = true, "box", f.port
	return h, f
}

func setVar[T any](t *testing.T, p *T, v T) {
	t.Helper()
	old := *p
	*p = v
	t.Cleanup(func() { *p = old })
}

func envdHdr(id, token string) map[string]string {
	return map[string]string{"E2b-Sandbox-Id": id, "X-Access-Token": token}
}

// TestEnvdPassThrough: with --envd a new sandbox's envd is given its token,
// default user and envs (any name envd takes) before the sandbox is handed
// out, and the sandbox says its envd's own version; an envd route reaches
// the box's envd as it was sent (body, query, the user it names) and envd's
// answer comes back. Every connection to envd begins with that /init: one
// made by a gateway started again, and one made after envd dropped the last
// (an envd that started again holds no token).
func TestEnvdPassThrough(t *testing.T) {
	h, f := newEnvdHarness(t, "")
	w := h.do(t, "POST", "/sandboxes", "", map[string]string{"X-API-Key": testKey}, []byte(`{"timeout":900,"envVars":{"lower_case":"ok","A":"1"}}`))
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	var sb map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &sb)
	id, token := sb["sandboxID"].(string), sb["envdAccessToken"].(string)
	if sb["envdVersion"] != "0.13.1" {
		t.Fatalf("envdVersion %v, want the envd's own", sb["envdVersion"])
	}
	got := f.inits()
	if len(got) == 0 {
		t.Fatalf("envd saw no /init before its sandbox was handed out: %+v", f.seen())
	}
	var init map[string]any
	_ = json.Unmarshal([]byte(got[0].body), &init)
	envs, _ := init["envVars"].(map[string]any)
	if init["accessToken"] != token || init["defaultUser"] != "box" || init["exposeLocalhostPorts"] != false ||
		len(envs) != 2 || envs["lower_case"] != "ok" || envs["A"] != "1" {
		t.Fatalf("/init body %s", got[0].body)
	}

	hdr := envdHdr(id, token)
	hdr["Authorization"] = "Basic cm9vdDo="
	hdr["Content-Type"] = "application/json"
	w = h.do(t, "POST", "/filesystem.Filesystem/Stat", "", hdr, []byte(`{"path":"/x"}`))
	if w.Code != 200 || w.Body.String() != "POST /filesystem.Filesystem/Stat" {
		t.Fatalf("stat: %d %s", w.Code, w.Body)
	}
	w = h.do(t, "GET", "/files?path=%2Fa%20b&username=root", "", envdHdr(id, token), nil)
	if w.Code != 200 || w.Body.String() != "GET /files?path=%2Fa%20b&username=root" {
		t.Fatalf("files: %d %s", w.Code, w.Body)
	}
	calls := f.calls()
	stat := calls[len(calls)-2]
	stat.conn = ""
	if stat != (seen{method: "POST", uri: "/filesystem.Filesystem/Stat", token: token, auth: "Basic cm9vdDo=", body: `{"path":"/x"}`}) {
		t.Fatalf("envd saw %+v", stat)
	}
	f.told(t, token)

	// envd drops its connections, as one that started again has.
	n := len(f.inits())
	f.srv.CloseClientConnections()
	if w = h.do(t, "GET", "/envs", "", envdHdr(id, token), nil); w.Code != 200 {
		t.Fatalf("envs after envd dropped its connections: %d %s", w.Code, w.Body)
	}
	if got = f.inits(); len(got) <= n {
		t.Fatalf("no /init on the connection made after envd dropped the last: %+v", f.seen())
	}
	f.told(t, token)

	// A gateway started again holds no connection: it gives the token
	// again, with no envs to add, and learns the version for a get.
	n = len(f.inits())
	h.restart(t)
	if w = h.do(t, "GET", "/health", "", envdHdr(id, token), nil); w.Code != 200 {
		t.Fatalf("health after a restart: %d %s", w.Code, w.Body)
	}
	if got = f.inits(); len(got) <= n || strings.Contains(got[len(got)-1].body, "envVars") {
		t.Fatalf("after a restart envd saw %+v", f.seen())
	}
	f.told(t, token)
	h.restart(t)
	w = h.do(t, "GET", "/sandboxes/"+id, "", map[string]string{"X-API-Key": testKey}, nil)
	var d map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &d)
	if w.Code != 200 || d["envdVersion"] != "0.13.1" {
		t.Fatalf("get after a restart: %d %s", w.Code, w.Body)
	}
	n = len(f.seen()) // the version is known now: a get asks envd nothing (and wakes no napping box)
	if w = h.do(t, "GET", "/sandboxes/"+id, "", map[string]string{"X-API-Key": testKey}, nil); w.Code != 200 || len(f.seen()) != n {
		t.Fatalf("a get with the version known: %d, envd saw %+v", w.Code, f.seen()[n:])
	}
	h.restart(t)
	w = h.do(t, "POST", "/sandboxes/"+id+"/connect", "", map[string]string{"X-API-Key": testKey}, []byte(`{"timeout":900}`))
	d = nil
	_ = json.Unmarshal(w.Body.Bytes(), &d)
	if w.Code/100 != 2 || d["envdVersion"] != "0.13.1" {
		t.Fatalf("connect after a restart: %d %s", w.Code, w.Body)
	}
}

// stream sends one envd request through a gateway served over HTTP and
// returns the answer's lines as they come, and a func that ends the request.
func (h *harness) stream(t *testing.T, id, token, path string, body io.Reader) (<-chan string, func()) {
	t.Helper()
	front := httptest.NewServer(h.g)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(front.Close)
	t.Cleanup(cancel) // first: the server's Close waits for its requests
	req, _ := http.NewRequestWithContext(ctx, "POST", front.URL+path, body)
	for k, v := range envdHdr(id, token) {
		req.Header.Set(k, v)
	}
	lines := make(chan string, 2)
	go func() {
		defer close(lines)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return
		}
		defer resp.Body.Close()
		for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
			lines <- sc.Text()
		}
	}()
	return lines, func() {
		if c, ok := body.(io.Closer); ok {
			c.Close() // a request waiting to read more of its body ends with the body
		}
		cancel()
	}
}

// line waits for the answer's next line while the answer is still open.
func line(t *testing.T, lines <-chan string, cancel func(), want string) {
	t.Helper()
	select {
	case l := <-lines:
		if l != want {
			t.Fatalf("line %q, want %q", l, want)
		}
	case <-time.After(10 * time.Second):
		cancel()
		<-lines
		t.Fatalf("%q did not arrive while the answer was still open", want)
	}
}

// TestEnvdOverAPortStream: the gateway reaches a box's envd over a port
// stream where its daemon gives one, and over port calls where it does not.
// The driver here says a stream is ready and then drops it, and its port
// calls work: a gateway on the daemon's socket gets no envd, and one with
// no connection for a stream to take over gets it.
func TestEnvdOverAPortStream(t *testing.T) {
	setVar(t, &envdInitWait, envdInitWait)
	h, _ := newEnvdHarness(t, "stream-ready-early")
	envdInitWait = 300 * time.Millisecond
	if w, _, _ := h.createAs(t, testKey, ""); w.Code != 502 {
		t.Fatalf("create over a driver whose port stream is broken: %d, want 502 (was the stream used?)", w.Code)
	}
	envdInitWait = 30 * time.Second
	g, err := newGateway(h.g.cfg, h.inproc)
	if err != nil {
		t.Fatal(err)
	}
	h.g = g
	id, token := h.create(t, `{"timeout":900}`)
	if w := h.do(t, "GET", "/health", "", envdHdr(id, token), nil); w.Code/100 != 2 {
		t.Fatalf("envd over port calls: %d %s", w.Code, w.Body)
	}
}

// TestEnvdStreams: what envd writes reaches the caller as it is written,
// not when the answer ends.
func TestEnvdStreams(t *testing.T) {
	h, f := newEnvdHarness(t, "")
	id, token := h.create(t, `{"timeout":900}`)
	lines, cancel := h.stream(t, id, token, "/process.Process/Start", strings.NewReader("{}"))
	line(t, lines, cancel, "one")
	time.Sleep(envdDialWait + time.Second) // envdDialWait bounds the making of a connection, not its life
	f.letGo()
	line(t, lines, cancel, "two")
}

// TestEnvdAnswersWhileSent: envd's answer may start before the request's
// body has ended; the caller gets that start, and envd the rest of the body.
func TestEnvdAnswersWhileSent(t *testing.T) {
	h, _ := newEnvdHarness(t, "")
	id, token := h.create(t, `{"timeout":900}`)
	pr, pw := io.Pipe()
	lines, cancel := h.stream(t, id, token, "/process.Process/StreamInput", pr)
	_, _ = pw.Write([]byte("a"))
	line(t, lines, cancel, "got a")
	_, _ = pw.Write([]byte("bc"))
	pw.Close()
	line(t, lines, cancel, "got bc")
}

// TestEnvdRoutesRefused: the routes of envd that are for whoever runs the
// sandbox (/init sets and clears the token, /upgrade replaces envd), any
// route the gateway does not know, and a wrong or another sandbox's token
// never reach the box's envd.
func TestEnvdRoutesRefused(t *testing.T) {
	h, f := newEnvdHarness(t, "")
	id, token := h.create(t, `{"timeout":900}`)
	id2, token2 := h.create(t, `{"timeout":900}`)
	before := len(f.seen())
	for _, r := range []string{"POST /init", "GET /init", "POST /upgrade", "POST /freeze", "POST /unfreeze", "POST /collapse",
		"POST /memory/reclaim", "POST /fsfreeze", "POST /fsthaw", "PUT /files", "DELETE /files", "POST /files/compose/x",
		"POST /health/../init", "POST //init", "POST /%69nit", "GET /process.Process/Start", "POST /process.Process/",
		"POST /process.Process/Start/x", "POST /process.Process/..", "POST /process.Process/Start%2F..%2F..%2Finit",
		"POST /other.Service/Start", "GET /", "POST /metrics"} {
		m, p, _ := strings.Cut(r, " ")
		if w := h.do(t, m, p, "", envdHdr(id, token), []byte("{}")); w.Code != 404 {
			t.Fatalf("%s: %d %s", r, w.Code, w.Body)
		}
	}
	for _, tc := range [][2]string{{id, ""}, {id, token2}, {id2, token}, {id, token + "x"}} {
		if w := h.do(t, "POST", "/process.Process/List", "", envdHdr(tc[0], tc[1]), []byte("{}")); w.Code != 401 {
			t.Fatalf("%v: %d %s", tc, w.Code, w.Body)
		}
	}
	other := envdHdr(id, token) // a sandbox's other ports are not envd's to answer
	other["E2b-Sandbox-Port"] = "3000"
	if w := h.do(t, "GET", "/health", "", other, nil); w.Code != 502 {
		t.Fatalf("another port of the sandbox: %d %s", w.Code, w.Body)
	}
	if got := f.seen(); len(got) != before || f.refused() != 0 {
		t.Fatalf("envd saw refused requests: %+v, and turned %d away itself", got[before:], f.refused())
	}
	if w := h.do(t, "GET", "/metrics", "", envdHdr(id, token), nil); w.Code != 200 || w.Body.String() != fakeMetrics {
		t.Fatalf("GET /metrics: %d %s", w.Code, w.Body)
	}
	for _, r := range []string{"GET /health", "GET /envs", "GET /files?path=a", "POST /files?path=a", "POST /files/compose",
		"POST /process.Process/List", "POST /filesystem.Filesystem/ListDir"} {
		m, p, _ := strings.Cut(r, " ")
		if w := h.do(t, m, p, "", envdHdr(id, token), []byte("{}")); w.Code != 200 || w.Body.String() != r {
			t.Fatalf("%s: %d %s", r, w.Code, w.Body)
		}
	}
	if w := h.do(t, "GET", "/health", "", envdHdr(id2, token2), nil); w.Code != 200 {
		t.Fatalf("the other sandbox: %d %s", w.Code, w.Body)
	}
	f.told(t, token, token2)
}

// TestEnvdNeedsRoot: envd's file calls act as root whatever user they name,
// so --envd makes no box on a binding whose boxes have no root, with an
// Idempotency-Key or without. A sandbox it finds on such a binding (a gateway
// without --envd made it) stays, and its box's envd is sent nothing.
func TestEnvdNeedsRoot(t *testing.T) {
	h, f := newEnvdHarness(t, "no-root")
	live := func() []string {
		t.Helper()
		return ids(t, h.do(t, "GET", "/v2/sandboxes", "", map[string]string{"X-API-Key": testKey}, nil))
	}
	for _, idem := range []string{"", "k0"} {
		if w, _, _ := h.createAs(t, testKey, idem); w.Code != 503 || !strings.Contains(w.Body.String(), "no root") {
			t.Fatalf("create (key %q) on a binding without root: %d %s", idem, w.Code, w.Body)
		}
	}
	if l := live(); len(l) != 0 {
		t.Fatalf("a box was left behind: %v", l)
	}

	h.g.cfg.Envd = false
	w, id, token := h.createAs(t, testKey, "k1")
	if w.Code != 201 {
		t.Fatalf("create without --envd: %d %s", w.Code, w.Body)
	}
	h.g.cfg.Envd = true
	h.restart(t)
	for range 2 {
		if w := h.do(t, "GET", "/envs", "", envdHdr(id, token), nil); w.Code != 502 || !strings.Contains(w.Body.String(), "root") {
			t.Fatalf("an envd call to a sandbox on a binding without root: %d %s", w.Code, w.Body)
		}
	}
	if w, _, _ := h.createAs(t, testKey, "k1"); w.Code != 503 {
		t.Fatalf("the sandbox's own key again, under --envd: %d %s", w.Code, w.Body)
	}
	// With a binding that has root in the pool the daemon still answers the
	// key with the box it made for it: refused at once, and kept.
	h.bind(t, "b-root", "refroot", "")
	start := time.Now()
	if w, _, _ := h.createAs(t, testKey, "k1"); w.Code != 400 || !strings.Contains(w.Body.String(), "root") || time.Since(start) > 10*time.Second {
		t.Fatalf("the sandbox's own key again, with a root binding in the pool: %d %s after %v", w.Code, w.Body, time.Since(start))
	}
	if got := f.seen(); len(got) != 0 {
		t.Fatalf("envd saw %+v", got)
	}
	if l := live(); len(l) != 1 || l[0] != id {
		t.Fatalf("the sandbox made without --envd is gone: %v", l)
	}
}

// TestEnvdPlacedOnRoot: with --envd placement takes only a binding that gives
// its boxes root, so a pool that also has one without still makes sandboxes.
func TestEnvdPlacedOnRoot(t *testing.T) {
	h, _ := newEnvdHarness(t, "")
	h.bind(t, "a-plain", "refplain", "no-root")
	for range 3 {
		if w, _, _ := h.createAs(t, testKey, ""); w.Code != 201 {
			t.Fatalf("create in a pool with a binding that has root and one that has not: %d %s", w.Code, w.Body)
		}
	}
}

// TestEnvdNotReady: a sandbox whose envd does not take its token is never
// handed out (an envd without a token serves anyone in the box), and its box
// is released. A box an earlier create with the same Idempotency-Key may
// have handed out is somebody's sandbox: it is kept, and the same key asks
// again.
func TestEnvdNotReady(t *testing.T) {
	setVar(t, &envdInitWait, envdInitWait)
	h, f := newEnvdHarness(t, "")
	create := func(idem string) (int, string) {
		t.Helper()
		w, id, _ := h.createAs(t, testKey, idem)
		return w.Code, id
	}
	live := func() []string {
		t.Helper()
		return ids(t, h.do(t, "GET", "/v2/sandboxes", "", map[string]string{"X-API-Key": testKey}, nil))
	}
	// refuses has envd refuse /init for one create, which waits less long
	// for it than a create that is to succeed.
	refuses := func(idem string) int {
		t.Helper()
		f.set(500, nil)
		long := envdInitWait
		envdInitWait = 300 * time.Millisecond
		code, _ := create(idem)
		f.set(0, nil)
		envdInitWait = long
		return code
	}
	if code := refuses(""); code != 502 {
		t.Fatalf("create with an envd that refuses /init: %d", code)
	}
	h.g.mu.Lock()
	kept := len(h.g.sandboxes) // before a list, which forgets what the daemon no longer has
	h.g.mu.Unlock()
	if l := live(); len(l) != 0 || kept != 0 {
		t.Fatalf("a box was left behind: %v, and the gateway remembered %d sandboxes", l, kept)
	}
	f.setOn("/health", 500, nil) // it took its token and is not well
	envdInitWait = 300 * time.Millisecond
	code, id := create("")
	f.setOn("/health", 0, nil)
	envdInitWait = 30 * time.Second
	if l := live(); code != 502 || len(l) != 0 {
		t.Fatalf("create with an envd that is not healthy: %d, boxes %v", code, l)
	}
	code, id = create("k1")
	if code != 201 {
		t.Fatalf("create: %d", code)
	}
	for _, again := range []bool{false, true} { // in the same gateway, and in one started again
		if again {
			h.restart(t)
		}
		f.srv.CloseClientConnections()
		if code := refuses("k1"); code != 502 {
			t.Fatalf("the same key with an envd that refuses /init: %d", code)
		}
		if l := live(); len(l) != 1 || l[0] != id {
			t.Fatalf("the sandbox the first create handed out is gone: %v", l)
		}
		if code, id2 := create("k1"); code != 201 || id2 != id {
			t.Fatalf("the same key once envd answers: %d %s, want %s", code, id2, id)
		}
	}
}

// TestEnvdSlowInit: an envd that takes a connection and does not answer
// holds a create for envdInitWait and a passed request or a get for
// envdDialWait, no longer; the request does not reach it, and a caller that
// hangs up leaves no box.
func TestEnvdSlowInit(t *testing.T) {
	setVar(t, &envdInitWait, envdInitWait)
	setVar(t, &envdDialWait, 5*time.Minute)
	h, f := newEnvdHarness(t, "")
	id, token := h.create(t, `{"timeout":900}`)
	envdInitWait = 300 * time.Millisecond
	within := func(what string, want int, ask func() int) {
		t.Helper()
		done := make(chan int, 1)
		go func() { done <- ask() }()
		select {
		case code := <-done:
			if code != want {
				t.Fatalf("%s with an envd that does not answer: %d, want %d", what, code, want)
			}
		case <-time.After(10 * time.Second):
			t.Fatalf("%s waited on an envd that does not answer", what)
		}
	}
	live := func() []string {
		t.Helper()
		return ids(t, h.do(t, "GET", "/v2/sandboxes", "", map[string]string{"X-API-Key": testKey}, nil))
	}
	hold := make(chan struct{})
	defer close(hold)
	f.srv.CloseClientConnections()
	f.set(0, hold)
	within("create", 502, func() int {
		return h.do(t, "POST", "/sandboxes", "", map[string]string{"X-API-Key": testKey}, []byte(`{"timeout":900}`)).Code
	})

	// The caller hangs up while its create waits for envd.
	envdInitWait = 5 * time.Minute
	n := len(f.inits())
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		for len(f.inits()) == n {
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
	}()
	within("a create whose caller hangs up", 502, func() int {
		r := httptest.NewRequest("POST", "/sandboxes", strings.NewReader(`{"timeout":900}`)).WithContext(ctx)
		r.Header.Set("X-API-Key", testKey)
		w := httptest.NewRecorder()
		h.g.ServeHTTP(w, r)
		return w.Code
	})
	if l := live(); len(l) != 1 || l[0] != id {
		t.Fatalf("a create whose caller hung up left a box: %v, want only %s", l, id)
	}

	envdDialWait = 300 * time.Millisecond
	n = len(f.calls())
	within("a passed request", 502, func() int { return h.do(t, "GET", "/envs", "", envdHdr(id, token), nil).Code })
	if got := f.calls(); len(got) != n {
		t.Fatalf("envd got a request on a connection whose /init it had not answered: %+v", got[n:])
	}

	// A get of a gateway started again asks envd its version, and waits no
	// longer for it.
	f.set(0, nil)
	f.setOn("/health", 0, hold)
	h.restart(t)
	within("a get", 200, func() int {
		return h.do(t, "GET", "/sandboxes/"+id, "", map[string]string{"X-API-Key": testKey}, nil).Code
	})
}

// TestEnvdLongHeaders: the gateway reads no more than envdHeaderMax of the
// headers of an answer from a box, to /init or to a passed request.
func TestEnvdLongHeaders(t *testing.T) {
	h, f := newEnvdHarness(t, "")
	id, token := h.create(t, `{"timeout":900}`)
	f.padOn("/envs", 2*envdHeaderMax)
	if w := h.do(t, "GET", "/envs", "", envdHdr(id, token), nil); w.Code != 502 {
		t.Fatalf("an answer with %d bytes of headers: %d", 2*envdHeaderMax, w.Code)
	}
	f.srv.CloseClientConnections()
	f.padOn("/init", 2*envdHeaderMax)
	if w := h.do(t, "GET", "/health", "", envdHdr(id, token), nil); w.Code != 502 {
		t.Fatalf("an /init answer with %d bytes of headers: %d", 2*envdHeaderMax, w.Code)
	}
}

// TestEnvdUserNeeded: --envd is refused without the account a call that
// names no user runs as: envd reads none as root.
func TestEnvdUserNeeded(t *testing.T) {
	h, _ := newEnvdHarness(t, "")
	cfg := h.g.cfg
	cfg.EnvdUser = ""
	if _, err := newGateway(cfg, h.owner); err == nil {
		t.Fatal("a gateway with --envd and no --envd-user was made")
	}
}

// TestEnvdConnectionsClose: the gateway does not keep a connection to a
// box's envd open after its requests: an open one is read all the time, and
// to a box that naps when idle a read is work.
func TestEnvdConnectionsClose(t *testing.T) {
	setVar(t, &envdIdle, 100*time.Millisecond)
	h, f := newEnvdHarness(t, "")
	id, token := h.create(t, `{"timeout":900}`)
	if w := h.do(t, "GET", "/health", "", envdHdr(id, token), nil); w.Code != 200 {
		t.Fatalf("health: %d %s", w.Code, w.Body)
	}
	f.closed(t, "after their requests")

	// One whose /init envd refused was never the pool's to close when idle:
	// it is closed there and then.
	f.set(500, nil)
	if w := h.do(t, "GET", "/envs", "", envdHdr(id, token), nil); w.Code != 502 {
		t.Fatalf("envs with a refused /init: %d %s", w.Code, w.Body)
	}
	f.closed(t, "after a refused /init")
}

// TestEnvdMetrics: with --envd a sandbox's metrics are one sample of what
// its envd measures, in E2B's names; another key's sandbox is not found, and
// without --envd the route is not served.
func TestEnvdMetrics(t *testing.T) {
	h, f := newEnvdHarness(t, "")
	h.twoKeys(t)
	id, _ := h.create(t, `{"timeout":900}`)
	w := h.do(t, "GET", "/sandboxes/"+id+"/metrics", "", map[string]string{"X-API-Key": testKey}, nil)
	var got []map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); w.Code != 200 || err != nil || len(got) != 1 {
		t.Fatalf("metrics: %d %s", w.Code, w.Body)
	}
	want := map[string]any{"timestamp": "2025-12-06T05:46:40Z", "timestampUnix": 1765000000.0, "cpuCount": 2.0, "cpuUsedPct": 12.5,
		"memTotal": 4096.0, "memUsed": 1024.0, "memCache": 7.0, "diskUsed": 5.0, "diskTotal": 50.0}
	if len(got[0]) != len(want) {
		t.Fatalf("metrics: %s", w.Body)
	}
	for k, v := range want {
		if got[0][k] != v {
			t.Fatalf("metrics %s: %v, want %v (%s)", k, got[0][k], v, w.Body)
		}
	}
	if w := h.do(t, "GET", "/sandboxes/"+id+"/metrics", "", map[string]string{"X-API-Key": testKey2}, nil); w.Code != 404 {
		t.Fatalf("another key's sandbox: %d %s", w.Code, w.Body)
	}
	f.fatOn("/metrics", 1<<20) // what a box answers is its user's to choose: the gateway reads 1 MiB of it
	if w = h.do(t, "GET", "/sandboxes/"+id+"/metrics", "", map[string]string{"X-API-Key": testKey}, nil); w.Code != 502 {
		t.Fatalf("metrics of more than 1 MiB: %d %.200s", w.Code, w.Body)
	}
	f.setOn("/metrics", 500, nil)
	if w := h.do(t, "GET", "/sandboxes/"+id+"/metrics", "", map[string]string{"X-API-Key": testKey}, nil); w.Code != 502 {
		t.Fatalf("metrics envd refused: %d %s", w.Code, w.Body)
	}
	h.g.cfg.Envd = false
	if w := h.do(t, "GET", "/sandboxes/"+id+"/metrics", "", map[string]string{"X-API-Key": testKey}, nil); w.Code != 501 {
		t.Fatalf("without --envd: %d %s", w.Code, w.Body)
	}
}

// TestRooted: a sandbox's binding gives root only when it describes itself
// and lists the capability: one that cannot be asked, or did not describe
// itself, has not said so.
func TestRooted(t *testing.T) {
	root := computeapi.RunTargetView{Describe: &computeapi.RunTargetDescribe{Kind: "box", Capabilities: []string{computeapi.CapRoot}}}
	plain := computeapi.RunTargetView{Describe: &computeapi.RunTargetDescribe{Kind: "box"}}
	silent := computeapi.RunTargetView{Error: "the driver did not answer"}
	for _, tc := range []struct {
		name   string
		view   *computeapi.RunTargetView // nil: the daemon refuses the describe
		ok     bool
		noRoot bool
	}{{"root", &root, true, false}, {"no root", &plain, false, true}, {"did not describe itself", &silent, false, false}, {"refused", nil, false, false}} {
		c := client.WithHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(api.HeaderProtocol, api.Protocol)
			if tc.view == nil {
				api.WriteError(w, api.Errorf(api.CodeUnavailable, "no"))
				return
			}
			api.WriteJSON(w, http.StatusOK, *tc.view)
		}))
		err := rooted(context.Background(), &sandbox{target: "b", key: &apiKey{c: c}})
		if (err == nil) != tc.ok || errors.Is(err, errNoRoot) != tc.noRoot {
			t.Fatalf("%s: %v", tc.name, err)
		}
	}
}
