package runtarget_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/conformance/refdriver"
	"github.com/sengirunners/potluck/database"
	"github.com/sengirunners/potluck/imagepins"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/server"
	"github.com/sengirunners/potluck/protocol"
	"github.com/sengirunners/potluck/runtarget"
	"github.com/sengirunners/potluck/wiring"
)

// followFixture is one daemon that is both a pool's authority (project
// acme, its recipes) and a lender to it as machine "lender": its
// machine-level oci bindings are shared with acme, over the reference
// driver, with an OCI CLI "docker" that is a script keeping images as files.
type followFixture struct {
	svc      *runtarget.Service
	owner    *client.Client
	p        api.Project
	home     string
	docker   string // the fake engine's state: held/, log
	manifest string
	gh       *fakeGitHub
	arts     map[string]*fakeArtifact // image -> the artifact published for it
	run      int64
}

const lender = "lender"

// fakeDocker answers image inspect, load, tag, info and image rm as Docker
// with the containerd image store does. held/<key> is a name the engine
// holds, its file "<repo> <digest>"; a pin <repo>@<digest> resolves while
// any name of that repository is on that digest, so an image whose last
// name moves or goes is gone, pin and all. load names the image its
// index.json annotates, moving that name if another image had it, and keeps
// the archive in blobs/ while a name is on its digest (a file "nodigest"
// makes it keep the name only, as a Docker without the containerd store
// would). image rm of a pin removes every name on it; of a tag, that name.
// It never reaches a registry: a pull or manifest inspect is logged and
// fails.
const fakeDocker = `#!/bin/sh
st=%q
echo "$*" >> "$st/log"
key() { printf %%s "$1" | tr '/:@' '___'; }
# resolve REF: print its digest, or fail.
resolve() {
  case "$1" in
  *@*) r="${1%%@*}"; d="${1#*@}"; grep -qsx "$r $d" "$st"/held/* || return 1; echo "$d";;
  *) [ -e "$st/held/$(key "$1")" ] || return 1; cut -d' ' -f2 "$st/held/$(key "$1")";;
  esac
}
gc() { for b in "$st"/blobs/*; do [ -e "$b" ] || continue; grep -qs "sha256:${b##*/}" "$st"/held/* || rm -f "$b"; done; }
case "$1" in
info) [ -e "$st/nocontainerd" ] && { echo '{"driver_status":[["driver-type","overlay2"]],"root":"'"$st"'"}'; exit 0; }
  echo '{"driver_status":[["driver-type","io.containerd.snapshotter.v1"]],"root":"'"$st"'"}'; exit 0;;
load) t="$st/load.$$"; cat > "$t"; idx=$(tar -xOf "$t" index.json 2>/dev/null)
  name=$(printf %%s "$idx" | sed -n 's/.*"io.containerd.image.name":"\([^"]*\)".*/\1/p')
  dig=$(printf %%s "$idx" | sed -n 's/.*"digest":"\(sha256:[0-9a-f]*\)".*/\1/p')
  [ -n "$name" ] || { rm -f "$t"; echo "no index" >&2; exit 1; }
  if [ -e "$st/nodigest" ]; then printf '%%s sha256:none' "${name%%:*}" > "$st/held/$(key "$name")"
  else printf '%%s %%s' "${name%%:*}" "$dig" > "$st/held/$(key "$name")"; cp "$t" "$st/blobs/${dig#sha256:}"; fi
  rm -f "$t"; gc; exit 0;;
tag) d=$(resolve "$2") || { echo "No such image: $2" >&2; exit 1; }
  printf '%%s %%s' "${3%%:*}" "$d" > "$st/held/$(key "$3")"; exit 0;;
image) case "$2" in
  inspect) d=$(resolve "$6") || { echo "No such image: $6" >&2; exit 1; }
    if [ "$4" = "{{.Id}}" ]; then echo "$d"; exit 0; fi
    case "$6" in *@*) printf '["%%s"]\n' "$6";; *) printf '["%%s@%%s"]\n' "${6%%:*}" "$d";; esac; exit 0;;
  rm) d=$(resolve "$4") || { echo "No such image: $4" >&2; exit 1; }
    case "$4" in
    *@*) for h in "$st"/held/*; do grep -qsx "${4%%@*} $d" "$h" && rm -f "$h"; done;;
    *) rm -f "$st/held/$(key "$4")";;
    esac; gc; exit 0;;
  esac;;
esac
exit 3
`

