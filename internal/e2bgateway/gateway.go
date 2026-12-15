package e2bgateway

// The E2B control plane (the REST routes the pinned SDKs call) over the
// run-target routes. A sandbox is a box; its id derives from the handle.

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/protocol"
)

const (
	// envdVersion is the envd version the gateway answers as: new enough
	// that the SDKs send no default-user header and may upload as
	// octet-stream (0.5.7), older than file metadata (0.6.2).
	envdVersion = "0.5.7"
	envdPort    = "49983"
	// defaultTimeoutS is E2B's default sandbox timeout.
	defaultTimeoutS = 300
	// requestPrefix marks the acquires this gateway made; the key's tag
	// follows it (keyTag), so a box found by scanning goes to its key only.
	requestPrefix = "e2b-"
)

type gatewayConfig struct {
	Domain    string // host part: names are api.<Domain> and <port>-<id>.<Domain>
	Advertise string // E2B_DOMAIN as clients set it (Domain[:port]), answered as "domain"
	StateDir  string
	KeysFile  string
	Want      computeclient.BoxWant
	// Envd: the boxes' image runs E2B's envd, and the envd routes are passed
	// through to it; EnvdUser is the user a command runs as when it names none.
	Envd     bool
	EnvdUser string
	EnvdPort int
	// KeyMax: the most sandboxes one API key runs at once (0: no limit of the
	// gateway's own). A sandbox that is asleep is not one of them.
	KeyMax int
	// Pause: serve E2B's pause (the pause and paused-retention routes,
	// autoPause and pausedRetentionSeconds). NapS is how long after its pause
	// a sandbox still counts as running: the time the bindings take to nap an
	// idle box.
	Pause bool
	NapS  int
	// KeyKept: the most sandboxes, running and paused, one API key keeps (0:
	// no limit of the gateway's own; with Pause, KeyMax).
	KeyKept int
}

type gateway struct {
	cfg    gatewayConfig
	keys   []*apiKey
	secret []byte
	now    func() time.Time
	life   *lifecycle

	mu        sync.Mutex
	sandboxes map[string]*sandbox // by sandbox id

	// acquire places and acquires a create's box (computeclient's; tests
	// stand in, as for calls).
	acquire func(ctx context.Context, c *client.Client, w computeclient.BoxWant, req computeapi.AcquireRunTargetRequest,
		prep func(ctx context.Context, target string, req *computeapi.AcquireRunTargetRequest) error) (string, computeapi.RunTargetHandle, error)
	calls daemonCalls
	// reclaimWithin and reclaimPause are reclaim's bound and first pause
	// (reclaimFor and reclaimPause when 0); bg runs the reclaims.
	reclaimWithin, reclaimPause time.Duration
	bg                          background
	pending                     pendingAcquires
}

// sandbox is what the gateway knows of a box beyond its handle. Metadata
// and envs live only here: a gateway restart forgets them (the box stays).
type sandbox struct {
	id, handle, target, hid string
	template                string
	key                     *apiKey
	metadata, envs          map[string]string
	envd                    atomic.Pointer[envdLink] // with --envd; made at first use
}

func newGateway(cfg gatewayConfig, base *client.Client) (*gateway, error) {
	if err := validDomain(cfg.Domain); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(cfg.StateDir, 0o700); err != nil {
		return nil, err
	}
	keys, err := loadKeys(cfg.KeysFile, base)
	if err != nil {
		return nil, err
	}
	secret, err := loadSecret(filepath.Join(cfg.StateDir, "token-secret"))
	if err != nil {
		return nil, err
	}
	if cfg.EnvdPort == 0 {
		cfg.EnvdPort, _ = strconv.Atoi(envdPort)
	}
	// A key's live sandboxes are counted from one list of each binding, which reads HandleListMax at most.
	if cfg.KeyMax < 0 || cfg.KeyMax >= computeapi.HandleListMax {
		return nil, fmt.Errorf("--key-sandboxes is the most sandboxes one API key runs at once: 1 to %d, or 0 for no limit", computeapi.HandleListMax-1)
	}
	if cfg.KeyKept < 0 || cfg.KeyKept >= computeapi.HandleListMax || (cfg.KeyKept > 0 && cfg.KeyKept < cfg.KeyMax) {
		return nil, fmt.Errorf("--key-kept is the most sandboxes, running and paused, one API key keeps: 1 to %d and no less than --key-sandboxes, or 0 for no limit (with --pause-nap, for as many as --key-sandboxes)", computeapi.HandleListMax-1)
	}
	if cfg.NapS < 0 || cfg.NapS > napMax || cfg.Pause != (cfg.NapS > 0) {
		return nil, fmt.Errorf("--pause-nap is the seconds the box bindings take to nap an idle box: 1 to %d, or 0 for no pauses", napMax)
	}
	if cfg.Pause && cfg.KeyKept == 0 { // a paused sandbox keeps its box: no key keeps more than it may run, unless --key-kept says so
		cfg.KeyKept = cfg.KeyMax
	}
	if cfg.Envd && cfg.EnvdUser == "" { // envd reads no user as root
		return nil, errors.New("--envd-user names the account a call that names none runs as; it cannot be empty")
	}
	life, err := loadLifecycle(cfg.StateDir)
	if err != nil {
		return nil, err
	}
	g := &gateway{cfg: cfg, keys: keys, secret: secret, now: time.Now, life: life, sandboxes: map[string]*sandbox{},
		acquire: computeclient.AcquireBox}
	if err := g.pending.load(cfg.StateDir); err != nil {
		return nil, err
	}
	// Without --pause-nap the gateway has no nap time to count a pause by, and
	// does not start over the records of sandboxes it would have to. A record
	// whose key has left the keys file is nobody's to resume, and holds no
	// gateway back.
	n := 0
	for _, id := range life.ids() {
		if rec, _ := life.get(id); rec.EndedAt == "" && g.keyNamed(rec.Key) != nil {
			n++
		}
	}
	if n > 0 && !cfg.Pause {
		return nil, fmt.Errorf("%s keeps %d sandboxes' timeouts and pauses: run with --pause-nap until they have ended", life.path, n)
	}
	return g, nil
}

