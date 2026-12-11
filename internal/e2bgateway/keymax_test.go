package e2bgateway

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
)

// stubDaemon is a client of a daemon that has the one box binding "b" and
// answers a list of its handles with handles (nil: the binding does not
// answer).
func stubDaemon(handles func(r *http.Request) *computeapi.RunTargetHandles) *client.Client {
	return client.WithHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(api.HeaderProtocol, api.Protocol)
		if !strings.HasSuffix(r.URL.Path, "/handles") {
			api.WriteJSON(w, http.StatusOK, computeapi.RunTargetList{Targets: []computeapi.RunTargetView{{RunTarget: computeapi.RunTarget{Name: "b", Kind: "box"}}}})
			return
		}
		if l := handles(r); l != nil {
			api.WriteJSON(w, http.StatusOK, l)
			return
		}
		api.WriteError(w, api.Errorf(api.CodeUnavailable, "no"))
	}))
}

// capped is a harness with testKey and testKey2 and --key-sandboxes max.
func capped(t *testing.T, max int) *harness {
	t.Helper()
	h := newHarness(t)
	h.g.cfg.KeyMax = max
	h.twoKeys(t)
	return h
}

// TestKeySandboxes: with --key-sandboxes a key holds that many live
// sandboxes at most, each key its own though they share one actor; a create
// past it is 429 and makes no box, in a gateway that started again too; a
// sandbox that ended frees its place; and a create that repeats its
// Idempotency-Key at the limit is the sandbox it made.
func TestKeySandboxes(t *testing.T) {
	h := capped(t, 2)
	live := func(key string) []string {
		t.Helper()
		return ids(t, h.do(t, "GET", "/v2/sandboxes", "", map[string]string{"X-API-Key": key}, nil))
	}
	w, first, _ := h.createAs(t, testKey, "one")
	if w.Code != 201 {
		t.Fatalf("create: %d %s", w.Code, w.Body)
	}
	if w, _, _ = h.createAs(t, testKey, ""); w.Code != 201 {
		t.Fatalf("a second create: %d %s", w.Code, w.Body)
	}
	for _, again := range []bool{false, true} { // in the same gateway, and in one started again
		if again {
			h.restart(t)
		}
		if w, _, _ = h.createAs(t, testKey, ""); w.Code != http.StatusTooManyRequests || !strings.Contains(w.Body.String(), "runs 2 sandboxes") {
			t.Fatalf("a create past the key's two (gateway started again: %v): %d %s", again, w.Code, w.Body)
		}
		if l := live(testKey); len(l) != 2 {
			t.Fatalf("the refused create left the key with %v", l)
		}
		if w, id, _ := h.createAs(t, testKey, "one"); w.Code != 201 || id != first {
			t.Fatalf("the first create's Idempotency-Key at the limit (gateway started again: %v): %d %s, want %s", again, w.Code, w.Body, first)
		}
	}
	if w, _, _ = h.createAs(t, testKey2, ""); w.Code != 201 {
		t.Fatalf("another key's create: %d %s", w.Code, w.Body)
	}
	if w = h.do(t, "DELETE", "/sandboxes/"+first, "", map[string]string{"X-API-Key": testKey}, nil); w.Code != 204 {
		t.Fatalf("kill: %d %s", w.Code, w.Body)
	}
	if w, _, _ = h.createAs(t, testKey, ""); w.Code != 201 {
		t.Fatalf("a create after one of the two ended: %d %s", w.Code, w.Body)
	}
	if w, _, _ = h.createAs(t, testKey, ""); w.Code != http.StatusTooManyRequests {
		t.Fatalf("a create past the key's two again: %d %s", w.Code, w.Body)
	}
}

