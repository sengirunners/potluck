package runtarget_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/conformance/refdriver"
	"github.com/sengirunners/potluck/database"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/project"
	"github.com/sengirunners/potluck/kit/server"
	"github.com/sengirunners/potluck/protocol"
	"github.com/sengirunners/potluck/runtarget"
	"github.com/sengirunners/potluck/wiring"
)

// snapshotPin is the test snapshot image at digest d (one hex letter).
func snapshotPin(d string) string { return "snapshot@sha256:" + strings.Repeat(d, 64) }

// dbArgs is what the driver was asked for by one acquire.
type dbArgs struct {
	RequestID string             `json:"request_id"`
	Image     string             `json:"image"`
	Database  *protocol.Database `json:"database"`
}

func (f *databaseDaemonFixture) bind(t *testing.T, name string, images ...string) {
	t.Helper()
	_, err := computeclient.BindRunTarget(context.Background(), f.owner, computeapi.BindRunTargetRequest{Target: computeapi.RunTarget{Name: name, Driver: "database-test", Kind: "box", Isolation: "ephemeral", Images: append([]string{refPin}, images...), Config: map[string]string{"log": f.log}}})
	if err != nil {
		t.Fatal(err)
	}
}

// set is `potluck sandbox database set` by the project's owner.
func (f *databaseDaemonFixture) set(t *testing.T, name, image, manifest, ifImage string) error {
	t.Helper()
	_, err := computeclient.SetDatabase(context.Background(), f.owner, name, computeapi.SetDatabaseRecipeRequest{Image: image, Manifest: manifest, IfImage: ifImage})
	return err
}

// asked is the driver's args of the acquire with request id id (the
// daemon sends it the actor-keyed id, which ends in id).
func (f *databaseDaemonFixture) asked(t *testing.T, id string) (dbArgs, bool) {
	t.Helper()
	for _, call := range f.requests(t, "acquire") {
		var a dbArgs
		if json.Unmarshal(call.Args, &a) == nil && strings.HasSuffix(a.RequestID, "-"+id) {
			return a, true
		}
	}
	return dbArgs{}, false
}

func (f *databaseDaemonFixture) acquireOn(t *testing.T, binding, id, db string) (computeapi.RunTargetHandle, error) {
	t.Helper()
	return computeclient.AcquireRunTarget(context.Background(), f.member, binding, computeapi.AcquireRunTargetRequest{RequestID: id, Database: db})
}

// mustBoot acquires on binding and checks the driver was asked for want, by
// its full pin.
func (f *databaseDaemonFixture) mustBoot(t *testing.T, binding, id string, want database.Recipe) computeapi.RunTargetHandle {
	t.Helper()
	h, err := f.acquireOn(t, binding, id, want.Name)
	if err != nil {
		t.Fatalf("%s on %s: %v", id, binding, err)
	}
	a, ok := f.asked(t, id)
	wantDB := protocol.Database{Project: f.project, Name: want.Name, Image: want.Image, Manifest: want.Manifest}
	if !ok || a.Database == nil || *a.Database != wantDB {
		t.Fatalf("%s on %s: driver got database %+v, want %+v", id, binding, a.Database, wantDB)
	}
	if a.Image != want.Image {
		t.Fatalf("%s on %s: driver asked for image %q, want the full pin %q", id, binding, a.Image, want.Image)
	}
	return h
}

// mustRefuseUnlent: refused before anything is recorded, naming the
// current recipe's image (today's message), so placement asks the next
// binding; the driver is never asked.
func (f *databaseDaemonFixture) mustRefuseUnlent(t *testing.T, binding, id string, current database.Recipe) {
	t.Helper()
	_, err := f.acquireOn(t, binding, id, current.Name)
	if reason, ok := computeapi.RefusedBeforeRecord(err); !ok || reason != computeapi.RefusedImage {
		t.Fatalf("%s on %s: %v (reason %q), want refused as unlent", id, binding, err, reason)
	}
	want := fmt.Sprintf("run target %s does not lend database %s's image %s", binding, current.Name, current.Image)
	if !strings.Contains(err.Error(), want) {
		t.Fatalf("%s on %s: %v, want %q", id, binding, err, want)
	}
	if _, asked := f.asked(t, id); asked {
		t.Fatalf("%s on %s: the refusal reached the driver", id, binding)
	}
}

