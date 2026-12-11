package e2bgateway

// With --envd the boxes' image runs E2B's own envd, and the gateway answers
// no envd route itself: it passes each one to the box's envd over a
// connection to the box's port (the daemon's port stream, or its port calls
// where it has no stream), so a sandbox does whatever that envd does. The
// gateway still checks the access token and whose sandbox it is before a byte
// reaches the box.
//
// envd runs as root in the box, and its file calls act with root's rights
// whatever user a request names. So --envd serves only a binding that gives
// its boxes root: there the caller has root already, and what holds is the
// box's own wall.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/sengirunners/potluck/computeclient"
)

var (
	// envdInitWait is how long a new sandbox's envd is given to take its
	// token: the box is ready when its guest agent is, and envd starts after.
	envdInitWait = 30 * time.Second
	// envdDialWait bounds one try at a connection to a box's envd: opening
	// it, and envd's answer to /init on it.
	envdDialWait = 10 * time.Second
	// envdIdle is how long a connection to a box's envd is kept after its
	// last request. While it is kept the gateway reads it, and to the box a
	// read is a command in flight: a box that naps when idle stays awake.
	envdIdle = 2 * time.Second
)

// envdHeaderMax bounds the headers of one answer the gateway reads from a
// box's envd: what a box sends is its user's to choose, and the gateway's
// memory is every key's.
const envdHeaderMax = 64 << 10

// errNoRoot refuses --envd on a binding without root.
var errNoRoot = errors.New("--envd needs a box binding that gives its boxes root:" +
	" envd's file calls act as root whatever user they name")

// envdRoutes are the envd routes an SDK calls, by method and path; of the two
// Connect services every method (a name of letters) is passed. The rest of
// envd is not a caller's: /init sets and clears envd's token, /upgrade
// replaces envd, and the freeze and reclaim calls stop the box's work.
var envdRoutes = []string{"GET/health", "GET/metrics", "GET/envs", "GET/files", "POST/files", "POST/files/compose"}

const letters = "abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"

func envdRoute(method, path string) bool {
	if method == http.MethodPost {
		for _, svc := range []string{"/process.Process/", "/filesystem.Filesystem/"} {
			if name, ok := strings.CutPrefix(path, svc); ok && name != "" && strings.Trim(name, letters) == "" {
				return true
			}
		}
	}
	return slices.Contains(envdRoutes, method+path)
}

// envdLink is the gateway's way to one sandbox's envd.
type envdLink struct {
	tr *http.Transport
	rp *httputil.ReverseProxy

	rooted  atomic.Bool            // the binding was seen to give its boxes root
	version atomic.Pointer[string] // what the last /init said the envd is; nil before the first
}

// link returns s's envd link, made at first use.
func (g *gateway) link(s *sandbox) *envdLink {
	if l := s.envd.Load(); l != nil {
		return l
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if l := s.envd.Load(); l != nil {
		return l
	}
	l := &envdLink{}
	l.tr = &http.Transport{
		DialContext:            func(context.Context, string, string) (net.Conn, error) { return g.dialEnvd(s, l) },
		MaxIdleConnsPerHost:    8,
		IdleConnTimeout:        envdIdle,
		DisableCompression:     true,
		MaxResponseHeaderBytes: envdHeaderMax,
	}
	l.rp = &httputil.ReverseProxy{
		Rewrite:   func(pr *httputil.ProxyRequest) { pr.SetURL(&url.URL{Scheme: "http", Host: "envd"}) },
		Transport: l.tr,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			g.envdErr(w, r, http.StatusBadGateway, "unavailable", "potluck: the sandbox's envd did not answer: "+err.Error())
		},
	}
	s.envd.Store(l)
	return l
}