// TestKeySandboxesAtOnce: creates sent at one moment do not pass the limit
// together, and none is refused that fits.
func TestKeySandboxesAtOnce(t *testing.T) {
	h := capped(t, 3)
	codes := make([]int, 8)
	var wg sync.WaitGroup
	for i := range codes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w, _, _ := h.createAs(t, testKey, "")
			codes[i] = w.Code
		}()
	}
	wg.Wait()
	made, refused := 0, 0
	for _, c := range codes {
		switch c {
		case 201:
			made++
		case http.StatusTooManyRequests:
			refused++
		}
	}
	l := ids(t, h.do(t, "GET", "/v2/sandboxes", "", map[string]string{"X-API-Key": testKey}, nil))
	if made != 3 || refused != 5 || len(l) != 3 {
		t.Fatalf("8 creates at once under a limit of 3: %v, live %v; want three 201 and five 429", codes, l)
	}
	// Each create gave its place back: the three boxes count once.
	if w := h.do(t, "DELETE", "/sandboxes/"+l[0], "", map[string]string{"X-API-Key": testKey}, nil); w.Code != 204 {
		t.Fatalf("kill: %d %s", w.Code, w.Body)
	}
	if w, _, _ := h.createAs(t, testKey, ""); w.Code != 201 {
		t.Fatalf("a create after one of the three ended: %d %s", w.Code, w.Body)
	}
}

// TestKeySandboxesOff: without --key-sandboxes the gateway refuses none and
// counts nothing; a negative one, or one a list of a binding's handles could
// not count to, is refused at start.
func TestKeySandboxesOff(t *testing.T) {
	h := capped(t, 0)
	for i := range 3 {
		if w, _, _ := h.createAs(t, testKey, ""); w.Code != 201 {
			t.Fatalf("create %d with no limit: %d %s", i, w.Code, w.Body)
		}
	}
	cfg := h.g.cfg
	for _, max := range []int{-1, computeapi.HandleListMax} {
		cfg.KeyMax = max
		if _, err := newGateway(cfg, h.owner); err == nil || !strings.Contains(err.Error(), "--key-sandboxes") {
			t.Fatalf("a gateway with --key-sandboxes %d: %v", max, err)
		}
	}
	cfg.KeyMax = computeapi.HandleListMax - 1
	if _, err := newGateway(cfg, h.owner); err != nil {
		t.Fatalf("a gateway with --key-sandboxes %d: %v", cfg.KeyMax, err)
	}
}

// TestKeySandboxesPlanted: a key's sandboxes are those its own zm address
// made. A box another member of the pool acquires with the key's tag in its
// request id takes none of the key's places, is not in its list, cannot be
// read or killed with the key, and is no part of its usage.
func TestKeySandboxesPlanted(t *testing.T) {
	h := capped(t, 1)
	ctx := context.Background()
	tok, err := h.owner.MintToken(ctx, api.MintTokenRequest{As: "mallory", Project: "acme", Role: "member"})
	if err != nil {
		t.Fatal(err)
	}
	mallory := client.WithHandler(h.dm.Handler)
	mallory.Token, mallory.Project, mallory.ProjectFrom = tok.Secret, "acme", "flag"
	k := h.g.keys[0]
	var planted []computeapi.RunTargetHandle
	for _, id := range []string{keyTag(k) + "planted", "x-" + keyTag(k) + "planted"} {
		_, p, err := computeclient.AcquireBox(ctx, mallory, computeclient.BoxWant{}, computeapi.AcquireRunTargetRequest{TTLS: 60, RequestID: id}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(p.RequestID, keyTag(k)) || p.Actor == "" {
			t.Fatalf("the planted box: %+v", p)
		}
		planted = append(planted, p)
	}
	hdr := map[string]string{"X-API-Key": testKey}
	w, own, _ := h.createAs(t, testKey, "")
	if w.Code != 201 {
		t.Fatalf("the key's first create beside two planted boxes: %d %s", w.Code, w.Body)
	}
	if w, _, _ = h.createAs(t, testKey, ""); w.Code != http.StatusTooManyRequests {
		t.Fatalf("the key's second create under a limit of one: %d %s", w.Code, w.Body)
	}
	for _, again := range []bool{false, true} { // from memory, and by scanning in a gateway started again
		if again {
			h.restart(t)
		}
		if l := ids(t, h.do(t, "GET", "/v2/sandboxes", "", hdr, nil)); len(l) != 1 || l[0] != own {
			t.Fatalf("the key's list (gateway started again: %v): %v, want %s", again, l, own)
		}
		for _, p := range planted {
			if w := h.do(t, "GET", "/sandboxes/"+sandboxID(p.Handle), "", hdr, nil); w.Code != http.StatusNotFound {
				t.Fatalf("the key reads a planted box (gateway started again: %v): %d %s", again, w.Code, w.Body)
			}
			if w := h.do(t, "DELETE", "/sandboxes/"+sandboxID(p.Handle), "", hdr, nil); w.Code != http.StatusNotFound {
				t.Fatalf("the key kills a planted box (gateway started again: %v): %d %s", again, w.Code, w.Body)
			}
		}
	}
	for _, p := range planted {
		target, hid, _ := computeclient.SplitBoxHandle(p.Handle)
		if rel, err := computeclient.ReleaseRunTarget(ctx, mallory, target, hid); err != nil || !rel.Released {
			t.Fatalf("the planted box was gone, or its release failed: %+v %v", rel, err)
		}
	}
	if w := h.do(t, "DELETE", "/sandboxes/"+own, "", hdr, nil); w.Code != 204 {
		t.Fatalf("kill: %d %s", w.Code, w.Body)
	}
	for end := time.Now().Add(30 * time.Second); ; time.Sleep(100 * time.Millisecond) { // rows are written as boxes end
		all, err := computeclient.Usage(ctx, h.owner, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(all.Boxes) == 3 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("the usage record has %d rows, want the three boxes'", len(all.Boxes))
		}
	}
	want := []keyUse{{Key: k.name, Size: "micro", Sandboxes: 1, BilledMinutes: 1}}
	if got, err := keyUsage(ctx, h.g.keys, time.Unix(0, 0), time.Time{}); err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("usage by key: %+v, %v; want %+v", got, err, want)
	}
}

