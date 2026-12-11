package runtarget_test

import (
	"archive/zip"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/runtarget"
)

// tarSize is the size of zip's image.tar.
func tarSize(t *testing.T, z []byte) int64 {
	t.Helper()
	zr, err := zip.NewReader(bytes.NewReader(z), int64(len(z)))
	if err != nil {
		t.Fatal(err)
	}
	return int64(zr.File[0].UncompressedSize64)
}

// dockerLog is what the fake engine was asked, one call a line.
func (f *followFixture) dockerLog(t *testing.T) string {
	t.Helper()
	b, _ := os.ReadFile(filepath.Join(f.docker, "log"))
	return string(b)
}

// fetchDirEmpty says nothing is left in the lender's download directory.
func (f *followFixture) fetchDirEmpty(t *testing.T) bool {
	t.Helper()
	es, _ := os.ReadDir(filepath.Join(f.home, runtarget.FetchDir))
	return len(es) == 0
}

// heldNames are the images and tags the fake engine holds.
func (f *followFixture) heldNames(t *testing.T) []string {
	t.Helper()
	es, _ := os.ReadDir(filepath.Join(f.docker, "held"))
	var out []string
	for _, e := range es {
		out = append(out, e.Name())
	}
	return out
}

// A recipe set without --artifact is never followed: no registry is asked
// (the engine would send the owner's stored logins), and the image is not
// lent though Docker already holds it under the owner's tag and pin.
func TestRecipeWithoutSourceIsNeverPulledOrLent(t *testing.T) {
	f := newFollowFixture(t, "box-any-image")
	f.bind(t, "pool-c4m16", []string{refImage("11")})
	f.load(t, snapshotPin("a"))   // the owner's own image, at its pin
	f.load(t, "snapshot:private") // and under the owner's tag
	f.set(t, "oncall", snapshotPin("a"))
	f.beat(t)
	f.beat(t)
	if got := f.advertised(t, f.p.ID, "pool-c4m16"); slices.Contains(got, snapshotPin("a")) {
		t.Fatalf("lent a recipe image with no source: %v", got)
	}
	log := f.dockerLog(t)
	for _, verb := range []string{"pull", "manifest", "load", "login"} {
		for _, line := range strings.Split(log, "\n") {
			if strings.HasPrefix(line, verb) {
				t.Errorf("the engine was asked to %s: %q", verb, line)
			}
		}
	}
	v := f.view(t, "pool-c4m16")
	if v.Followed == nil || len(v.Followed.Missing) != 1 || v.Followed.Missing[0].Why != "no source: set the recipe with --artifact" {
		t.Errorf("status: %+v", v.Followed)
	}
	if _, err := f.acquire(t, f.p.ID, "pool-c4m16", f.dbArgs("r1", "oncall", snapshotPin("a"))); err == nil {
		t.Error("a database acquire for it booted")
	}
	if !f.holds(snapshotPin("a")) {
		t.Error("removed the owner's image")
	}
}

// Acceptance b: links good for 20 s and one request each, and the store
// drops the connection every 100 kB of a 1 MB zip (100 MB of a 2 GB one,
// scaled): the download completes by resuming with fresh links, the hash
// matches and the image is lent. No link is used twice.
func TestArtifactDownloadResumesAcrossDrops(t *testing.T) {
	f := newFollowFixture(t, "")
	f.bind(t, "pool-c4m16", []string{refImage("11")})
	f.gh.dropEvery = 100 << 10
	z := imageZip(t, snapshotPin("a"), 1<<20, "", false)
	f.publishZip(t, snapshotPin("a"), z)
	f.set(t, "oncall", snapshotPin("a"))
	f.beat(t)
	if got := f.advertised(t, f.p.ID, "pool-c4m16"); !slices.Contains(got, snapshotPin("a")) {
		t.Fatalf("not lent: %v", got)
	}
	f.gh.mu.Lock()
	gets, fulls, links := f.gh.gets, f.gh.fulls, len(f.gh.sigs)
	f.gh.mu.Unlock()
	if want := len(z)/(100<<10) + 1; gets < want || fulls != 1 {
		t.Errorf("store answers: %d (%d whole), want at least %d with one whole", gets, fulls, want)
	}
	if links < gets {
		t.Errorf("%d links for %d requests: a link was used twice", links, gets)
	}
	if !f.fetchDirEmpty(t) {
		t.Error("the zip was left on disk")
	}
	if mints, revokes := f.gh.counts(); mints != revokes {
		t.Errorf("tokens minted %d, revoked %d", mints, revokes)
	}
}