// sandboxIDPrefix starts a sandbox id ("zm" before the rename's step 2).
const sandboxIDPrefix = "pl"

// sandboxID derives a sandbox's id from its box handle: a DNS label, so
// 49983-<id>.<domain> is a valid name.
func sandboxID(handle string) string {
	sum := sha256.Sum256([]byte(handle))
	return sandboxIDPrefix + hex.EncodeToString(sum[:11])
}

// e2bError is the control plane's error body.
type e2bError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, format string, a ...any) {
	writeJSON(w, status, e2bError{Code: status, Message: fmt.Sprintf(format, a...)})
}

// writeZm answers a daemon error with its status and message.
func writeZm(w http.ResponseWriter, err error) {
	status, msg := http.StatusInternalServerError, err.Error()
	var ae *api.Error
	if errors.As(err, &ae) {
		status, msg = ae.Status(), ae.Message
	}
	writeErr(w, status, "potluck: %s", msg)
}

func (g *gateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Header.Get("E2b-Sandbox-Id") != "" || strings.HasPrefix(r.Host, envdPort+"-") {
		g.serveEnvd(w, r)
		return
	}
	k := match(g.keys, r.Header.Get("X-API-Key"))
	if k == nil {
		writeErr(w, http.StatusUnauthorized, "invalid API key")
		return
	}
	p := strings.TrimPrefix(r.URL.Path, "/v2")
	parts := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case p == "/sandboxes" && r.Method == http.MethodPost:
		g.create(w, r, k)
	case p == "/sandboxes" && r.Method == http.MethodGet:
		g.list(w, r, k)
	case len(parts) == 2 && parts[0] == "sandboxes":
		switch r.Method {
		case http.MethodGet:
			g.get(w, r, k, parts[1])
		case http.MethodDelete:
			g.kill(w, r, k, parts[1])
		default:
			writeErr(w, http.StatusMethodNotAllowed, "%s %s is not served", r.Method, r.URL.Path)
		}
	case len(parts) == 3 && parts[0] == "sandboxes" && r.Method == http.MethodPost && parts[2] == "timeout":
		g.setTimeout(w, r, k, parts[1], "timeout")
	case len(parts) == 3 && parts[0] == "sandboxes" && r.Method == http.MethodPost && parts[2] == "refreshes":
		g.setTimeout(w, r, k, parts[1], "duration")
	case len(parts) == 3 && parts[0] == "sandboxes" && r.Method == http.MethodPost && parts[2] == "connect":
		g.connect(w, r, k, parts[1])
	case len(parts) == 3 && parts[0] == "sandboxes" && r.Method == http.MethodGet && parts[2] == "metrics" && g.cfg.Envd:
		g.metrics(w, r, k, parts[1])
	case len(parts) == 3 && parts[0] == "sandboxes" && r.Method == http.MethodPost && parts[2] == "pause" && g.cfg.Pause:
		g.pause(w, r, k, parts[1])
	case len(parts) == 3 && parts[0] == "sandboxes" && r.Method == http.MethodPost && parts[2] == "resume":
		g.resume(w, r, k, parts[1])
	case len(parts) == 3 && parts[0] == "sandboxes" && r.Method == http.MethodPut && parts[2] == "paused-retention" && g.cfg.Pause:
		g.setRetention(w, r, k, parts[1])
	default:
		writeErr(w, http.StatusNotImplemented, "potluck-e2b does not serve %s %s (v1: create, get, list, kill, set timeout, connect, resume, with --envd metrics, and with --pause-nap pause and paused-retention)", r.Method, r.URL.Path)
	}
}