// TestKeySandboxesCount: what admit counts. A key's sandbox is one whether
// it is a create in flight, a live box, or both; a create that repeats a
// request id in flight is the same one, and holds its place until each has
// given it back; another key's boxes are not this key's, nor is a box
// another actor acquired with this key's tag.
func TestKeySandboxesCount(t *testing.T) {
	k, other := &apiKey{name: "k"}, &apiKey{name: "o"}
	var live []computeapi.RunTargetHandle
	box := func(actor string, of *apiKey, request string) computeapi.RunTargetHandle {
		return computeapi.RunTargetHandle{Actor: actor, RequestID: "tag-" + keyTag(of) + request, State: "ready"}
	}
	k.c = stubDaemon(func(*http.Request) *computeapi.RunTargetHandles {
		return &computeapi.RunTargetHandles{Handles: live, Actor: "door"}
	})
	g := &gateway{cfg: gatewayConfig{KeyMax: 2}, life: newLifecycle(t.TempDir())}
	place := func(request string) func() {
		t.Helper()
		done, err := g.admit(context.Background(), k, keyTag(k)+request, true)
		if err != nil {
			t.Fatalf("a place for %s: %v", request, err)
		}
		return done
	}
	full := func(when string) {
		t.Helper()
		if _, err := g.admit(context.Background(), k, keyTag(k)+"extra", true); !errors.Is(err, errKeyMax) {
			t.Fatalf("a third sandbox %s: %v", when, err)
		}
	}
	live = []computeapi.RunTargetHandle{box("door", other, "x"), box("door", other, "y"), box("door", other, "z"),
		box("mallory", k, "p"), box("mallory", k, "q"), box("", k, "s")}
	r1, r2 := place("r1"), place("r2")
	full("with two creates in flight")
	r1again := place("r1") // the same sandbox as the create it repeats
	r1()
	full("while a create that repeated r1's request id still runs")
	r1again()
	live = append(live, box("door", k, "r2")) // r2's box is made, its create not yet answered: one sandbox
	r3 := place("r3")
	full("with a create in flight whose box is made, and another")
	r2()
	r3()
	live = append(live, box("door", k, "r3"))
	full("with two live boxes")
	place("r3")() // a repeat of a live sandbox's request id is that sandbox
	live = live[:len(live)-1]
	place("more")
	full("with a live box and a create in flight")
}