// Acceptance c: a zip that is not the artifact GitHub named, a zip without
// image.tar, an archive naming another digest, and an engine that loads it
// without the digest: nothing is lent, nothing is left on disk or in
// Docker.
func TestArtifactThatDoesNotCheckLeavesNothing(t *testing.T) {
	other := "sha256:" + strings.Repeat("9", 64)
	for _, tc := range []struct {
		name, why string
		zip       func(t *testing.T) []byte
		lie       bool   // GitHub names another sha256
		engine    string // a file in the fake engine's state
	}{
		{name: "wrong zip hash", why: "the download is not the artifact GitHub named", lie: true},
		{name: "no image.tar", why: "the artifact holds no image.tar", zip: func(t *testing.T) []byte { return imageZip(t, snapshotPin("a"), 4096, "", true) }},
		{name: "another digest", why: "loaded image is not the recipe's digest", zip: func(t *testing.T) []byte { return imageZip(t, snapshotPin("a"), 4096, other, false) }},
		{name: "loads without the digest", why: "loaded image is not the recipe's digest", engine: "nodigest"},
		{name: "image.tar longer than its header says", why: "the download is not the artifact GitHub named", zip: func(t *testing.T) []byte { return overlongZip(t, snapshotPin("a"), 64<<10) }},
		{name: "names the follow's own tag", why: "loaded image is not the recipe's digest", zip: func(t *testing.T) []byte {
			return taggedZip(t, snapshotPin("a"), "potluck-follow-"+strings.Repeat("b", 12), 4096, "", false)
		}},
		{name: "no containerd store", why: "this Docker does not use the containerd image store: a loaded image would not keep its digest", engine: "nocontainerd"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFollowFixture(t, "")
			f.bind(t, "pool-c4m16", []string{refImage("11")})
			z := imageZip(t, snapshotPin("a"), 4096, "", false)
			if tc.zip != nil {
				z = tc.zip(t)
			}
			a := f.publishZip(t, snapshotPin("a"), z)
			if tc.lie {
				a.digest = "sha256:" + strings.Repeat("0", 64)
			}
			if tc.engine != "" {
				if err := os.WriteFile(filepath.Join(f.docker, tc.engine), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before := f.heldNames(t)
			f.set(t, "oncall", snapshotPin("a"))
			f.beat(t)
			if got := f.advertised(t, f.p.ID, "pool-c4m16"); slices.Contains(got, snapshotPin("a")) {
				t.Fatalf("lent: %v", got)
			}
			if after := f.heldNames(t); !slices.Equal(before, after) {
				t.Errorf("left in Docker: %v, was %v", after, before)
			}
			if !f.fetchDirEmpty(t) {
				t.Error("left on disk")
			}
			v := f.view(t, "pool-c4m16")
			if v.Followed == nil || len(v.Followed.Missing) != 1 || v.Followed.Missing[0].Why != tc.why {
				t.Errorf("status: %+v", v.Followed)
			}
		})
	}
}

// Every snapshot archive carries the same tag (:test). The follow holds
// each image under a name of its own, so loading one never takes the other
// away: both pins stay held, the follow settles, and many later passes load
// nothing more.
func TestArtifactsSharingATagBothStayHeld(t *testing.T) {
	f := newFollowFixture(t, "")
	f.bind(t, "pool-c4m16", []string{refImage("11")})
	f.publish(t, snapshotPin("a"))
	f.set(t, "oncall", snapshotPin("a"))
	f.beat(t)
	f.publish(t, snapshotPin("b"))
	f.set(t, "oncall", snapshotPin("b"))
	f.beat(t)
	loads := func() (n int) {
		for _, l := range strings.Split(f.dockerLog(t), "\n") {
			if l == "load" {
				n++
			}
		}
		return n
	}
	if n := loads(); n != 2 {
		t.Errorf("%d loads for two images", n)
	}
	for range 200 {
		f.beat(t)
	}
	if n := loads(); n != 2 {
		t.Errorf("%d loads after 200 more passes, want the 2 of the first", n)
	}
	if !f.holds(snapshotPin("a")) || !f.holds(snapshotPin("b")) {
		t.Errorf("held: a %v b %v, want both", f.holds(snapshotPin("a")), f.holds(snapshotPin("b")))
	}
	if f.holds("snapshot:test") {
		t.Error("the archive's own tag is still held")
	}
	if got, want := f.advertised(t, f.p.ID, "pool-c4m16"), []string{refImage("11"), snapshotPin("b"), snapshotPin("a")}; !slices.Equal(got, want) {
		t.Errorf("advert: %v, want %v", got, want)
	}
}

// docker load moves every tag image.tar names. A tag Docker holds that is
// not on an image the follow loaded itself is the owner's: the fetch is
// refused before the load, the tag stays where the owner put it, and
// nothing is lent or left behind.
func TestArtifactNeverMovesTheOwnersTag(t *testing.T) {
	ownerDigest := "sha256:" + strings.Repeat("9", 64)
	f := newFollowFixture(t, "")
	f.bind(t, "pool-c4m16", []string{refImage("11")})
	f.tag(t, "snapshot:test", ownerDigest)
	before := f.heldNames(t)
	f.publish(t, snapshotPin("a"))
	f.set(t, "oncall", snapshotPin("a"))
	f.beat(t)
	if got := f.advertised(t, f.p.ID, "pool-c4m16"); slices.Contains(got, snapshotPin("a")) {
		t.Fatalf("lent: %v", got)
	}
	if b, _ := os.ReadFile(filepath.Join(f.docker, "held", dockerKey("snapshot:test"))); string(b) != "snapshot "+ownerDigest {
		t.Errorf("the owner's snapshot:test now names %q", b)
	}
	if after := f.heldNames(t); !slices.Equal(before, after) {
		t.Errorf("left in Docker: %v, was %v", after, before)
	}
	if strings.Contains(f.dockerLog(t), "load") {
		t.Error("docker load ran")
	}
	if !f.fetchDirEmpty(t) {
		t.Error("left on disk")
	}
	v := f.view(t, "pool-c4m16")
	if v.Followed == nil || len(v.Followed.Missing) != 1 || v.Followed.Missing[0].Why != "image.tar would move a tag Docker already holds for another image" {
		t.Errorf("status: %+v", v.Followed)
	}
}

// Acceptance d: short of room for the current recipe's image, the previous
// one is removed first when that is enough; when it is not, nothing is
// removed, the status says no room and the previous stays lent.
func TestArtifactRoomDropsThePreviousFirst(t *testing.T) {
	for _, enough := range []bool{true, false} {
		t.Run(map[bool]string{true: "dropping the previous is enough", false: "still short"}[enough], func(t *testing.T) {
			f := newFollowFixture(t, "")
			f.bind(t, "pool-c4m16", []string{refImage("11")})
			f.publish(t, snapshotPin("a"))
			f.set(t, "oncall", snapshotPin("a"))
			f.beat(t)
			tarA := tarSize(t, imageZip(t, snapshotPin("a"), 4096, "", false))
			zb := imageZip(t, snapshotPin("b"), 5120, "", false) // room for b alone, not for b and a
			needB := int64(len(zb)) + tarSize(t, zb)
			base := needB + tarA/2
			if !enough {
				base = needB - 1
			}
			// Free space: base, less what the engine holds.
			var mu sync.Mutex
			free := func(string) (uint64, bool) {
				mu.Lock()
				defer mu.Unlock()
				var used int64
				es, _ := os.ReadDir(filepath.Join(f.docker, "blobs"))
				for _, e := range es {
					if i, err := e.Info(); err == nil {
						used += i.Size()
					}
				}
				return uint64(max(0, base-used)), true
			}
			f.svc.SetFetchSeams(f.gh.client(), []time.Duration{time.Millisecond}, time.Hour, 10*time.Second, free)
			f.publishZip(t, snapshotPin("b"), zb)
			f.set(t, "oncall", snapshotPin("b"))
			f.beat(t)
			got := f.advertised(t, f.p.ID, "pool-c4m16")
			if enough {
				if !slices.Contains(got, snapshotPin("b")) || f.holds(snapshotPin("a")) {
					t.Errorf("advert %v, a still in Docker %v: want b lent, a removed", got, f.holds(snapshotPin("a")))
				}
				return
			}
			if slices.Contains(got, snapshotPin("b")) || !slices.Contains(got, snapshotPin("a")) || !f.holds(snapshotPin("a")) {
				t.Errorf("advert %v: want a (the previous) still lent, b not", got)
			}
			v := f.view(t, "pool-c4m16")
			if v.Followed == nil || !slices.ContainsFunc(v.Followed.Missing, func(m computeapi.FollowedMissing) bool {
				return m.Image == snapshotPin("b") && m.Why == "no room"
			}) {
				t.Errorf("status: %+v", v.Followed)
			}
		})
	}
}

// One answer carries up to 32 recipes, each with its own mint budget: the
// authority as a whole still mints under the App's 5,000 tokens an hour,
// however hard every recipe is driven.
func TestArtifactMintsStayUnderTheAppLimit(t *testing.T) {
	f := newFollowFixture(t, "")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	f.svc.SetNow(func() time.Time { return now })
	ctx := context.Background()
	for range 3600 {
		for r := range 32 {
			_ = f.svc.MintRepoTokenForTest(ctx, f.p.ID, fmt.Sprintf("db%02d", r), sourceRepo)
		}
		now = now.Add(time.Second)
	}
	if mints, _ := f.gh.counts(); mints >= 5000 || mints < 3000 {
		t.Errorf("%d mints in an hour: want under the App's 5,000, and not starved", mints)
	}
}

// Acceptance e: an expired artifact: the lender and sandbox database say so,
// and the authority asks GitHub no more however often the lender beats.
func TestArtifactExpiredMakesNoRetryStorm(t *testing.T) {
	f := newFollowFixture(t, "")
	f.bind(t, "pool-c4m16", []string{refImage("11")})
	f.publish(t, snapshotPin("a"))
	f.set(t, "oncall", snapshotPin("a"))
	f.unpublish(t, snapshotPin("a")) // gone before any lender fetched it
	f.beat(t)
	f.beat(t)
	mints, _ := f.gh.counts()
	for range 20 {
		f.beat(t)
	}
	if now, revokes := f.gh.counts(); now != mints || revokes != now {
		t.Errorf("tokens minted %d then %d over 20 beats (revoked %d)", mints, now, revokes)
	}
	v := f.view(t, "pool-c4m16")
	if v.Followed == nil || len(v.Followed.Missing) != 1 || v.Followed.Missing[0].Why != "source expired, waits for the next publish" {
		t.Errorf("host status: %+v", v.Followed)
	}
	l, err := computeclient.Databases(context.Background(), f.owner)
	if err != nil {
		t.Fatal(err)
	}
	if len(l.Databases) != 1 || l.Databases[0].Source == nil || l.Databases[0].Source.State != "source expired, waits for the next publish" {
		t.Errorf("sandbox database: %+v", l.Databases)
	}
}

// Acceptance f: four bindings on one machine follow one image with one
// download and one load.
func TestArtifactFetchedOncePerMachine(t *testing.T) {
	f := newFollowFixture(t, "")
	names := []string{"pool-c1m2", "pool-c2m4", "pool-c4m16", "pool-c8m32"}
	for _, n := range names {
		f.bind(t, n, []string{refImage("11")})
	}
	f.publish(t, snapshotPin("a"))
	f.set(t, "oncall", snapshotPin("a"))
	f.beat(t)
	for _, n := range names {
		if got := f.advertised(t, f.p.ID, n); !slices.Contains(got, snapshotPin("a")) {
			t.Errorf("%s does not lend it: %v", n, got)
		}
	}
	if f.gh.fulls != 1 || strings.Count(f.dockerLog(t), "load\n") != 1 {
		t.Errorf("downloads %d, loads %d: want one each", f.gh.fulls, strings.Count(f.dockerLog(t), "load\n"))
	}
}

// Acceptance g: no token, link or signature is written anywhere: not in the
// logs, the lender's state, the authority's store, the status or the
// authority's record of the lender's report; and a failing download's
// error names none.
func TestArtifactSecretsAreWrittenNowhere(t *testing.T) {
	f := newFollowFixture(t, "")
	var logs bytes.Buffer
	var lmu sync.Mutex
	f.svc.SetLog(slog.New(slog.NewTextHandler(lockedWriter{&logs, &lmu}, nil)))
	f.bind(t, "pool-c4m16", []string{refImage("11")})
	f.gh.dropEvery = 50 << 10
	f.publishZip(t, snapshotPin("a"), imageZip(t, snapshotPin("a"), 300<<10, "", false))
	f.set(t, "oncall", snapshotPin("a"))
	f.beat(t)
	// A second recipe whose store refuses every link: its errors are logged.
	f.publish(t, snapshotPin("b"))
	f.set(t, "other", snapshotPin("b"))
	f.gh.mu.Lock()
	f.gh.linkLife = -time.Minute
	f.gh.mu.Unlock()
	f.beat(t)
	f.gh.mu.Lock()
	secrets := slices.Concat(f.gh.tokens, f.gh.sigs, []string{f.gh.blob.URL})
	f.gh.mu.Unlock()
	if len(secrets) < 4 {
		t.Fatalf("too few secrets made to test: %v", secrets)
	}
	var places []string
	for _, root := range []string{f.home, f.docker} {
		_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				places = append(places, p)
			}
			return nil
		})
	}
	view, _ := json.Marshal(f.view(t, "pool-c4m16"))
	rep, _ := f.svc.LenderFollows(f.p.ID, lender)
	report, _ := json.Marshal(rep)
	lmu.Lock()
	texts := map[string]string{"logs": logs.String(), "status": string(view), "report": string(report)}
	lmu.Unlock()
	for _, p := range places {
		b, _ := os.ReadFile(p)
		texts[p] = string(b)
	}
	for where, text := range texts {
		for _, s := range secrets {
			if strings.Contains(text, s) {
				t.Errorf("%s holds %q", where, s)
			}
		}
	}
}