func newFollowFixture(t *testing.T, bug string) *followFixture {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg, err := config.LoadFrom(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Human, cfg.Machine = "judy", "mini"
	dm, err := server.New(context.Background(), cfg, nil, wiring.Compute)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dm.Close() })
	fix, _ := filepath.EvalSymlinks(t.TempDir())
	state := filepath.Join(fix, "state")
	drv, err := refdriver.Install(fix, state, bug)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { refdriver.KillAll(state) })
	f := &followFixture{home: home, docker: filepath.Join(fix, "docker-state"), gh: newFakeGitHub(t), arts: map[string]*fakeArtifact{}, run: 7000}
	for _, d := range []string{"held", "blobs"} {
		if err := os.MkdirAll(filepath.Join(f.docker, d), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(fix, "bin")
	if err := os.MkdirAll(bin, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(fmt.Sprintf(fakeDocker, f.docker)), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, m := range dm.Modules() {
		if s, ok := m.(*runtarget.Service); ok {
			f.svc = s
		}
	}
	f.svc.SetLookPath(func(string) (string, error) { return drv, nil })
	f.svc.SetHostClass(api.MachineTrusted)
	f.svc.SetRepoToken(f.gh.repoToken)
	f.svc.SetFetchSeams(f.gh.client(), []time.Duration{time.Millisecond, time.Millisecond}, time.Hour, 10*time.Second, nil)
	f.svc.SetLinkHostCheck(func(context.Context, string) error { return nil }) // the store is on loopback here
	ctx := context.Background()
	f.owner = client.WithHandler(dm.SocketHandler())
	f.owner.Project, f.owner.ProjectFrom = "acme", "flag"
	p, err := f.owner.CreateProject(ctx, api.NewProjectRequest{Slug: "acme"})
	if err != nil {
		t.Fatal(err)
	}
	f.p = p
	manifest, err := os.ReadFile("../database/testdata/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	f.manifest = string(manifest)
	return f
}

// followCfg is an owner's --image binding: image_default=false.
func followCfg() map[string]string {
	return map[string]string{"vm": "oci", "oci_cli": "docker", "database": "1", imagepins.ImageDefaultKey: "false", "persist_min_free_gb": "0"}
}

// bind binds a machine-level box shared with the projects (ids) given, as its owner.
func (f *followFixture) bind(t *testing.T, name string, images []string, share ...string) {
	t.Helper()
	if len(share) == 0 {
		share = []string{f.p.ID}
	}
	if _, err := computeclient.BindRunTarget(context.Background(), f.owner, computeapi.BindRunTargetRequest{Host: true, Share: share, Replace: true,
		Target: computeapi.RunTarget{Name: name, Driver: "ref", Kind: "box", Isolation: "ephemeral", Images: images, Config: followCfg()}}); err != nil {
		t.Fatal(err)
	}
}

// hostFile is the machine-level bindings file under the daemon's home.
func (f *followFixture) hostFile(t *testing.T) string {
	t.Helper()
	var found string
	_ = filepath.WalkDir(f.home, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.Name() == runtarget.HostFile {
			found = p
		}
		return nil
	})
	if found == "" {
		t.Fatal("no " + runtarget.HostFile)
	}
	return found
}

func dockerKey(image string) string {
	return strings.NewReplacer("/", "_", ":", "_", "@", "_").Replace(image)
}

// tag holds tag in the engine at digest, as the owner's own image.
func (f *followFixture) tag(t *testing.T, tag, digest string) {
	t.Helper()
	repo, _, isPin := strings.Cut(tag, "@")
	if i := strings.LastIndex(repo, ":"); i >= 0 && !isPin {
		repo = repo[:i]
	}
	if err := os.WriteFile(filepath.Join(f.docker, "held", dockerKey(tag)), []byte(repo+" "+digest), 0o600); err != nil {
		t.Fatal(err)
	}
}

// load puts image in the engine as the owner's: a pin at its digest, a tag
// at none the tests name.
func (f *followFixture) load(t *testing.T, image string) {
	t.Helper()
	if _, digest, ok := strings.Cut(image, "@"); ok {
		f.tag(t, image, digest)
		return
	}
	f.tag(t, image, "sha256:none")
}

// publish uploads image as an artifact of a new run of sourceRepo, as the
// publish workflow does; a set names it.
func (f *followFixture) publish(t *testing.T, image string) {
	t.Helper()
	f.publishZip(t, image, imageZip(t, image, 4096, "", false))
}

func (f *followFixture) publishZip(t *testing.T, image string, zip []byte) *fakeArtifact {
	t.Helper()
	f.run++
	a := f.gh.publish(f.run, "db-image", zip)
	f.arts[image] = a
	return a
}

// unpublish expires image's artifact.
func (f *followFixture) unpublish(t *testing.T, image string) {
	t.Helper()
	f.gh.mu.Lock()
	f.arts[image].gone = true
	f.gh.mu.Unlock()
}

// holds says whether the engine resolves image: a tag it holds, or a pin
// some name of its repository is on.
func (f *followFixture) holds(image string) bool {
	return len(f.names(image)) > 0
}

// names are the held files image resolves through.
func (f *followFixture) names(image string) []string {
	repo, digest, ok := strings.Cut(image, "@")
	if !ok {
		p := filepath.Join(f.docker, "held", dockerKey(image))
		if _, err := os.Stat(p); err != nil {
			return nil
		}
		return []string{p}
	}
	var out []string
	es, _ := os.ReadDir(filepath.Join(f.docker, "held"))
	for _, e := range es {
		p := filepath.Join(f.docker, "held", e.Name())
		if b, err := os.ReadFile(p); err == nil && string(b) == repo+" "+digest {
			out = append(out, p)
		}
	}
	return out
}

// rmBehind removes image from the engine behind the daemon's back, as an
// image rm of it would.
func (f *followFixture) rmBehind(t *testing.T, image string) {
	t.Helper()
	ns := f.names(image)
	if len(ns) == 0 {
		t.Fatalf("%s not held", image)
	}
	for _, p := range ns {
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
}

// set is potluck sandbox database set by acme's owner.
func (f *followFixture) set(t *testing.T, name, image string) {
	t.Helper()
	if _, err := computeclient.SetDatabase(context.Background(), f.owner, name, f.setReq(image)); err != nil {
		t.Fatal(err)
	}
}

// setReq sets image, with its artifact as the source when one is published.
func (f *followFixture) setReq(image string) computeapi.SetDatabaseRecipeRequest {
	req := computeapi.SetDatabaseRecipeRequest{Image: image, Manifest: f.manifest}
	if a := f.arts[image]; a != nil && !a.gone {
		req.Source = &computeapi.DatabaseSource{Kind: computeapi.DatabaseSourceGitHubArtifact, Repo: sourceRepo, RunID: a.run, Artifact: a.name}
	}
	return req
}

// adverts are the lender's adverts to project once its describes are in.
func (f *followFixture) adverts(t *testing.T, project string) []computeapi.RunTargetAdvert {
	t.Helper()
	for range 500 {
		if ads := f.svc.HostAdverts(context.Background(), project); len(ads) > 0 {
			return ads
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no adverts to %s", project)
	return nil
}

// beat is one heartbeat of the lender to acme's authority (run_targets,
// then databases), the answer taken, then a pass of the follow.
func (f *followFixture) beat(t *testing.T) json.RawMessage {
	t.Helper()
	ctx := context.Background()
	if err := f.svc.Beat(ctx, f.p, lender, f.adverts(t, f.p.ID)); err != nil {
		t.Fatal(err)
	}
	ans := f.beatOnce(t, f.p)
	f.settle(t, f.p)
	return ans
}

// beatOnce is the databases part of one beat of the lender to project's
// authority, its answer taken, then a pass.
func (f *followFixture) beatOnce(t *testing.T, p api.Project) json.RawMessage {
	t.Helper()
	ctx := context.Background()
	v, apply := f.svc.AskDatabases(ctx, p.ID)
	ans, err := f.svc.ServeDatabases(ctx, p, lender, v)
	if err != nil {
		t.Fatalf("the databases part refused the beat: %v", err)
	}
	apply(ans)
	f.svc.RefreshFollowedImages(ctx)
	return ans
}

// settle beats project's authority until no fetch runs after a pass.
func (f *followFixture) settle(t *testing.T, p api.Project) {
	t.Helper()
	ctx := context.Background()
	for range 2000 {
		if f.svc.FetchesRunning() == 0 {
			f.svc.RefreshFollowedImages(ctx)
			if f.svc.FetchesRunning() == 0 {
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
		if err := f.svc.Beat(ctx, p, lender, f.adverts(t, p.ID)); err != nil {
			t.Fatal(err)
		}
		f.beatOnce(t, p)
	}
	t.Fatal("the fetches did not settle")
}

// advertised are binding's images in the lender's advert to project.
func (f *followFixture) advertised(t *testing.T, project, binding string) []string {
	t.Helper()
	for _, a := range f.adverts(t, project) {
		if a.Binding == binding {
			return a.Describe.Images
		}
	}
	t.Fatalf("no advert of %s", binding)
	return nil
}

func (f *followFixture) view(t *testing.T, name string) computeapi.RunTargetView {
	t.Helper()
	l, err := computeclient.HostRunTargets(context.Background(), f.owner)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range l.Targets {
		if v.Name == name {
			return v
		}
	}
	t.Fatalf("no binding %s", name)
	return computeapi.RunTargetView{}
}

// acquire is a relayed acquire on binding for project, as the authority sends it.
func (f *followFixture) acquire(t *testing.T, project, binding string, args map[string]any) (string, error) {
	t.Helper()
	if _, ok := args["actor"]; !ok {
		args["actor"] = "ana"
	}
	raw, _ := json.Marshal(args)
	res, err := f.svc.HostCall(context.Background(), project, binding, "acquire", "", raw)
	if err != nil {
		return "", err
	}
	var h struct {
		Handle string `json:"handle"`
	}
	if err := json.Unmarshal(res, &h); err != nil || h.Handle == "" {
		t.Fatalf("acquire answered %s: %v", res, err)
	}
	return h.Handle, nil
}

func (f *followFixture) dbArgs(id, name, image string) map[string]any {
	return map[string]any{"request_id": id, "image": image,
		"database": protocol.Database{Project: f.p.ID, Name: name, Image: image, Manifest: f.manifest}}
}

// builderID is a dependency layer builder's request_id as an authority
// sends it (actorKey: a 10-hex tag, then deps-build-...).
const builderID = "0123456789-deps-build-00aa"

// A binding the owner bound with --image (image_default=false) starts
// lending a recipe image its registry serves within two beats of database
// set, with a box running on it the whole time; run_targets.toml is not
// written and the owner's view of the binding keeps its own images.
func TestLenderFollowsARecipeWithoutARebind(t *testing.T) {
	f := newFollowFixture(t, "")
	f.bind(t, "pool-c4m16", []string{refImage("11")})
	box, err := f.acquire(t, f.p.ID, "pool-c4m16", map[string]any{"request_id": "r1", "ttl_s": 600})
	if err != nil {
		t.Fatal(err)
	}
	f.beat(t)
	file := f.hostFile(t)
	before, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	f.publish(t, snapshotPin("a"))
	f.set(t, "oncall", snapshotPin("a"))
	f.beat(t)
	f.beat(t)
	if got, want := f.advertised(t, f.p.ID, "pool-c4m16"), []string{refImage("11"), snapshotPin("a")}; !slices.Equal(got, want) {
		t.Fatalf("advert after two beats: %v, want %v", got, want)
	}
	after, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Errorf("run_targets.toml changed:\n%s\n---\n%s", before, after)
	}
	v := f.view(t, "pool-c4m16")
	if !slices.Equal(v.Images, []string{refImage("11")}) || v.Config[imagepins.ImageDefaultKey] != "false" {
		t.Errorf("the owner's binding: images %v config %v", v.Images, v.Config)
	}
	if v.Followed == nil || !slices.Equal(v.Followed.Lends, []string{snapshotPin("a")}) {
		t.Errorf("the owner's view of what it follows: %+v", v.Followed)
	}
	if rep, ok := f.svc.LenderFollows(f.p.ID, lender); !ok || !slices.Equal(rep.Lends, []string{snapshotPin("a")}) {
		t.Errorf("the authority's record of the lender: %+v %v", rep, ok)
	}
	if _, err := f.svc.HostCall(context.Background(), f.p.ID, "pool-c4m16", "status", box, nil); err != nil {
		t.Errorf("the box running all along: %v", err)
	}
}

// A recipe moved twice: the lender ends with its current and previous
// images only; the oldest leaves Docker once no handle uses it, running or
// stopped, and not before.
func TestLenderKeepsCurrentAndPreviousOnly(t *testing.T) {
	f := newFollowFixture(t, "box-any-image")
	f.bind(t, "pool-c4m16", []string{refImage("11")})
	f.publish(t, snapshotPin("a"))
	f.set(t, "oncall", snapshotPin("a"))
	f.beat(t)
	f.beat(t)
	builder, err := f.acquire(t, f.p.ID, "pool-c4m16", map[string]any{"request_id": builderID, "image": snapshotPin("a"), "ttl_s": 600})
	if err != nil {
		t.Fatalf("a builder on the followed image: %v", err)
	}
	f.publish(t, snapshotPin("b"))
	f.set(t, "oncall", snapshotPin("b"))
	f.beat(t)
	f.publish(t, snapshotPin("c"))
	f.set(t, "oncall", snapshotPin("c"))
	f.beat(t)
	if got, want := f.advertised(t, f.p.ID, "pool-c4m16"), []string{refImage("11"), snapshotPin("c"), snapshotPin("b")}; !slices.Equal(got, want) {
		t.Fatalf("advert: %v, want current before previous %v", got, want)
	}
	if !f.holds(snapshotPin("a")) {
		t.Fatal("the oldest left Docker while a box booted on it still runs")
	}
	if _, err := f.svc.HostCall(context.Background(), f.p.ID, "pool-c4m16", "release", builder, nil); err != nil {
		t.Fatal(err)
	}
	f.svc.RefreshFollowedImages(context.Background())
	if f.holds(snapshotPin("a")) || !f.holds(snapshotPin("b")) || !f.holds(snapshotPin("c")) {
		t.Errorf("in Docker after the box ended: a %v b %v c %v, want b and c only", f.holds(snapshotPin("a")), f.holds(snapshotPin("b")), f.holds(snapshotPin("c")))
	}
}

// An image the owner's binding names is never removed, though no recipe
// names it any more.
func TestLenderNeverRemovesTheOwnersImage(t *testing.T) {
	f := newFollowFixture(t, "")
	f.bind(t, "pool-c4m16", []string{refImage("11")})
	f.publish(t, snapshotPin("a"))
	f.set(t, "oncall", snapshotPin("a"))
	f.beat(t)
	f.beat(t)
	f.bind(t, "mine", []string{refImage("11"), snapshotPin("a")})
	f.publish(t, snapshotPin("b"))
	f.set(t, "oncall", snapshotPin("b"))
	f.beat(t)
	f.publish(t, snapshotPin("c"))
	f.set(t, "oncall", snapshotPin("c"))
	f.beat(t)
	if !f.holds(snapshotPin("a")) {
		t.Error("removed an image an owner's binding names")
	}
}

// An image removed behind the daemon is withdrawn: an acquire for it is
// refused on the lender before its driver, the advert drops it at once,
// and the next pass fetches it again.
func TestLenderWithdrawsAnImageRemovedBehindIt(t *testing.T) {
	f := newFollowFixture(t, "")
	f.bind(t, "pool-c4m16", []string{refImage("11")})
	f.publish(t, snapshotPin("a"))
	f.set(t, "oncall", snapshotPin("a"))
	f.beat(t)
	f.beat(t)
	f.rmBehind(t, snapshotPin("a"))
	_, err := f.acquire(t, f.p.ID, "pool-c4m16", f.dbArgs("r1", "oncall", snapshotPin("a")))
	if err == nil || !strings.Contains(err.Error(), "no longer holds image") {
		t.Fatalf("a database acquire for the removed image: %v", err)
	}
	if got := f.advertised(t, f.p.ID, "pool-c4m16"); slices.Contains(got, snapshotPin("a")) {
		t.Fatalf("still advertised: %v", got)
	}
	f.unpublish(t, snapshotPin("a")) // its artifact expired meanwhile
	f.svc.RefreshFollowedImages(context.Background())
	_, err = f.acquire(t, f.p.ID, "pool-c4m16", f.dbArgs("r2", "oncall", snapshotPin("a")))
	if err == nil || !strings.Contains(err.Error(), "does not lend database oncall's image") {
		t.Fatalf("after the pass, a database acquire for it: %v", err)
	}
	f.beat(t)
	f.beat(t)
	v := f.view(t, "pool-c4m16")
	if v.Followed == nil || len(v.Followed.Missing) != 1 || v.Followed.Missing[0].Why != "source expired, waits for the next publish" {
		t.Fatalf("status: %+v", v.Followed)
	}
	f.publish(t, snapshotPin("a")) // the next publish, and its set
	f.set(t, "oncall", snapshotPin("a"))
	f.beat(t)
	if got := f.advertised(t, f.p.ID, "pool-c4m16"); !slices.Contains(got, snapshotPin("a")) {
		t.Errorf("not fetched again: %v", got)
	}
}

// The authority answers its recipes only to a trusted machine that lends
// the project boxes now, never another project's; a lender with no answer
// follows nothing; an old lender (no part) gets nothing.
func TestDatabasesAnsweredOnlyToTrustedHostsOfTheProject(t *testing.T) {
	f := newFollowFixture(t, "")
	ctx := context.Background()
	f.bind(t, "pool-c4m16", []string{refImage("11")})
	f.publish(t, snapshotPin("a"))
	f.set(t, "oncall", snapshotPin("a"))
	ads := f.adverts(t, f.p.ID)
	if err := f.svc.Beat(ctx, f.p, lender, ads); err != nil {
		t.Fatal(err)
	}
	ask := json.RawMessage(`{}`)
	ans, err := f.svc.ServeDatabases(ctx, f.p, lender, ask)
	var a struct {
		Recipes []struct {
			Name    string `json:"name"`
			Current struct {
				Image string `json:"image"`
			} `json:"current"`
		} `json:"recipes"`
	}
	if err != nil || json.Unmarshal(ans, &a) != nil || len(a.Recipes) != 1 || a.Recipes[0].Name != "oncall" || a.Recipes[0].Current.Image != snapshotPin("a") {
		t.Fatalf("a trusted host's answer: %s %v", ans, err)
	}
	if ans, _ := f.svc.ServeDatabases(ctx, f.p, lender, nil); ans != nil {
		t.Errorf("a lender from before the part: %s", ans)
	}
	if ans, _ := f.svc.ServeDatabases(ctx, f.p, "stranger", ask); ans != nil {
		t.Errorf("a machine not enrolled: %s", ans)
	}
	if err := f.svc.Beat(ctx, f.p, "member", nil); err != nil {
		t.Fatal(err)
	}
	if ans, _ := f.svc.ServeDatabases(ctx, f.p, "member", ask); ans != nil {
		t.Errorf("a member's machine that lends nothing: %s", ans)
	}
	q, err := f.owner.CreateProject(ctx, api.NewProjectRequest{Slug: "other"})
	if err != nil {
		t.Fatal(err)
	}
	if ans, _ := f.svc.ServeDatabases(ctx, q, lender, ask); ans != nil {
		t.Errorf("a host of acme asking for another project's recipes: %s", ans)
	}
	f.svc.SetHostClass(api.MachinePublic)
	if ans, _ := f.svc.ServeDatabases(ctx, f.p, lender, ask); ans != nil {
		t.Errorf("an untrusted host: %s", ans)
	}
	f.beat(t) // the lender asks and gets no answer: it follows nothing
	if got := f.advertised(t, f.p.ID, "pool-c4m16"); slices.Contains(got, snapshotPin("a")) {
		t.Errorf("an untrusted lender advertises the recipe image: %v", got)
	}
}

// A followed image serves database acquires only: a plain --image acquire
// naming it, by its pin or its name, is refused on the lender; a database
// acquire and its dependency layer's builder reach the driver. Another
// project sharing the binding never boots it.
func TestFollowedImageServesDatabaseAcquiresOnly(t *testing.T) {
	f := newFollowFixture(t, "box-any-image")
	ctx := context.Background()
	q, err := f.owner.CreateProject(ctx, api.NewProjectRequest{Slug: "other"})
	if err != nil {
		t.Fatal(err)
	}
	f.bind(t, "pool-c4m16", []string{refImage("11")}, f.p.ID, q.ID)
	f.publish(t, snapshotPin("a"))
	f.set(t, "oncall", snapshotPin("a"))
	f.beat(t)
	f.beat(t)
	for _, im := range []string{snapshotPin("a"), "snapshot"} {
		_, err := f.acquire(t, f.p.ID, "pool-c4m16", map[string]any{"request_id": "plain-" + im[:4], "image": im})
		if err == nil || !strings.Contains(err.Error(), "for database snapshots only") {
			t.Errorf("--image %s without --database: %v", im, err)
		}
	}
	if _, err := f.acquire(t, f.p.ID, "pool-c4m16", map[string]any{"request_id": builderID, "image": snapshotPin("a")}); err != nil {
		t.Errorf("a dependency layer's builder: %v", err)
	}
	_, err = f.acquire(t, f.p.ID, "pool-c4m16", f.dbArgs("r-db", "oncall", snapshotPin("a")))
	if err == nil || !strings.Contains(err.Error(), "reference driver has no database artifact") {
		t.Errorf("a database acquire did not reach the driver: %v", err)
	}
	if _, err := f.acquire(t, f.p.ID, "pool-c4m16", map[string]any{"request_id": "own"}); err != nil {
		t.Errorf("the owner's own image: %v", err)
	}
	other := f.dbArgs("r-q", "oncall", snapshotPin("a"))
	other["database"] = protocol.Database{Project: q.ID, Name: "oncall", Image: snapshotPin("a"), Manifest: f.manifest}
	_, err = f.acquire(t, q.ID, "pool-c4m16", other)
	if err == nil || !strings.Contains(err.Error(), "does not lend database oncall's image") {
		t.Errorf("another project's recipe naming acme's followed image: %v", err)
	}
	if got := f.advertised(t, q.ID, "pool-c4m16"); slices.Contains(got, snapshotPin("a")) {
		t.Errorf("advertised to another project: %v", got)
	}
}

// 14 owner images and a recipe's two: the advert stays one under the cap
// (15 images), current first, and the status names the one left out.
func TestFollowedImagesKeepTheAdvertUnderItsCap(t *testing.T) {
	f := newFollowFixture(t, "")
	var own []string
	for i := range 14 {
		own = append(own, fmt.Sprintf("own%d@sha256:%s", i, strings.Repeat(fmt.Sprintf("%x", i%16), 64)))
	}
	f.bind(t, "pool-c4m16", own)
	f.publish(t, snapshotPin("a"))
	f.publish(t, snapshotPin("b"))
	f.set(t, "oncall", snapshotPin("a"))
	f.set(t, "oncall", snapshotPin("b"))
	f.beat(t)
	f.beat(t)
	got := f.advertised(t, f.p.ID, "pool-c4m16")
	if len(got) != 15 || got[14] != snapshotPin("b") {
		t.Fatalf("advert (%d): %v", len(got), got)
	}
	v := f.view(t, "pool-c4m16")
	if v.Followed == nil || len(v.Followed.Missing) != 1 || v.Followed.Missing[0].Image != snapshotPin("a") || v.Followed.Missing[0].Why != "over the advert's image limit" {
		t.Errorf("status: %+v", v.Followed)
	}
}

// A pool admin setting recipe after recipe meets the budget: four recipes
// of a project are followed, the rest are reported over it and never
// fetched.
func TestFollowedRecipesAreBounded(t *testing.T) {
	f := newFollowFixture(t, "")
	f.bind(t, "pool-c4m16", []string{refImage("11")})
	for i, d := range []string{"a", "b", "c", "d", "e"} {
		f.publish(t, snapshotPin(d))
		f.set(t, fmt.Sprintf("db%d", i), snapshotPin(d))
	}
	f.beat(t)
	f.beat(t)
	got := f.advertised(t, f.p.ID, "pool-c4m16")
	if want := []string{refImage("11"), snapshotPin("a"), snapshotPin("b"), snapshotPin("c"), snapshotPin("d")}; !slices.Equal(got, want) {
		t.Errorf("advert: %v, want %v", got, want)
	}
	if f.holds(snapshotPin("e")) {
		t.Error("fetched a recipe over the budget")
	}
	v := f.view(t, "pool-c4m16")
	if v.Followed == nil || len(v.Followed.Missing) != 1 || v.Followed.Missing[0].Image != snapshotPin("e") || v.Followed.Missing[0].Why != "over the followed-image budget" {
		t.Errorf("status: %+v", v.Followed)
	}
}

// An image in Docker before any recipe named it is not the follow's: it is
// not lent for a recipe unless the follow fetched it, and it never leaves
// Docker when the recipe moves on, pullable or not. A pool admin who knows
// its digest cannot make the lender delete it.
func TestLenderNeverRemovesAnImageItDidNotPull(t *testing.T) {
	f := newFollowFixture(t, "")
	f.bind(t, "pool-c4m16", []string{refImage("11")})
	f.load(t, snapshotPin("a")) // the owner's own docker load, no registry serves it
	f.load(t, snapshotPin("d")) // the owner's, and pullable too
	f.publish(t, snapshotPin("d"))
	f.set(t, "oncall", snapshotPin("a"))
	f.set(t, "other", snapshotPin("d"))
	f.beat(t)
	f.beat(t)
	if got := f.advertised(t, f.p.ID, "pool-c4m16"); slices.Contains(got, snapshotPin("a")) {
		t.Errorf("lent an image the follow did not fetch: %v", got)
	}
	for _, d := range []string{"b", "c"} {
		f.publish(t, snapshotPin(d))
		f.set(t, "oncall", snapshotPin(d))
		f.set(t, "other", snapshotPin(d))
		f.beat(t)
	}
	if !f.holds(snapshotPin("a")) || !f.holds(snapshotPin("d")) {
		t.Errorf("removed images the follow did not pull: a %v d %v", f.holds(snapshotPin("a")), f.holds(snapshotPin("d")))
	}
}

// An image fetched for project Q is not lent to project P when P's admin
// names its digest: P gets it only by fetching it for itself.
func TestFollowedImageIsLentOnlyToTheProjectThatFetchedIt(t *testing.T) {
	f := newFollowFixture(t, "")
	ctx := context.Background()
	q, err := f.owner.CreateProject(ctx, api.NewProjectRequest{Slug: "other"})
	if err != nil {
		t.Fatal(err)
	}
	f.bind(t, "pool-c4m16", []string{refImage("11")}, f.p.ID, q.ID)
	f.publish(t, snapshotPin("f"))
	if err := f.svc.SetDatabaseRecipesForTest(ctx, q.ID, []database.Recipe{{Name: "qdb", Image: snapshotPin("f"), Manifest: f.manifest}}); err != nil {
		t.Fatal(err)
	}
	a := f.arts[snapshotPin("f")]
	if err := f.svc.SetDatabaseSourceForTest(ctx, q.ID, "qdb", snapshotPin("f"),
		computeapi.DatabaseSource{Kind: computeapi.DatabaseSourceGitHubArtifact, Repo: sourceRepo, RunID: a.run, Artifact: a.name}); err != nil {
		t.Fatal(err)
	}
	beatQ := func() {
		if err := f.svc.Beat(ctx, q, lender, f.adverts(t, q.ID)); err != nil {
			t.Fatal(err)
		}
		f.beatOnce(t, q)
		f.settle(t, q)
	}
	beatQ()
	beatQ()
	if got := f.advertised(t, q.ID, "pool-c4m16"); !slices.Contains(got, snapshotPin("f")) {
		t.Fatalf("Q's own recipe image: %v", got)
	}
	f.unpublish(t, snapshotPin("f")) // Q's image is private to Q from here
	f.set(t, "oncall", snapshotPin("f"))
	f.beat(t)
	f.beat(t)
	if got := f.advertised(t, f.p.ID, "pool-c4m16"); slices.Contains(got, snapshotPin("f")) {
		t.Errorf("acme is lent the image fetched for other: %v", got)
	}
	_, err = f.acquire(t, f.p.ID, "pool-c4m16", f.dbArgs("r-x", "oncall", snapshotPin("f")))
	if err == nil || !strings.Contains(err.Error(), "does not lend database oncall's image") {
		t.Errorf("acme's database acquire for other's image: %v", err)
	}
}