func decode(r *http.Request, v any) error {
	if err := json.NewDecoder(io.LimitReader(r.Body, 1<<20)).Decode(v); err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	return nil
}

// createBody is NewSandbox (v1) and NewSandboxV2: what zm can honour, and
// what it must refuse rather than quietly drop.
type createBody struct {
	TemplateID      string            `json:"templateID"`
	Timeout         *int              `json:"timeout"`
	Metadata        map[string]string `json:"metadata"`
	EnvVars         map[string]string `json:"envVars"`
	AutoPause       bool              `json:"autoPause"`
	AutoPauseMemory *bool             `json:"autoPauseMemory"`
	AutoResume      *struct {
		Enabled bool `json:"enabled"`
	} `json:"autoResume"`
	PausedRetentionSeconds *int64          `json:"pausedRetentionSeconds"`
	AllowInternetAccess    *bool           `json:"allow_internet_access"`
	Network                json.RawMessage `json:"network"`
	VolumeMounts           json.RawMessage `json:"volumeMounts"`
	Mcp                    json.RawMessage `json:"mcp"`
}

func empty(raw json.RawMessage) bool {
	s := strings.TrimSpace(string(raw))
	return s == "" || s == "null" || s == "{}" || s == "[]"
}

func (g *gateway) create(w http.ResponseWriter, r *http.Request, k *apiKey) {
	var b createBody
	if err := decode(r, &b); err != nil {
		writeErr(w, http.StatusBadRequest, "bad body: %v", err)
		return
	}
	switch {
	case (b.AutoPause || b.PausedRetentionSeconds != nil) && !g.cfg.Pause:
		writeErr(w, http.StatusBadRequest, "%s", noPause)
		return
	case b.AutoPause && b.AutoPauseMemory != nil && !*b.AutoPauseMemory:
		writeErr(w, http.StatusBadRequest, "potluck-e2b pauses keep the sandbox's memory: a pause of its files only (autoPauseMemory false) is not served")
		return
	case b.AutoResume != nil && b.AutoResume.Enabled:
		writeErr(w, http.StatusBadRequest, "potluck-e2b resumes a paused sandbox when it is asked to (connect), never because a request came for it (autoResume)")
		return
	case b.PausedRetentionSeconds != nil && !retentionOK(*b.PausedRetentionSeconds):
		writeErr(w, http.StatusBadRequest, "%s", badRetention)
		return
	case b.AllowInternetAccess != nil && !*b.AllowInternetAccess, !empty(b.Network):
		writeErr(w, http.StatusBadRequest, "potluck-e2b v1 cannot enforce network rules; refusing rather than ignoring them")
		return
	case !empty(b.VolumeMounts):
		writeErr(w, http.StatusBadRequest, "potluck-e2b v1 has no volumes")
		return
	case !empty(b.Mcp):
		writeErr(w, http.StatusBadRequest, "potluck-e2b v1 has no MCP gateway")
		return
	}
	for name := range b.EnvVars {
		if !g.cfg.Envd && !protocol.SecretName(name) {
			writeErr(w, http.StatusBadRequest, "envVars name %q is not [A-Z][A-Z0-9_]{0,63} (potluck-e2b sends envs as secrets, one file per name)", name)
			return
		}
	}
	ttl := defaultTimeoutS
	if b.Timeout != nil {
		ttl = *b.Timeout
	}
	if !timeoutOK(ttl) {
		writeErr(w, http.StatusBadRequest, "%s", badTimeout)
		return
	}
	ctx := r.Context()
	req := computeapi.AcquireRunTargetRequest{TTLS: ttl, RequestID: keyTag(k) + randomID()}
	repeat := false // the box may be one an earlier create with this Idempotency-Key handed out
	if key := strings.TrimSpace(r.Header.Get("Idempotency-Key")); key != "" {
		repeat = true
		// Per API key: token-less keys share one zm actor, and the daemon
		// dedups request ids per actor.
		sum := sha256.Sum256([]byte(k.name + "\x00" + key))
		req.RequestID = keyTag(k) + "k" + hex.EncodeToString(sum[:12])
	}
	if b.TemplateID != "" && b.TemplateID != "base" {
		req.Image = b.TemplateID // templates are out of v1: a template names one of the binding's images
	}
	done, err := g.admit(ctx, k, req.RequestID, true)
	if err != nil {
		g.writeAdmit(w, err)
		return
	}
	defer done()
	want := g.cfg.Want
	want.Root = g.cfg.Envd // envd's file calls act as root: only where the box's user has root already
	var target string
	var h computeapi.RunTargetHandle
	if repeat {
		target, h, err = g.acquire(ctx, k.c, want, req, nil)
	} else {
		target, h, err = g.acquireOnce(ctx, k, want, req)
	}
	if err != nil {
		writeZm(w, err)
		return
	}
	if h.State != "ready" { // a replayed Idempotency-Key whose box has ended
		writeErr(w, http.StatusConflict, "the sandbox made for this Idempotency-Key is %s; use a new key", h.State)
		return
	}
	t, hid, err := computeclient.SplitBoxHandle(h.Handle)
	if err != nil {
		if i := strings.LastIndex(h.Handle, "/"); i >= 0 { // never leave a box nobody can name
			_, _ = computeclient.ReleaseRunTarget(ctx, k.c, target, h.Handle[i+1:])
		}
		writeZm(w, err)
		return
	}
	s := &sandbox{id: sandboxID(h.Handle), handle: h.Handle, target: t, hid: hid, template: b.TemplateID,
		key: k, metadata: b.Metadata, envs: b.EnvVars}
	if s.template == "" {
		s.template = "base"
	}
	g.mu.Lock()
	if prev := g.sandboxes[s.id]; prev != nil && prev.key == k { // an idempotent repeat keeps what the first said
		s = prev
	}
	g.sandboxes[s.id] = s
	g.mu.Unlock()
	defer g.life.ops.lock(s.id)()
	if repeat && g.settle(ctx, s.id) { // the sandbox an earlier create made, ended since by the gateway's clock
		writeErr(w, http.StatusConflict, "the sandbox made for this Idempotency-Key has ended; use a new key")
		return
	}
	if repeat && g.life.isPaused(s.id) { // paused since: it is not woken
		writeJSON(w, http.StatusCreated, g.sandboxView(s))
		return
	}
	if g.cfg.Envd {
		if err := g.envdReady(ctx, s); err != nil { // never hand out a sandbox whose envd serves anyone
			// The box is released, unless an earlier create may have handed
			// it out: that sandbox is somebody's, and the same key asks again.
			if !repeat {
				g.forget(s.id)
				_, _ = computeclient.ReleaseRunTarget(context.WithoutCancel(ctx), k.c, s.target, s.hid)
			}
			if errors.Is(err, errNoRoot) {
				writeErr(w, http.StatusBadRequest, "potluck-e2b: %v", err)
				return
			}
			writeErr(w, http.StatusBadGateway, "potluck: the sandbox's envd is not ready: %v", err)
			return
		}
	}
	if _, kept := g.life.get(s.id); !kept && (b.AutoPause || b.PausedRetentionSeconds != nil) { // a repeat keeps the first's record
		rec := lifeRecord{OnTimeout: onKill}
		if b.AutoPause {
			rec.OnTimeout = onPause
		}
		if b.PausedRetentionSeconds != nil {
			rec.RetentionS = *b.PausedRetentionSeconds
		}
		if err := g.manage(ctx, s, h, &rec); err != nil { // never hand out a sandbox that would not pause as asked
			if !repeat {
				// Its record, if one is kept, says it ended: a release that
				// fails is tried again by the sweep.
				rec.Handle, rec.Key, rec.EndedAt = s.handle, s.key.name, stamp(g.now())
				_ = g.life.put(s.id, rec)
				g.release(context.WithoutCancel(ctx), s.id, rec)
			}
			writeZm(w, err)
			return
		}
	}
	writeJSON(w, http.StatusCreated, g.sandboxView(s))
}