// rooted says whether s's binding gives its boxes root. Placement asks the
// same before a box is made (BoxWant.Root); this is for a sandbox the gateway
// finds made: one from a run without --envd, or on a binding that has changed.
func rooted(ctx context.Context, s *sandbox) error {
	v, err := computeclient.DescribeRunTarget(ctx, s.key.c, s.target)
	switch why := computeclient.NoRoot(v.Describe); {
	case err != nil:
		return err
	case why == "":
		return nil
	case v.Describe == nil: // it has not said either way
		return fmt.Errorf("the sandbox's binding %s %s: %s", s.target, why, v.Error)
	}
	return errNoRoot
}

// envdConn is a connection to a box's envd; closing it ends the connection's
// context too.
type envdConn struct {
	net.Conn
	cancel context.CancelFunc
}

func (c *envdConn) Close() error {
	err := c.Conn.Close()
	c.cancel()
	return err
}

// dialEnvd opens a connection to s's envd and, before anything else uses
// it, gives that envd its token, default user and envs (envd's POST /init).
// envd serves anyone inside the box until it holds a token, and an envd that
// started again holds none and has forgotten its user and envs; a new envd
// means a new connection, so every envd a request reaches has been told.
func (g *gateway) dialEnvd(s *sandbox, l *envdLink) (net.Conn, error) {
	// The connection lives until it is closed, so its context is its own. Only
	// this try is bounded, by envdDialWait: the transport does not end a try
	// when the request that asked for it does (the next may use it).
	cctx, cancel := context.WithCancel(context.Background())
	late := time.AfterFunc(envdDialWait, cancel)
	if !l.rooted.Load() {
		if err := rooted(cctx, s); err != nil {
			cancel()
			return nil, err
		}
		l.rooted.Store(true)
	}
	pc, err := computeclient.DialRunTargetPort(cctx, s.key.c, s.target, s.hid, g.cfg.EnvdPort)
	if err != nil {
		cancel()
		return nil, err
	}
	c := &envdConn{Conn: pc, cancel: cancel}
	err = g.initEnvd(c, s, l)
	if !late.Stop() && err == nil {
		err = errors.New("envd took too long to take its token")
	}
	if err != nil {
		go c.Close() // closing tells the daemon, which this try does not wait for
		return nil, err
	}
	return c, nil
}

// initEnvd sends envd's POST /init on c and reads its answer.
func (g *gateway) initEnvd(c net.Conn, s *sandbox, l *envdLink) error {
	tok := accessToken(g.secret, s.key, s.id)
	init := map[string]any{"accessToken": tok, "defaultUser": g.cfg.EnvdUser, "exposeLocalhostPorts": false}
	if s.envs != nil {
		init["envVars"] = s.envs
	}
	body, _ := json.Marshal(init)
	req, err := http.NewRequest(http.MethodPost, "http://envd/init", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Access-Token", tok)
	if err := req.Write(c); err != nil {
		return err
	}
	resp, err := http.ReadResponse(bufio.NewReader(io.LimitReader(c, envdHeaderMax)), req)
	if err != nil {
		return err
	}
	msg, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("envd /init answered %d: %s", resp.StatusCode, bytes.TrimSpace(msg))
	}
	v := resp.Header.Get("X-Envd-Version")
	if v == "" {
		v = envdVersion
	}
	l.version.Store(&v)
	return nil
}

// envdHealth asks s's envd for its health, which proves a connection to it
// that has been through dialEnvd.
func (g *gateway) envdHealth(ctx context.Context, s *sandbox) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://envd/health", nil)
	if err != nil {
		return err
	}
	req.Header.Set("X-Access-Token", accessToken(g.secret, s.key, s.id))
	resp, err := g.link(s).tr.RoundTrip(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	resp.Body.Close()
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("envd /health answered %d", resp.StatusCode)
	}
	return nil
}

// envdReady waits, for envdInitWait at most, until s's envd has taken its
// token and answers.
func (g *gateway) envdReady(ctx context.Context, s *sandbox) error {
	ctx, cancel := context.WithTimeout(ctx, envdInitWait)
	defer cancel()
	for {
		err := g.envdHealth(ctx, s)
		if err == nil || errors.Is(err, errNoRoot) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(200 * time.Millisecond):
		}
	}
}