type lockedWriter struct {
	b  *bytes.Buffer
	mu *sync.Mutex
}

func (w lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

// A pool admin's set naming a repository not connected to the pool, one
// that is not the manifest's project, or a missing artifact is refused,
// and nothing is written; a token minted for a set is revoked even when
// GitHub then fails.
func TestArtifactSourceSetRefusals(t *testing.T) {
	f := newFollowFixture(t, "")
	ctx := context.Background()
	f.publish(t, snapshotPin("a"))
	ok := f.setReq(snapshotPin("a"))
	for _, tc := range []struct {
		name string
		edit func(*computeapi.SetDatabaseRecipeRequest)
		want string
	}{
		{"another repository", func(r *computeapi.SetDatabaseRecipeRequest) { r.Source.Repo = "evil/other" }, "is not the manifest's project"},
		{"another kind", func(r *computeapi.SetDatabaseRecipeRequest) { r.Source.Kind = "url" }, "a database source is kind github-artifact"},
		{"a missing artifact", func(r *computeapi.SetDatabaseRecipeRequest) { r.Source.Artifact = "nope" }, "has no unexpired artifact nope"},
		{"another run", func(r *computeapi.SetDatabaseRecipeRequest) { r.Source.RunID = 1 }, "has no unexpired artifact"},
	} {
		req := ok
		src := *ok.Source
		req.Source = &src
		tc.edit(&req)
		_, err := computeclient.SetDatabase(ctx, f.owner, "oncall", req)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", tc.name, err, tc.want)
		}
	}
	if l, _ := computeclient.Databases(ctx, f.owner); len(l.Databases) != 0 {
		t.Errorf("a refused set wrote: %+v", l.Databases)
	}
	// The broker refuses a repository not connected to the pool: the
	// manifest names it, so the set is refused before GitHub is asked.
	man := strings.Replace(f.manifest, sourceRepo, "evil/other", 1)
	bad := computeapi.SetDatabaseRecipeRequest{Image: snapshotPin("a"), Manifest: man, Source: &computeapi.DatabaseSource{
		Kind: computeapi.DatabaseSourceGitHubArtifact, Repo: "evil/other", RunID: 1, Artifact: "db-image"}}
	if _, err := computeclient.SetDatabase(ctx, f.owner, "oncall", bad); err == nil || !strings.Contains(err.Error(), "not connected") {
		t.Errorf("a repository not connected: %v", err)
	}
	f.gh.mu.Lock()
	f.gh.zipFails = true
	f.gh.mu.Unlock()
	if _, err := computeclient.SetDatabase(ctx, f.owner, "oncall", ok); err != nil {
		t.Fatal(err)
	}
	f.bind(t, "pool-c4m16", []string{refImage("11")})
	f.beat(t)
	if mints, revokes := f.gh.counts(); mints < 2 || mints != revokes {
		t.Errorf("minted %d, revoked %d: a token was left when GitHub failed", mints, revokes)
	}
}