// mayHaveMade says whether a create's acquire on target that failed with
// err may have made a box all the same: it reached a binding, and the
// daemon did not mark it as made nothing (computeclient.MadeNothing), and it
// was cut off (ctx) or failed as unavailable or internal (an answer lost,
// the daemon restarting). The same test as zm run's.
func mayHaveMade(ctx context.Context, target string, err error) bool {
	if target == "" || computeclient.MadeNothing(err) {
		return false
	}
	var e *api.Error
	return ctx.Err() != nil || errors.As(err, &e) && (e.Code == api.CodeUnavailable || e.Code == api.CodeInternal)
}

// errKeyMax refuses a create or a resume past --key-sandboxes, errKeyKept a
// create past --key-kept.
var (
	errKeyMax  = errors.New("the API key runs its most sandboxes")
	errKeyKept = errors.New("the API key keeps its most sandboxes")
)

// admit gives k's create or resume with requestID a place among the
// cfg.KeyMax sandboxes a key may run at once, or refuses it with errKeyMax;
// a create is also refused, with errKeyKept, when the key would keep more
// than cfg.KeyKept sandboxes, running and paused. With neither limit it asks
// nothing. A key's sandboxes are counted from the daemon (a gateway that
// started again counts the same), each once: its live boxes, and its creates
// in flight whose box is not among them. A sandbox that is asleep (paused
// for the gateway's nap time) is kept, not run, unless its resume is in
// flight; one paused for less still runs. A create that repeats a request id
// (an Idempotency-Key) is the sandbox it names, not one more. A count that
// cannot be had (a binding did not answer, or its list of the key's live
// handles was cut or came from a daemon that does not list by request id)
// refuses. A binding that is gone holds none. done gives the place back:
// the box then counts by itself.
func (g *gateway) admit(ctx context.Context, k *apiKey, requestID string, create bool) (done func(), err error) {
	if g.cfg.KeyMax == 0 && (g.cfg.KeyKept == 0 || !create) {
		return func() {}, nil
	}
	k.admit.Lock()
	defer k.admit.Unlock()
	l, err := computeclient.RunTargets(ctx, k.c, false)
	if err != nil {
		return nil, err
	}
	var hs []computeapi.RunTargetHandle
	for _, t := range l.Targets {
		if t.Kind != computeapi.RunTargetKindBox {
			continue
		}
		own, cut, err := ownLive(ctx, k, t.Name)
		if api.IsCode(err, api.CodeNotFound) { // unbound since it was listed, which a binding with live handles is not
			continue
		}
		if err != nil {
			return nil, api.Errorf(api.CodeUnavailable, "this API key's sandboxes cannot be counted: %s: %v", t.Name, err)
		}
		if cut {
			return nil, api.Errorf(api.CodeUnavailable, "this API key's sandboxes cannot be counted: %s lists a part of its live handles", t.Name)
		}
		hs = append(hs, own...)
	}
	flying := map[string]bool{requestID: true} // this request and the key's others in flight
	for id := range k.making {
		flying[id] = true
	}
	run, kept := 0, 0
	made := map[string]bool{} // the creates in flight whose box is among the live ones
	for _, h := range hs {
		for id := range flying {
			if strings.Contains(h.RequestID, id) {
				made[id] = true
			}
		}
		if id := sandboxID(h.Handle); g.life.asleep(id) && !flying[resumeID(id)] {
			kept++
		} else {
			run++
		}
	}
	for id := range flying {
		if !made[id] && !strings.HasPrefix(id, resumePrefix) {
			run++
		}
	}
	if g.cfg.KeyMax > 0 && run > g.cfg.KeyMax {
		return nil, errKeyMax
	}
	if create && g.cfg.KeyKept > 0 && run+kept > g.cfg.KeyKept {
		return nil, errKeyKept
	}
	if k.making == nil {
		k.making = map[string]int{}
	}
	k.making[requestID]++
	return func() {
		k.admit.Lock()
		defer k.admit.Unlock()
		if k.making[requestID]--; k.making[requestID] == 0 {
			delete(k.making, requestID)
		}
	}, nil
}