// TestKeySandboxesUncounted: a key whose sandboxes cannot be counted (a
// binding does not answer, or the daemon does not) gets no place; a binding
// that is gone since it was listed holds none of them.
func TestKeySandboxesUncounted(t *testing.T) {
	for _, tc := range []struct {
		name    string
		targets string // the code the bindings' list fails with ("": it answers)
		handles string // and a binding's handles
		says    string // what the refusal names ("": a place is given)
	}{{"a binding does not answer", "", api.CodeUnavailable, "b: unavailable: no"}, {"the daemon does not answer", api.CodeUnavailable, "", "no"},
		{"a binding is gone", "", api.CodeNotFound, ""}} {
		c := client.WithHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set(api.HeaderProtocol, api.Protocol)
			fails, body := tc.targets, any(computeapi.RunTargetList{Targets: []computeapi.RunTargetView{{RunTarget: computeapi.RunTarget{Name: "b", Kind: "box"}}}})
			if strings.HasSuffix(r.URL.Path, "/handles") {
				fails, body = tc.handles, computeapi.RunTargetHandles{Actor: "door"}
			}
			if fails != "" {
				api.WriteError(w, api.Errorf(fails, "no"))
				return
			}
			api.WriteJSON(w, http.StatusOK, body)
		}))
		g := &gateway{cfg: gatewayConfig{KeyMax: 5}, life: newLifecycle(t.TempDir())}
		done, err := g.admit(context.Background(), &apiKey{name: "k", c: c}, "r1", true)
		if tc.says == "" {
			if err != nil || done == nil {
				t.Fatalf("%s: err=%v, a place given: %v; want a place", tc.name, err, done != nil)
			}
			continue
		}
		if err == nil || errors.Is(err, errKeyMax) || done != nil || !strings.Contains(err.Error(), tc.says) {
			t.Fatalf("%s: err=%v, a place given: %v; want a refusal that says %q", tc.name, err, done != nil, tc.says)
		}
	}
}

// TestKeySandboxesListCut: the gateway asks each binding for the key's own
// live handles, by its tag. A list the daemon says it cut may be a part of
// them, and one that does not say whose handles it is (a daemon that does
// not list by request id) may be anyone's newest, so the key's sandboxes
// cannot be counted and the create is refused.
func TestKeySandboxesListCut(t *testing.T) {
	k := &apiKey{name: "k"}
	l := computeapi.RunTargetHandles{Actor: "door"}
	for range 3 {
		l.Handles = append(l.Handles, computeapi.RunTargetHandle{Target: "b", Actor: "door", RequestID: "tag-" + keyTag(k) + "x", State: "ready"})
	}
	var asked string
	k.c = stubDaemon(func(r *http.Request) *computeapi.RunTargetHandles {
		asked = r.URL.RawQuery
		return &l
	})
	g := &gateway{cfg: gatewayConfig{KeyMax: 5}, life: newLifecycle(t.TempDir())}
	refused := func(when string) {
		t.Helper()
		done, err := g.admit(context.Background(), k, "r1", true)
		if err == nil || errors.Is(err, errKeyMax) || !api.IsCode(err, api.CodeUnavailable) || done != nil {
			t.Fatalf("%s: err=%v, a place given: %v", when, err, done != nil)
		}
	}
	done, err := g.admit(context.Background(), k, "r1", true)
	if err != nil {
		t.Fatalf("a whole list: %v", err)
	}
	done()
	if want := "live=1&request=" + keyTag(k); asked != want {
		t.Fatalf("the gateway asked the binding's handles with %q, want %q", asked, want)
	}
	l.Truncated = true
	refused("a list the daemon says it cut")
	l.Truncated, l.Actor = false, ""
	refused("a list that does not say whose handles it is")
}