// The fetch guard: never loopback, private, link-local, shared (CGNAT, the
// tailnet) or multicast, by literal or by a name that resolves to one,
// never a redirect, never an environment proxy; the authority refuses such a
// redirect too.
func TestFetchGuardRefusesInternalAddresses(t *testing.T) {
	for _, a := range []string{"127.0.0.1", "10.77.229.1", "192.168.1.2", "172.16.0.5", "169.254.169.254", "100.101.1.2", "100.64.0.1",
		"0.0.0.0", "::1", "fe80::1", "fd7a:115c:a1e0::1", "64:ff9b::a00:1", "::ffff:10.0.0.1", "224.0.0.1",
		"::a00:1", "::ffff:0:a00:1", "2002:a00:1::1", "2002:7f00:1::1", "fec0::1", "feff::1"} {
		if !runtarget.BlockedAddr(net.ParseIP(a)) {
			t.Errorf("%s not refused", a)
		}
	}
	for _, a := range []string{"140.82.112.3", "20.60.1.1", "2606:4700::1", "2002:8c52:7003::1"} {
		if runtarget.BlockedAddr(net.ParseIP(a)) {
			t.Errorf("%s refused", a)
		}
	}
	reached := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		reached++
		http.Redirect(w, &http.Request{}, "https://example.com/", http.StatusFound)
	}))
	defer srv.Close()
	t.Setenv("HTTPS_PROXY", srv.URL)
	cl := runtarget.GuardedClient(nil, nil)
	for _, u := range []string{srv.URL, strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)} {
		if _, err := cl.Get(u); err == nil {
			t.Errorf("%s reached", u)
		}
	}
	if reached != 0 {
		t.Errorf("the guarded client reached a loopback server %d times", reached)
	}
	// Let loopback through: the redirect is still not followed.
	lc := runtarget.GuardedClient(func(ip net.IP) bool { return ip.IsLoopback() }, srv.Client().Transport.(*http.Transport).TLSClientConfig)
	resp, err := lc.Get(srv.URL)
	if err != nil || resp.StatusCode != http.StatusFound {
		t.Errorf("a redirect: %v %v", resp, err)
	}
	ctx := context.Background()
	for _, h := range []string{"10.77.229.1", "100.101.1.2", "localhost", "127.0.0.1"} {
		if runtarget.CheckPublicHost(ctx, h) == nil {
			t.Errorf("the authority took a redirect to %s", h)
		}
	}
}