// keyTag is the request id prefix of the boxes made through k.
func keyTag(k *apiKey) string { return requestPrefix + k.name + "-" }

// errOldDaemon refuses a list that does not say whose handles it is.
var errOldDaemon = errors.New("the daemon's list of handles does not say whose they are: its build is older than this gateway's")

// ownLive are k's live sandboxes on box binding target, newest first; cut
// says the daemon read a part of them. A sandbox is k's by two things. The
// zm address k acts as acquired it: the daemon that keeps the handles lists
// only those for a list asked by request, and says whose they are (Actor),
// so no other actor's box is k's, whatever request id that actor chose. A
// list that does not say (a build that does not read request, and lists
// anyone's newest) is refused with errOldDaemon. And its request id starts
// with k's tag, which tells apart the keys that share one address, whose
// request ids only the gateway writes.
func ownLive(ctx context.Context, k *apiKey, target string) (hs []computeapi.RunTargetHandle, cut bool, err error) {
	p, err := computeclient.HandlesPage(ctx, k.c, target, computeclient.HandleFilter{Live: true, Request: keyTag(k)})
	if err != nil {
		return nil, false, err
	}
	if p.Actor == "" {
		return nil, false, errOldDaemon
	}
	for _, h := range p.Handles {
		if madeBy(h.Actor, h.RequestID, p.Actor, k) {
			hs = append(hs, h)
		}
	}
	return hs, p.Truncated, nil
}

// madeBy says whether the box that actor acquired with requestID, as the
// daemon keeps it (a tag of its actor, a dash, the request id), is key k's,
// which acts as the address own: own acquired it, with a request id that
// starts with k's tag.
func madeBy(actor, requestID, own string, k *apiKey) bool {
	_, id, tagged := strings.Cut(requestID, "-")
	return own != "" && actor == own && tagged && strings.HasPrefix(id, keyTag(k))
}