// known asks s's envd once, for envdDialWait at most, when its version is
// not known (a gateway started again has not asked), for an answer that
// only says the version. A paused sandbox is not asked: the question would
// wake its box.
func (g *gateway) known(ctx context.Context, s *sandbox) {
	if !g.cfg.Envd || g.link(s).version.Load() != nil {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, envdDialWait)
	defer cancel()
	leave, why := g.life.enter(s.id, g.now(), cancel)
	if why != gateOpen {
		return
	}
	defer leave()
	_ = g.envdHealth(ctx, s)
}

// passEnvd sends one envd request to the sandbox's own envd.
func (g *gateway) passEnvd(w http.ResponseWriter, r *http.Request, s *sandbox) {
	if !envdRoute(r.Method, r.URL.Path) {
		g.envdErr(w, r, http.StatusNotFound, "not_found", "potluck-e2b passes the envd routes the SDKs call, not "+r.Method+" "+r.URL.Path)
		return
	}
	// envd answers while the gateway is still sending it the request (the
	// last read of the body, at least). By default the server ends an HTTP/1
	// request's body at the answer's first byte, which fails the request to
	// envd and cuts its answer.
	_ = http.NewResponseController(w).EnableFullDuplex()
	g.link(s).rp.ServeHTTP(w, r)
}

// metrics answers E2B's sandbox metrics with one sample: what the box's envd
// measures now (its GET /metrics). E2B keeps a history; the gateway keeps
// none, so a paused sandbox, which is not asked, has no sample.
func (g *gateway) metrics(w http.ResponseWriter, r *http.Request, k *apiKey, id string) {
	s, _, err := g.lookup(r.Context(), k, id)
	if err != nil {
		writeZm(w, err)
		return
	}
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	leave, why := g.life.enter(id, g.now(), cancel)
	switch why {
	case gatePaused:
		writeJSON(w, http.StatusOK, []any{})
		return
	case gateEnded:
		writeErr(w, http.StatusNotFound, "potluck: sandbox %s was not found", id)
		return
	}
	defer leave()
	r = r.WithContext(ctx)
	var m struct {
		Ts         int64   `json:"ts"`
		CPUCount   int     `json:"cpu_count"`
		CPUUsedPct float64 `json:"cpu_used_pct"`
		MemTotal   int64   `json:"mem_total"`
		MemUsed    int64   `json:"mem_used"`
		MemCache   int64   `json:"mem_cache"`
		DiskUsed   int64   `json:"disk_used"`
		DiskTotal  int64   `json:"disk_total"`
	}
	err = func() error {
		req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, "http://envd/metrics", nil)
		if err != nil {
			return err
		}
		req.Header.Set("X-Access-Token", accessToken(g.secret, s.key, s.id))
		resp, err := g.link(s).tr.RoundTrip(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			return fmt.Errorf("envd /metrics answered %d", resp.StatusCode)
		}
		return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&m)
	}()
	if err != nil {
		writeErr(w, http.StatusBadGateway, "potluck: the sandbox's envd gave no metrics: %v", err)
		return
	}
	writeJSON(w, http.StatusOK, []map[string]any{{
		"timestamp": time.Unix(m.Ts, 0).UTC().Format(time.RFC3339), "timestampUnix": m.Ts,
		"cpuCount": m.CPUCount, "cpuUsedPct": m.CPUUsedPct,
		"memTotal": m.MemTotal, "memUsed": m.MemUsed, "memCache": m.MemCache,
		"diskUsed": m.DiskUsed, "diskTotal": m.DiskTotal,
	}})
}

// versionOf is the envd version a sandbox's answers carry: its envd's own
// once known, else the one the gateway imitates.
func (s *sandbox) versionOf() string {
	if l := s.envd.Load(); l != nil {
		if v := l.version.Load(); v != nil {
			return *v
		}
	}
	return envdVersion
}