// manifestB is the fixture's manifest re-indented: the same rules, other
// bytes, so a previous recipe's manifest is told from the current one's.
func manifestB(t *testing.T, a string) string {
	t.Helper()
	var v any
	if err := json.Unmarshal([]byte(a), &v); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(v)
	if err != nil || string(b) == a {
		t.Fatalf("manifest copy: %v", err)
	}
	return string(b)
}

// A recipe moves while lenders catch up: a binding that lends only the
// replaced image boots the previous recipe (image and manifest), one that
// lends the new image boots the current, one that lends neither is refused
// as before (acceptance a and c).
func TestDatabasePreviousRecipeWhileLendersCatchUp(t *testing.T) {
	f := newDatabaseDaemonFixture(t, "")
	old := f.recipe
	cur := database.Recipe{Name: old.Name, Image: snapshotPin("b"), Manifest: manifestB(t, old.Manifest)}
	f.bind(t, "lendsnew", cur.Image)
	f.bind(t, "neither", snapshotPin("c"))
	// dbbox (the fixture's) lends only old.Image.
	if err := f.set(t, cur.Name, cur.Image, cur.Manifest, old.Image); err != nil {
		t.Fatal(err)
	}
	f.mustBoot(t, "dbbox", "on-old", old)
	f.mustBoot(t, "lendsnew", "on-new", cur)
	f.mustRefuseUnlent(t, "neither", "on-neither", cur)
	// The same request id then goes to a binding that lends it.
	f.mustBoot(t, "lendsnew", "on-neither", cur)
}

// One binding lends both digests of the name, in either order: the driver
// is asked for the current recipe's exact pin, never the name (b).
func TestDatabaseTwoDigestsOfOneNameBootTheChosenPin(t *testing.T) {
	f := newDatabaseDaemonFixture(t, "")
	old := f.recipe
	cur := database.Recipe{Name: old.Name, Image: snapshotPin("b"), Manifest: manifestB(t, old.Manifest)}
	f.bind(t, "oldfirst", old.Image, cur.Image)
	f.bind(t, "newfirst", cur.Image, old.Image)
	if err := f.set(t, cur.Name, cur.Image, cur.Manifest, ""); err != nil {
		t.Fatal(err)
	}
	for _, b := range []string{"oldfirst", "newfirst"} {
		h := f.mustBoot(t, b, "both-"+b, cur)
		if h.ImageDigest != strings.Split(cur.Image, "@")[1] {
			t.Errorf("%s booted %s, want %s", b, h.ImageDigest, cur.Image)
		}
	}
	// Before the move, a binding listing both boots the one recipe, by pin.
	g := newDatabaseDaemonFixture(t, "")
	g.bind(t, "newfirst", cur.Image, g.recipe.Image)
	g.mustBoot(t, "newfirst", "before", g.recipe)
}

// A repeat of a request id keeps its first choice after the recipe moves
// again; a different database name conflicts (d).
func TestDatabaseChoiceIsDurable(t *testing.T) {
	f := newDatabaseDaemonFixture(t, "")
	old := f.recipe
	cur := database.Recipe{Name: old.Name, Image: snapshotPin("b"), Manifest: old.Manifest}
	if err := f.set(t, cur.Name, cur.Image, cur.Manifest, ""); err != nil {
		t.Fatal(err)
	}
	first := f.mustBoot(t, "dbbox", "durable", old)
	if err := f.set(t, cur.Name, snapshotPin("d"), cur.Manifest, ""); err != nil {
		t.Fatal(err)
	}
	again, err := f.acquireOn(t, "dbbox", "durable", old.Name)
	if err != nil || again.Handle != first.Handle || again.ImageDigest != first.ImageDigest {
		t.Fatalf("repeat after the recipe moved again: %+v %v; first %+v", again, err, first)
	}
	if _, err := f.acquireOn(t, "dbbox", "durable", "other-db"); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("the same id for another database: %v", err)
	}
	// A new request now: dbbox lends neither the current nor its previous.
	f.mustRefuseUnlent(t, "dbbox", "fresh", database.Recipe{Name: old.Name, Image: snapshotPin("d")})
}