// sandboxes are k's live sandboxes on every box binding, newest first. A
// binding that does not answer, or lists a part of them, is named in
// skipped, never silently taken for all of them.
func sandboxes(ctx context.Context, k *apiKey) (hs []computeapi.RunTargetHandle, skipped []string, err error) {
	l, err := computeclient.RunTargets(ctx, k.c, false)
	if err != nil {
		return nil, nil, err
	}
	for _, t := range l.Targets {
		if t.Kind != computeapi.RunTargetKindBox {
			continue
		}
		own, cut, err := ownLive(ctx, k, t.Name)
		if errors.Is(err, errOldDaemon) {
			return nil, nil, api.Errorf(api.CodeUnavailable, "%v", err)
		}
		if err != nil {
			skipped = append(skipped, t.Name+": "+err.Error())
			continue
		}
		if cut {
			skipped = append(skipped, t.Name+": lists a part of the key's live handles")
		}
		hs = append(hs, own...)
	}
	at := func(s string) time.Time { t, _ := time.Parse(time.RFC3339Nano, s); return t }
	sort.SliceStable(hs, func(i, j int) bool { return at(hs[i].Created).After(at(hs[j].Created)) })
	return hs, skipped, nil
}

func randomID() string {
	b := make([]byte, 10)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// sandboxView is E2B's Sandbox (create and connect answers).
func (g *gateway) sandboxView(s *sandbox) map[string]any {
	return map[string]any{
		"templateID":         s.template,
		"sandboxID":          s.id,
		"clientID":           "potluck",
		"envdVersion":        s.versionOf(),
		"envdAccessToken":    accessToken(g.secret, s.key, s.id),
		"trafficAccessToken": nil,
		"domain":             g.cfg.Advertise,
	}
}

// lookup finds a live sandbox the key may see: from memory, else by
// scanning the boxes key's identity sees (after a gateway restart). A
// sandbox the gateway's clock has ended is not one, released or not.
func (g *gateway) lookup(ctx context.Context, k *apiKey, id string) (*sandbox, computeapi.RunTargetHandle, error) {
	g.mu.Lock()
	s := g.sandboxes[id]
	g.mu.Unlock()
	if s == nil {
		hs, _, err := sandboxes(ctx, k)
		if err != nil {
			return nil, computeapi.RunTargetHandle{}, err
		}
		for _, h := range hs {
			if sandboxID(h.Handle) == id {
				s = g.remember(k, h)
				break
			}
		}
	}
	if s == nil || s.key != k {
		return nil, computeapi.RunTargetHandle{}, api.NotFound("sandbox", id)
	}
	if rec, _ := g.life.get(id); rec.EndedAt != "" {
		return nil, computeapi.RunTargetHandle{}, api.NotFound("sandbox", id)
	}
	h, err := computeclient.RunTargetStatus(ctx, k.c, s.target, s.hid)
	if err != nil {
		return nil, h, err
	}
	if h.State != "ready" { // its record, if it has one, is dropped by the sweep's next check
		g.forget(id)
		return nil, h, api.NotFound("sandbox", id)
	}
	return s, h, nil
}

// remember records h, a box of k's found by scanning (sandboxes); no
// metadata or envs survive a gateway restart.
func (g *gateway) remember(k *apiKey, h computeapi.RunTargetHandle) *sandbox {
	t, hid, err := computeclient.SplitBoxHandle(h.Handle)
	if err != nil {
		return nil
	}
	id := sandboxID(h.Handle)
	g.mu.Lock()
	defer g.mu.Unlock()
	if s := g.sandboxes[id]; s != nil {
		return s
	}
	s := &sandbox{id: id, handle: h.Handle, target: t, hid: hid, template: "base", key: k}
	g.sandboxes[id] = s
	return s
}

func (g *gateway) forget(id string) {
	g.mu.Lock()
	delete(g.sandboxes, id)
	g.mu.Unlock()
}

// sizeOf is a binding's described size, for cpuCount and memoryMB.
func sizeOf(ctx context.Context, c *client.Client, target string) (cpu, memMB, diskMB int) {
	v, err := computeclient.DescribeRunTarget(ctx, c, target)
	if err != nil || v.Describe == nil || v.Describe.Size == nil {
		return 0, 0, 0
	}
	sz := v.Describe.Size
	return sz.CPU, sz.MemoryMB, sz.DiskGB * 1024
}

// detail is E2B's SandboxDetail and ListedSandbox. endAt is when the
// sandbox ends as things stand: a running one at its timeout, a paused one
// when its retention or its box's lease ends, whichever is first, which is
// its expiresAt too.
func (g *gateway) detail(s *sandbox, h computeapi.RunTargetHandle, cpu, mem, disk int) map[string]any {
	started := h.Acquired
	if started == "" {
		started = h.Created
	}
	md := s.metadata
	if md == nil {
		md = map[string]string{}
	}
	out := map[string]any{
		"templateID":             s.template,
		"sandboxID":              s.id,
		"clientID":               "potluck",
		"startedAt":              started,
		"endAt":                  h.ExpiresAt,
		"envdVersion":            s.versionOf(),
		"envdAccessToken":        accessToken(g.secret, s.key, s.id),
		"domain":                 g.cfg.Advertise,
		"cpuCount":               cpu,
		"memoryMB":               mem,
		"diskSizeMB":             disk,
		"metadata":               md,
		"state":                  "running",
		"lifecycle":              map[string]any{"autoResume": false, "onTimeout": onKill},
		"pausedRetentionSeconds": nil,
		"expiresAt":              nil,
	}
	rec, kept := g.life.get(s.id)
	if !kept {
		return out
	}
	out["lifecycle"] = map[string]any{"autoResume": false, "onTimeout": rec.OnTimeout}
	if rec.RetentionS > 0 {
		out["pausedRetentionSeconds"] = rec.RetentionS
	}
	switch {
	case rec.paused():
		out["state"], out["pauseMode"] = "paused", "full"
		if at, ok := rec.retentionEnd(); ok {
			if lease, ok := parseAt(h.ExpiresAt); !ok || at.Before(lease) {
				out["endAt"] = stamp(at)
			}
		}
		out["expiresAt"] = out["endAt"]
	case rec.EndAt != "":
		out["endAt"] = rec.EndAt
	}
	return out
}

func (g *gateway) get(w http.ResponseWriter, r *http.Request, k *apiKey, id string) {
	s, h, err := g.lookup(r.Context(), k, id)
	if err != nil {
		writeZm(w, err)
		return
	}
	g.known(r.Context(), s)
	cpu, mem, disk := sizeOf(r.Context(), k.c, s.target)
	writeJSON(w, http.StatusOK, g.detail(s, h, cpu, mem, disk))
}

// list answers GET /sandboxes and /v2/sandboxes: the key's sandboxes, newest
// first, filtered by ?metadata (k=v&...) and ?state, cut at ?limit. With no
// ?state, /sandboxes lists the running ones and /v2/sandboxes the paused
// ones too. Everything fits one page: no X-Next-Token.
func (g *gateway) list(w http.ResponseWriter, r *http.Request, k *apiKey) {
	q := r.URL.Query()
	states := map[string]bool{"running": true, "paused": strings.HasPrefix(r.URL.Path, "/v2/")}
	if st := q["state"]; len(st) > 0 {
		states = map[string]bool{}
		for _, v := range st {
			for _, p := range strings.Split(v, ",") {
				if p != "running" && p != "paused" {
					writeErr(w, http.StatusBadRequest, "state is running or paused")
					return
				}
				states[p] = true
			}
		}
	}
	var want url.Values
	if m := q.Get("metadata"); m != "" {
		var err error
		if want, err = url.ParseQuery(m); err != nil {
			writeErr(w, http.StatusBadRequest, "bad metadata filter")
			return
		}
	}
	limit := 0
	if l := q.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 0 {
			writeErr(w, http.StatusBadRequest, "bad limit")
			return
		}
		limit = n
	}
	ctx := r.Context()
	hs, skipped, err := sandboxes(ctx, k)
	if err != nil {
		writeZm(w, err)
		return
	}
	live := map[string]bool{}
	for _, h := range hs {
		if h.State == "ready" {
			live[sandboxID(h.Handle)] = true
		}
	}
	if len(skipped) == 0 { // every binding listed all of them: drop what has ended
		g.mu.Lock()
		for id, s := range g.sandboxes {
			if s.key == k && !live[id] {
				delete(g.sandboxes, id)
			}
		}
		g.mu.Unlock()
	}
	sizes := map[string][3]int{}
	out := []any{}
	for _, h := range hs {
		if !live[sandboxID(h.Handle)] {
			continue
		}
		s := g.remember(k, h)
		if s == nil || s.key != k || !metaMatch(s.metadata, want) {
			continue
		}
		rec, _ := g.life.get(s.id)
		state := "running"
		if rec.paused() {
			state = "paused"
		}
		if rec.EndedAt != "" || !states[state] { // one ended by the gateway's clock is gone, released or not
			continue
		}
		sz, ok := sizes[s.target]
		if !ok {
			c, m, d := sizeOf(ctx, k.c, s.target)
			sz = [3]int{c, m, d}
			sizes[s.target] = sz
		}
		out = append(out, g.detail(s, h, sz[0], sz[1], sz[2]))
		if limit > 0 && len(out) == limit {
			break
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func metaMatch(have map[string]string, want url.Values) bool {
	keys := make([]string, 0, len(want))
	for k := range want {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if v, ok := have[k]; !ok || v != want.Get(k) {
			return false
		}
	}
	return true
}

func (g *gateway) kill(w http.ResponseWriter, r *http.Request, k *apiKey, id string) {
	s, _, unlock, err := g.find(r.Context(), k, id)
	if err != nil {
		writeZm(w, err)
		return
	}
	defer unlock()
	if _, err := computeclient.ReleaseRunTarget(r.Context(), k.c, s.target, s.hid); err != nil {
		writeZm(w, err)
		return
	}
	g.drop(id)
	if rec, kept := g.life.get(id); kept { // a record that stays says the sandbox ended: nothing more is due for it
		rec.EndedAt = stamp(g.now())
		_ = g.life.put(id, rec)
	}
	w.WriteHeader(http.StatusNoContent)
}

// setTimeout is POST .../timeout ({"timeout"}) and .../refreshes
// ({"duration"}): the sandbox's timeout becomes now + that many seconds,
// within the binding's ttl_max_s (past it, bad_request): a renew of the
// box's lease, or for a sandbox the gateway runs by its own clock (lifecycle.go)
// its record's timeout. A paused sandbox has no timeout to set: 404, as E2B.
func (g *gateway) setTimeout(w http.ResponseWriter, r *http.Request, k *apiKey, id, field string) {
	var b map[string]int
	if err := decode(r, &b); err != nil {
		writeErr(w, http.StatusBadRequest, "bad body: %v", err)
		return
	}
	secs, ok := b[field]
	if field == "duration" && !ok {
		secs, ok = 60, true // E2B's refresh default
	}
	if !ok || !timeoutOK(secs) {
		writeErr(w, http.StatusBadRequest, "%s must be 1 to %d seconds", field, maxTimeoutS)
		return
	}
	s, h, unlock, err := g.find(r.Context(), k, id)
	if err != nil {
		writeZm(w, err)
		return
	}
	defer unlock()
	switch rec, kept := g.life.get(id); {
	case rec.paused():
		writeErr(w, http.StatusNotFound, "sandbox %s is paused: connect resumes it", id)
		return
	case kept:
		err = g.extend(r.Context(), s, rec, h, secs, false)
	default:
		_, err = computeclient.RenewRunTarget(r.Context(), k.c, s.target, s.hid, secs)
	}
	if err != nil {
		writeZm(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// connect is POST /sandboxes/{id}/connect and /v2/...: a running sandbox's
// Sandbox (200), its timeout raised to now + timeout if that is later; a
// paused sandbox is resumed for timeout seconds first (201). A /v2 connect
// that names no timeout means E2B's 300 seconds, and its timeout is 1 or
// more; the older route's may be 0, which leaves a running sandbox's as it is.
func (g *gateway) connect(w http.ResponseWriter, r *http.Request, k *apiKey, id string) {
	var b resumeBody
	if err := decode(r, &b); err != nil {
		writeErr(w, http.StatusBadRequest, "bad body: %v", err)
		return
	}
	v2 := strings.HasPrefix(r.URL.Path, "/v2/")
	timeout := 0
	switch {
	case b.Timeout != nil:
		timeout = *b.Timeout
	case v2:
		timeout = connectDefaultS
	}
	switch {
	case timeout < 0, int64(timeout) > maxTimeoutS, v2 && timeout == 0:
		writeErr(w, http.StatusBadRequest, "%s", badTimeout)
		return
	case b.AutoPause != nil:
		writeErr(w, http.StatusBadRequest, "a connect leaves a sandbox's autoPause as it is: the resume route sets it")
		return
	}
	ctx := r.Context()
	s, h, unlock, err := g.find(ctx, k, id)
	if err != nil {
		writeZm(w, err)
		return
	}
	defer unlock()
	rec, kept := g.life.get(id)
	if rec.paused() {
		switch why := b.refusal(); {
		case why != "":
			writeErr(w, http.StatusBadRequest, "%s", why)
		case timeout == 0:
			writeErr(w, http.StatusBadRequest, "a connect that resumes a paused sandbox names its timeout: 1 to %d seconds", maxTimeoutS)
		default:
			if err := g.wake(ctx, s, h, timeout, ""); err != nil {
				g.writeAdmit(w, err)
				return
			}
			writeJSON(w, http.StatusCreated, g.sandboxView(s))
		}
		return
	}
	g.known(ctx, s)
	if timeout > 0 {
		if kept {
			err = g.extend(ctx, s, rec, h, timeout, true)
		} else if exp, ok := parseAt(h.ExpiresAt); !ok || g.now().Add(time.Duration(timeout)*time.Second).After(exp) {
			_, err = computeclient.RenewRunTarget(ctx, k.c, s.target, s.hid, timeout)
		}
		if err != nil {
			writeZm(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, g.sandboxView(s))
}