// TestScans: the gateway's list, and its search for a sandbox it does not
// remember, ask each binding for the key's own live handles by its tag, as
// the count does, so neither reads the newest of everyone's. Of what comes
// back, only the boxes of the address the daemon says the list is of are
// the key's; a list that does not say whose it is is refused. A list the
// daemon cut is a part of the key's sandboxes, so what the gateway remembers
// of one that is not in it stays.
func TestScans(t *testing.T) {
	k := &apiKey{key: testKey, name: "k"}
	own := computeapi.RunTargetHandle{Handle: "box:b/own", Target: "b", Actor: "door", RequestID: "tag-" + keyTag(k) + "x", State: "ready"}
	planted := computeapi.RunTargetHandle{Handle: "box:b/planted", Target: "b", Actor: "mallory", RequestID: "tag-" + keyTag(k) + "y", State: "ready"}
	actor, cut := "door", false
	var asked []string
	k.c = stubDaemon(func(r *http.Request) *computeapi.RunTargetHandles {
		asked = append(asked, r.URL.RawQuery)
		return &computeapi.RunTargetHandles{Handles: []computeapi.RunTargetHandle{planted, own}, Actor: actor, Truncated: cut}
	})
	get := func(path string) *httptest.ResponseRecorder {
		g := &gateway{keys: []*apiKey{k}, life: newLifecycle(t.TempDir()), sandboxes: map[string]*sandbox{}} // one that remembers nothing
		r := httptest.NewRequest("GET", path, nil)
		r.Header.Set("X-API-Key", testKey)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		return w
	}
	if l := ids(t, get("/v2/sandboxes")); len(l) != 1 || l[0] != sandboxID(own.Handle) {
		t.Fatalf("the key's list: %v, want its own box only", l)
	}
	if w := get("/sandboxes/" + sandboxID(planted.Handle)); w.Code != http.StatusNotFound {
		t.Fatalf("the search for another actor's box with the key's tag: %d %s", w.Code, w.Body)
	}
	if want := "live=1&request=" + keyTag(k); len(asked) != 2 || asked[0] != want || asked[1] != want {
		t.Fatalf("the list and the search asked the binding's handles with %q, want %q twice", asked, want)
	}
	past := computeapi.RunTargetHandle{Handle: "box:b/past", Target: "b", Actor: "door", RequestID: "tag-" + keyTag(k) + "z", State: "ready"}
	for _, cut = range []bool{true, false} {
		g := &gateway{keys: []*apiKey{k}, life: newLifecycle(t.TempDir()), sandboxes: map[string]*sandbox{}}
		g.remember(k, past)
		r := httptest.NewRequest("GET", "/v2/sandboxes", nil)
		r.Header.Set("X-API-Key", testKey)
		w := httptest.NewRecorder()
		g.ServeHTTP(w, r)
		if l := ids(t, w); len(l) != 1 || l[0] != sandboxID(own.Handle) {
			t.Fatalf("the key's list (cut: %v): %v, want its own box", cut, l)
		}
		if _, kept := g.sandboxes[sandboxID(past.Handle)]; kept != cut {
			t.Fatalf("a sandbox the list lacks is remembered after it: %v (the daemon cut the list: %v)", kept, cut)
		}
	}
	actor = ""
	for _, path := range []string{"/v2/sandboxes", "/sandboxes/" + sandboxID(own.Handle)} {
		if w := get(path); w.Code != http.StatusServiceUnavailable || !strings.Contains(w.Body.String(), "older than this gateway") {
			t.Fatalf("%s over a list that does not say whose handles it is: %d %s", path, w.Code, w.Body)
		}
	}
}

// dial is the dialer of a command run beside h: its state directory
// and its daemon.
func (h *harness) dial(string, string) (string, *client.Client, error) {
	return h.g.cfg.StateDir, h.owner, nil
}

// stderrOf is what f writes to standard error.
func stderrOf(t *testing.T, f func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stderr
	os.Stderr = w
	func() {
		defer func() { os.Stderr = old }()
		f()
	}()
	w.Close()
	b, _ := io.ReadAll(r)
	return string(b)
}

// TestServeKeySandboxes: the serving command hands --key-sandboxes to the
// gateway, which refuses a number it cannot hold a key to. A certificate
// that is not there ends each run before it listens.
func TestServeKeySandboxes(t *testing.T) {
	h := newHarness(t)
	run := func(n string) (int, string) {
		var code int
		said := stderrOf(t, func() {
			code = serve([]string{"--key-sandboxes", n, "--tls-cert", filepath.Join(h.home, "no-cert"), "--tls-key", filepath.Join(h.home, "no-key")}, h.dial)
		})
		return code, said
	}
	if code, said := run("500"); code != 1 || !strings.Contains(said, "--key-sandboxes is the most") {
		t.Fatalf("--key-sandboxes 500: exit %d, %q", code, said)
	}
	if code, said := run("499"); code != 1 || strings.Contains(said, "--key-sandboxes") || !strings.Contains(said, "no-cert") {
		t.Fatalf("--key-sandboxes 499 with no certificate: exit %d, %q", code, said)
	}
}