// Only a replacement an admin set through the daemon makes a previous: a set
// that changes nothing keeps it, a refused --if-image records none, a
// removed recipe forgets it, a recipe edited behind the daemon's set has
// none, and one recipe's previous never serves another name (f and the
// review's attacks).
func TestDatabasePreviousOnlyFromAnAdminsSet(t *testing.T) {
	f := newDatabaseDaemonFixture(t, "")
	old := f.recipe
	cur := database.Recipe{Name: old.Name, Image: snapshotPin("b"), Manifest: old.Manifest}
	f.bind(t, "lendsnew", cur.Image)

	// --if-image naming a pin the recipe does not have: a conflict, no previous.
	if err := f.set(t, cur.Name, cur.Image, cur.Manifest, snapshotPin("e")); !api.IsCode(err, api.CodeConflict) {
		t.Fatalf("stale --if-image: %v", err)
	}
	f.mustBoot(t, "dbbox", "before-move", old)

	if err := f.set(t, cur.Name, cur.Image, cur.Manifest, old.Image); err != nil {
		t.Fatal(err)
	}
	// The same set again changes nothing, and the previous stays.
	if err := f.set(t, cur.Name, cur.Image, cur.Manifest, ""); err != nil {
		t.Fatal(err)
	}
	f.mustBoot(t, "dbbox", "after-noop", old)

	// Another recipe lent on dbbox's image has no previous of its own: its
	// name never reaches example-db's.
	other := database.Recipe{Name: "other-db", Image: snapshotPin("f"), Manifest: old.Manifest}
	if err := f.set(t, other.Name, other.Image, other.Manifest, ""); err != nil {
		t.Fatal(err)
	}
	f.mustRefuseUnlent(t, "dbbox", "other-name", other)

	// rm forgets it: set again, the recipe has no previous.
	if _, err := computeclient.RemoveDatabase(context.Background(), f.owner, cur.Name); err != nil {
		t.Fatal(err)
	}
	if err := f.set(t, cur.Name, cur.Image, cur.Manifest, ""); err != nil {
		t.Fatal(err)
	}
	f.mustRefuseUnlent(t, "dbbox", "after-rm", cur)

	// Back to old through set (previous = cur), then the section is written
	// behind the daemon's set: the stored previous was cur's predecessor's
	// set, not this recipe's, so none is used.
	if err := f.set(t, old.Name, old.Image, old.Manifest, ""); err != nil {
		t.Fatal(err)
	}
	f.mustBoot(t, "lendsnew", "set-back", cur)
	f.setRecipes(t, []database.Recipe{{Name: old.Name, Image: snapshotPin("d"), Manifest: old.Manifest}, other})
	f.mustRefuseUnlent(t, "lendsnew", "hand-edit", database.Recipe{Name: old.Name, Image: snapshotPin("d")})
	f.mustRefuseUnlent(t, "dbbox", "hand-edit-old", database.Recipe{Name: old.Name, Image: snapshotPin("d")})
}

// Dependency layers on a binding that lends only the previous image: the
// layer is keyed to, and built on, that image by its full pin, and the box
// boots it too.
func TestDatabasePreviousRecipeKeysItsLayers(t *testing.T) {
	f := newDatabaseDaemonFixture(t, "")
	ctx := context.Background()
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	driver, err := refdriver.Install(dir, state, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { refdriver.KillAll(state) })
	runtarget.SetDepsRecipe(t, "npm", testRecipe)
	old := f.recipe
	cur := database.Recipe{Name: old.Name, Image: snapshotPin("b"), Manifest: old.Manifest}
	_, err = computeclient.BindRunTarget(ctx, f.owner, computeapi.BindRunTargetRequest{Target: computeapi.RunTarget{Name: "layers", Driver: "database-test", Kind: "box", Isolation: "ephemeral", Images: []string{refPin, old.Image}, Config: map[string]string{"log": f.log, "delegate": driver, "net_off": "1"}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := f.set(t, cur.Name, cur.Image, cur.Manifest, ""); err != nil {
		t.Fatal(err)
	}
	fillBase(t, f.member, "layers", "base-fill")
	request := baseReq("prev-layers", false)
	request.Database = old.Name
	request.Deps = []computeapi.BoxDeps{npmDeps("app")}
	h, err := computeclient.AcquireRunTarget(ctx, f.member, "layers", request)
	if err != nil {
		t.Fatal(err)
	}
	defer computeclient.ReleaseRunTarget(ctx, f.member, "layers", idOf(h.Handle))
	builders := 0
	for _, call := range f.requests(t, "acquire") {
		var a dbArgs
		_ = json.Unmarshal(call.Args, &a)
		if strings.Contains(a.RequestID, "deps-build-") {
			builders++
			if a.Image != old.Image {
				t.Errorf("builder asked for %q, want the previous recipe's pin %q", a.Image, old.Image)
			}
		}
		if a.Database != nil && (a.Image != old.Image || a.Database.Image != old.Image) {
			t.Errorf("box asked for %q with database %+v, want the previous recipe", a.Image, a.Database)
		}
	}
	if builders != 1 {
		t.Fatalf("builders %d", builders)
	}
}

// A binding another machine serves is judged by its host's advert: one
// that advertises only the previous image boots the previous; one whose
// advert cannot tell (none, or at the cap) is never handed the previous,
// though it lists it.
func TestDatabasePreviousRecipeOnALentBinding(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "driver.log")
	rp := newRelayPairConfigured(t, func(string) string { return databaseTestDriver(t, dir) }, map[string]string{"log": log})
	rp.svc.SetHostClass(api.MachineTrusted)
	ctx := context.Background()
	manifest, err := os.ReadFile("../database/testdata/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	old := database.Recipe{Name: "example-db", Image: snapshotPin("a"), Manifest: string(manifest)}
	cur := database.Recipe{Name: old.Name, Image: snapshotPin("b"), Manifest: string(manifest)}
	if err := rp.svc.SetDatabaseRecipesForTest(ctx, rp.project, []database.Recipe{old}); err != nil {
		t.Fatal(err)
	}
	if _, err := computeclient.SetDatabase(ctx, rp.owner, cur.Name, computeapi.SetDatabaseRecipeRequest{Image: cur.Image, Manifest: cur.Manifest}); err != nil {
		t.Fatal(err)
	}
	p, err := rp.owner.GetProject(ctx, "acme")
	if err != nil {
		t.Fatal(err)
	}
	full := make([]string, 16)
	for i := range full {
		full[i] = fmt.Sprintf("other%d@sha256:%s", i, strings.Repeat("d", 64))
	}
	full[3] = old.Image
	for _, c := range []struct {
		name   string
		images []string
		want   string
	}{{"only the previous", []string{refPin, old.Image}, old.Image}, {"at the advert cap", full, cur.Image}, {"both", []string{refPin, old.Image, cur.Image}, cur.Image}} {
		ads := rp.svc.HostAdverts(ctx, rp.project)
		ads[0].Describe.Images = c.images
		if err := rp.svc.Beat(ctx, p, "other", ads); err != nil {
			t.Fatal(err)
		}
		id := "lent-" + strings.ReplaceAll(c.name, " ", "-")
		if _, err := computeclient.AcquireRunTarget(ctx, rp.owner, "sandbox@other", computeapi.AcquireRunTargetRequest{RequestID: id, Database: old.Name}); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		b, _ := os.ReadFile(log)
		var got *dbArgs
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			var r protocol.Request
			var a dbArgs
			if json.Unmarshal([]byte(line), &r) == nil && r.Verb == "acquire" && json.Unmarshal(r.Args, &a) == nil && strings.HasSuffix(a.RequestID, id) {
				got = &a
			}
		}
		if got == nil || got.Database == nil || got.Database.Image != c.want || got.Image != c.want {
			t.Errorf("%s: driver got %+v, want %s", c.name, got, c.want)
		}
	}
}

// databaseTestDriver writes, in dir, a driver that runs
// TestDatabaseProtocolDriver, and answers its path.
func databaseTestDriver(t *testing.T, dir string) string {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	driver := filepath.Join(dir, "database-driver")
	quote := func(s string) string { return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'" }
	if err := os.WriteFile(driver, []byte("#!/bin/sh\nPOTLUCK_DATABASE_TEST_DRIVER=1 exec "+quote(exe)+" -test.run '^TestDatabaseProtocolDriver$'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	return driver
}

// restart closes the fixture's daemon and starts another on its home, as
// after an edit of project.toml by hand (read only when a daemon starts).
func (f *databaseDaemonFixture) restart(t *testing.T) {
	t.Helper()
	f.dm.Close()
	cfg, err := config.LoadFrom(f.home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Human, cfg.Machine = "judy", "mini"
	dm, err := server.New(context.Background(), cfg, nil, wiring.Compute)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dm.Close() })
	f.dm = dm
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	for _, m := range dm.Modules() {
		if s, ok := m.(*runtarget.Service); ok {
			f.svc = s
			driver := filepath.Join(f.home, "database-driver")
			s.SetLookPath(func(string) (string, error) { return driver, nil })
			if err := s.Start(ctx); err != nil {
				t.Fatal(err)
			}
		}
	}
	token := f.member.Token
	f.owner = client.WithHandler(dm.SocketHandler())
	f.owner.Project, f.owner.ProjectFrom = "acme", "flag"
	f.member = client.WithHandler(dm.Handler)
	f.member.Token, f.member.Project, f.member.ProjectFrom = token, "acme", "flag"
}

// editByHand rewrites the project's project.toml with edit, daemon running.
func (f *databaseDaemonFixture) editByHand(t *testing.T, edit func(string) string) {
	t.Helper()
	path := filepath.Join(f.dm.Deps.Store.ProjectDir(f.project), project.FileName)
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	after := edit(string(b))
	if after == string(b) {
		t.Fatal("the hand edit changed nothing")
	}
	if err := os.WriteFile(path, []byte(after), 0600); err != nil {
		t.Fatal(err)
	}
}

// databaseBlock is the [[databases]] table of the recipe named in s.
func databaseBlock(t *testing.T, s string) string {
	t.Helper()
	i := strings.Index(s, "\n[[databases]]\n")
	m := strings.Index(s[i+1:], "\nmanifest = ")
	if i < 0 || m < 0 {
		t.Fatalf("no [[databases]] table in %q", s)
	}
	end := i + 1 + m + 1
	end += strings.Index(s[end:], "\n") + 1
	return s[i:end]
}

// A previous counts only while the recipe stays as the daemon's set left it:
// a hand edit the daemon has read (it restarted on it) forgets it, even when
// a later hand edit puts the same recipe back. A restart alone keeps it.
func TestDatabasePreviousForgottenAfterAHandEdit(t *testing.T) {
	for _, seq := range []string{"image changed and back", "removed and re-added"} {
		t.Run(seq, func(t *testing.T) {
			f := newDatabaseDaemonFixture(t, "")
			old := f.recipe
			cur := database.Recipe{Name: old.Name, Image: snapshotPin("b"), Manifest: old.Manifest}
			if err := f.set(t, cur.Name, cur.Image, cur.Manifest, ""); err != nil {
				t.Fatal(err)
			}
			f.restart(t)
			f.mustBoot(t, "dbbox", "after-restart", old)
			var block string
			f.editByHand(t, func(s string) string {
				block = databaseBlock(t, s)
				if seq == "removed and re-added" {
					return strings.Replace(s, block, "\n", 1)
				}
				return strings.Replace(s, cur.Image, snapshotPin("d"), 1)
			})
			f.restart(t)
			f.editByHand(t, func(s string) string {
				if seq == "removed and re-added" {
					return s + block
				}
				return strings.Replace(s, snapshotPin("d"), cur.Image, 1)
			})
			f.restart(t)
			if got, err := computeclient.Databases(context.Background(), f.member); err != nil || len(got.Databases) != 1 || got.Databases[0].Image != cur.Image {
				t.Fatalf("recipes after the hand edits: %+v %v", got, err)
			}
			f.mustRefuseUnlent(t, "dbbox", "after-hand-edit", cur)
		})
	}
}
