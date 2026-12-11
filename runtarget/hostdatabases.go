package runtarget

// A lender follows its pools' database recipes (oncall-f27kz.22.13). A
// pool's recipes reach a lender only through the heartbeat's databases
// part: the authority answers a trusted host of the project, one that
// lends it boxes now, with each recipe's current and previous image
// (serveDatabases). The lender keeps them per project in
// $ZM_HOME/followed_images.json, apart from every binding: run_targets.toml
// and the owner's images and image_default are never written, so a binding
// bound with --image follows too.
//
// Its own loop (followLoop, never inside RefreshHostImages, whose pull
// could hold the pins loop up for an hour) fetches each followed image, from
// its recipe's GitHub-artifact source only (hostfetch.go), once
// per machine, however many bindings follow it, and checks on every pass
// that each one is still in Docker at its exact digest. A machine-level oci
// box binding shared with the project then lends its effective images: its
// own, then the followed ones present (current before previous), at most
// followAdvertMax in all, so the authority still reads the advert as a
// complete list. Adding needs no idle binding: the driver describes the
// binding with the new images and the class must still isolate, as for a
// bind, before any is advertised.
//
// A followed image serves database acquires (and their dependency layers'
// builders) only: a plain --image or template acquire that would boot one
// is refused, as the snapshot is readable by whoever boots the image. An
// image is lent to a project only once a fetch with that project's
// authority's links loaded it (followHeld), and removed from Docker only
// when the follow's load brought it there, no answer names it, no owner's binding
// names it and no handle booted on it is still listed by its
// driver, running or stopped.

import (
	"cmp"
	"context"
	"encoding/json"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/database"
	"github.com/sengirunners/potluck/imagepins"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/atomicfile"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/teamlink"
	"github.com/sengirunners/potluck/protocol"
	"github.com/sengirunners/potluck/runtarget/rt"
)

const (
	// followFile is the followed set, under the zm home.
	followFile = "followed_images.json"
	// followEvery is how often a lender checks its followed images are
	// still in Docker; an answer that changes them runs a pass at once.
	followEvery = time.Minute
	// followRecipesMax is how many of one project's recipes a lender
	// follows (each its current and previous image); recipes past it are
	// reported over the budget, never fetched.
	followRecipesMax = 4
	// followImagesMax is how many followed images one machine holds, all
	// projects together.
	followImagesMax = 2 * followRecipesMax
	// followAdvertMax is the most images a following binding advertises:
	// one below advertImagesMax, at which the authority stops trusting an
	// advert as a complete list (lendsPin).
	followAdvertMax = advertImagesMax - 1
	// followAnswerMax bounds the recipes one answer carries.
	followAnswerMax = 32
	// followReportMax bounds the missing images one report carries.
	followReportMax = 32
	// followHeldLimit bounds one look at the engine's images.
	followHeldLimit = 30 * time.Second
	// followRmLimit bounds one image removal.
	followRmLimit = 2 * time.Minute
)

// followWhy is why a followed image is not lent: one of the states below,
// never a guess from error text.
type followWhy string

const (
	followPulling      followWhy = "pulling"
	followNotInDocker  followWhy = "not in Docker"
	followNoSource     followWhy = "no source: set the recipe with --artifact"
	followOverBudget   followWhy = "over the followed-image budget"
	followAdvertFull   followWhy = "over the advert's image limit"
	followNoDatabase   followWhy = "the driver lists no " + protocol.CapDatabase
	followDriverRefuse followWhy = "the driver did not take it"
	followNoIsolation  followWhy = "with it the binding does not isolate"
)

// databasesAnswer is the authority's answer in the databases part.
type databasesAnswer struct {
	Recipes []followRecipe `json:"recipes"`
	// Links answer the lender's wants, each good for one request
	// (dbsource.go); never written anywhere.
	Links []artifactURL `json:"links,omitempty"`
}

// followRecipe is one recipe as a lender follows it: no manifest (it comes
// with each acquire).
type followRecipe struct {
	Name     string       `json:"name"`
	Current  followImage  `json:"current"`
	Previous *followImage `json:"previous,omitempty"`
}

type followImage struct {
	Image string `json:"image"`
	// Artifact: the image has a GitHub-artifact source at the authority, of
	// a zip of Size bytes; Expired: GitHub no longer serves it
	// (hostfetch.go). An image with no source is not followed.
	Artifact bool   `json:"artifact,omitempty"`
	Source   string `json:"source,omitempty"` // which artifact: <run id>/<artifact id>
	Size     int64  `json:"size,omitempty"`
	Expired  bool   `json:"expired,omitempty"`
}

// followState is the file: what each project's authority last answered,
// the images the follow fetched (followHeld), and which handle booted
// which of them.
type followState struct {
	Projects map[string]*followProject `json:"projects,omitempty"`
	Held     map[string]*followHeld    `json:"held,omitempty"`  // image -> how the follow holds it
	Uses     map[string]string         `json:"uses,omitempty"`  // handle -> image
	Sizes    map[string]int64          `json:"sizes,omitempty"` // image -> its size, as a load learned it
}

// followHeld is one image the follow fetched. For are the projects a fetch
// succeeded for: an image is lent to a project only when a fetch with that
// project's authority's links loaded it, never because another project's fetch,
// or the owner, put it in Docker. Pulled: Docker did not hold it before
// the follow's load, so the follow may remove it; an image that was there
// already is never removed by the follow.
type followHeld struct {
	CLI    string   `json:"cli"`
	Pulled bool     `json:"pulled"`
	For    []string `json:"for,omitempty"`
}

// followProject is a project's last answer. Lent false: its authority
// stopped answering (not trusted now, not a host now, or a build without
// the part), so nothing is lent for it, and what it named stays in Docker
// until an answer leaves it out.
type followProject struct {
	Recipes []followRecipe `json:"recipes"`
	Lent    bool           `json:"lent"`
}

// followSet is one binding's followed images for one project, as the last
// pass accepted them for the owner's images it then had.
type followSet struct {
	owner   []string
	add     []string
	missing []computeapi.FollowedMissing
}

// hostFollow is the lender's state (in hostState) and the authority's
// record of what its lenders report.
type hostFollow struct {
	pass     sync.Mutex // one pass at a time
	mu       sync.Mutex
	loaded   bool
	path     string
	st       followState
	accepted map[string]followSet         // project \x00 binding -> set
	wanting  map[string][]string          // project \x00 binding -> images the last pass wanted
	pulling  map[string]bool              // image -> a fetch runs now
	heard    map[string]map[string]string // authority: project -> machine -> last report
	kickOnce sync.Once
	kick     chan struct{}
	fetches  map[string]*artifactFetch // image -> its fetch running now (hostfetch.go)
	fails    map[string]fetchFail      // image -> how its last fetch failed
	seams    fetchSeams
}

func followKey(project, binding string) string { return project + "\x00" + binding }

// load reads the file once (a missing or unreadable one is an empty set).
// f.mu held.
func (f *hostFollow) load(home string) {
	if f.loaded {
		return
	}
	f.loaded, f.path = true, filepath.Join(home, followFile)
	if b, err := os.ReadFile(f.path); err == nil {
		_ = json.Unmarshal(b, &f.st)
	}
}

// save writes the file. f.mu held.
func (f *hostFollow) save() {
	b, err := json.Marshal(f.st)
	if err == nil {
		_ = atomicfile.WritePrivate(f.path, b)
	}
}

func (s *Service) follow() *hostFollow {
	f := &s.host.follow
	f.mu.Lock()
	f.load(s.d.Config.Home)
	f.mu.Unlock()
	return f
}

func (f *hostFollow) kicker() chan struct{} {
	f.kickOnce.Do(func() { f.kick = make(chan struct{}, 1) })
	return f.kick
}

// kickFollow runs a pass soon.
func (s *Service) kickFollow() {
	select {
	case s.host.follow.kicker() <- struct{}{}:
	default:
	}
}

// ---- the authority ----

// serveDatabases answers a lender's databases part with the project's
// recipes: only to a trusted machine that lends the project boxes now. A
// lender from before the part sends none and gets none. It makes no
// network call and never refuses the beat.
func (s *Service) serveDatabases(ctx context.Context, p api.Project, v json.RawMessage) (json.RawMessage, error) {
	if v == nil {
		return nil, nil
	}
	machine := core.SubjectOf(ctx).Machine
	if !s.databasesHost(ctx, p.ID, machine) {
		return nil, nil
	}
	s.heardFollow(p, machine, v)
	var wants computeapi.FollowedImages
	_ = json.Unmarshal(v, &wants)
	ans := databasesAnswer{Recipes: []followRecipe{}}
	for _, r := range database.Recipes(s.d.Projects, p.ID) {
		if len(ans.Recipes) == followAnswerMax {
			break
		}
		fr := followRecipe{Name: r.Name, Current: followImage{Image: r.Image}}
		if prev := s.previousRecipe(ctx, &protocol.Database{Project: p.ID, Name: r.Name, Image: r.Image, Manifest: r.Manifest}); prev != nil {
			fr.Previous = &followImage{Image: prev.Image}
		}
		ans.Recipes = append(ans.Recipes, fr)
	}
	sourced := s.sourcedImages(ctx, p.ID, ans.Recipes)
	now := time.Now()
	for i := range ans.Recipes {
		for _, im := range []*followImage{&ans.Recipes[i].Current, ans.Recipes[i].Previous} {
			if im == nil {
				continue
			}
			if sw, ok := sourced[im.Image]; ok {
				im.Artifact, im.Size, im.Expired = true, sw.src.Size, sw.src.gone(now)
				im.Source = strconv.FormatInt(sw.src.RunID, 10) + "/" + strconv.FormatInt(sw.src.ArtifactID, 10)
			}
		}
	}
	ans.Links = s.linksFor(p.ID, machine, wants.Wants, sourced)
	b, err := json.Marshal(ans)
	if err != nil {
		return nil, nil
	}
	return b, nil
}

// databasesHost says whether machine may follow project's recipes: an
// enrolled host, trusted (as hostTrusted asks), whose beat carries box
// adverts for the project now (a member's machine that lends nothing is
// told nothing). The run_targets part is served before this one, so its
// adverts are this beat's.
func (s *Service) databasesHost(ctx context.Context, project, machine string) bool {
	if machine == "" || !s.enrolledHost(ctx, project, machine) || s.classAtHandOver(ctx, project, machine) != api.MachineTrusted {
		return false
	}
	s.adverts.mu.Lock()
	set, ok := s.adverts.by[project][machine]
	s.adverts.mu.Unlock()
	return ok && len(set.ads) > 0 && time.Since(set.at) <= advertStale
}

// heardFollow keeps machine's report for project, and logs it when it
// changed.
func (s *Service) heardFollow(p api.Project, machine string, v json.RawMessage) {
	var rep computeapi.FollowedImages
	if json.Unmarshal(v, &rep) != nil {
		return
	}
	rep = cleanFollowReport(rep)
	b, _ := json.Marshal(rep)
	f := &s.host.follow
	f.mu.Lock()
	if f.heard == nil {
		f.heard = map[string]map[string]string{}
	}
	if f.heard[p.ID] == nil {
		f.heard[p.ID] = map[string]string{}
	}
	same := f.heard[p.ID][machine] == string(b)
	f.heard[p.ID][machine] = string(b)
	f.mu.Unlock()
	if same {
		return
	}
	var missing []string
	for _, m := range rep.Missing {
		missing = append(missing, m.Image+": "+m.Why)
	}
	s.logInfo("database recipes: a lender's followed images", "project", p.Slug, "machine", machine,
		"lends", strings.Join(rep.Lends, ","), "missing", strings.Join(missing, "; "))
}

// LenderFollows is what machine last reported following for project (its
// id) at this authority; ok false when it reported nothing.
func (s *Service) LenderFollows(project, machine string) (computeapi.FollowedImages, bool) {
	f := &s.host.follow
	f.mu.Lock()
	raw, ok := f.heard[project][machine]
	f.mu.Unlock()
	var rep computeapi.FollowedImages
	if !ok || json.Unmarshal([]byte(raw), &rep) != nil {
		return rep, false
	}
	return rep, true
}

// cleanFollowReport keeps a report's pins and its lines bounded.
func cleanFollowReport(in computeapi.FollowedImages) computeapi.FollowedImages {
	var out computeapi.FollowedImages
	for _, im := range in.Lends {
		if len(out.Lends) < followImagesMax && rt.ImagePinned(im) {
			out.Lends = append(out.Lends, im)
		}
	}
	for _, m := range in.Missing {
		if len(out.Missing) < followReportMax && rt.ImagePinned(m.Image) {
			out.Missing = append(out.Missing, computeapi.FollowedMissing{Image: m.Image, Why: cutLine(m.Why, 80), Detail: cutLine(m.Detail, 300)})
		}
	}
	return out
}

// ---- the lender ----

// databasesRequest is the lender's databases part: what it follows for the
// project now, sent only while it lends the project an oci box binding;
// the answer replaces what it follows.
func (s *Service) databasesRequest(ctx context.Context, b teamlink.Beat) (json.RawMessage, func(context.Context, json.RawMessage), error) {
	project := b.Snap.Project.ID
	if !s.followsFor(ctx, project) {
		return nil, nil, nil
	}
	rep := s.follow().report(project)
	rep.Wants = s.follow().fetchWants(project)
	raw, err := json.Marshal(rep)
	if err != nil {
		return nil, nil, nil
	}
	return raw, func(_ context.Context, ans json.RawMessage) { s.followAnswer(project, ans) }, nil
}

// followsFor says whether this machine lends project an oci box binding now
// (one its beat advertises).
func (s *Service) followsFor(ctx context.Context, project string) bool {
	ads := s.HostAdverts(ctx, project)
	if len(ads) == 0 {
		return false
	}
	s.host.mu.Lock()
	ts, err := s.hostBindings()
	s.host.mu.Unlock()
	if err != nil {
		return false
	}
	for _, t := range followers(ts, project) {
		if slices.ContainsFunc(ads, func(a computeapi.RunTargetAdvert) bool { return a.Binding == t.Name }) {
			return true
		}
	}
	return false
}

// followers are the bindings of ts that may follow project's recipes:
// machine-level oci boxes shared with it, with images and an OCI CLI.
func followers(ts []computeapi.HostRunTarget, project string) []computeapi.RunTarget {
	var out []computeapi.RunTarget
	for _, t := range ts {
		b := t.RunTarget
		if sharedWith(t, project) && b.Kind == computeapi.RunTargetKindBox && b.Host == "" && b.Config["vm"] == "oci" &&
			b.Config["oci_cli"] != "" && len(b.Images) > 0 {
			out = append(out, b)
		}
	}
	return out
}

// followAnswer takes project's authority's answer. None (an authority that
// does not answer this machine) lends nothing for it and keeps what it
// named on disk.
func (s *Service) followAnswer(project string, ans json.RawMessage) {
	var a databasesAnswer
	lent := len(ans) > 0 && json.Unmarshal(ans, &a) == nil
	recipes := cleanRecipes(a.Recipes)
	f := s.follow()
	if lent {
		f.takeLinks(project, a.Links)
	}
	f.mu.Lock()
	fp := f.st.Projects[project]
	var changed bool
	switch {
	case !lent && fp == nil:
	case !lent:
		changed = fp.Lent
		fp.Lent = false
	default:
		changed = fp == nil || !fp.Lent || !reflect.DeepEqual(fp.Recipes, recipes)
		if f.st.Projects == nil {
			f.st.Projects = map[string]*followProject{}
		}
		f.st.Projects[project] = &followProject{Recipes: recipes, Lent: true}
	}
	if changed {
		if !lent {
			f.dropAccepted(project)
		}
		f.save()
	}
	f.mu.Unlock()
	if changed {
		s.kickFollow()
		if !lent && s.link != nil {
			s.link.KickBeat()
		}
	}
}

// followGone forgets project, whose access ended: what it named may go.
func (s *Service) followGone(project string) {
	f := s.follow()
	f.mu.Lock()
	_, had := f.st.Projects[project]
	delete(f.st.Projects, project)
	f.dropAccepted(project)
	if had {
		f.save()
	}
	f.mu.Unlock()
	if had {
		s.kickFollow()
	}
}

// dropAccepted forgets project's accepted sets. f.mu held.
func (f *hostFollow) dropAccepted(project string) {
	for k := range f.accepted {
		if strings.HasPrefix(k, project+"\x00") {
			delete(f.accepted, k)
		}
	}
}

// cleanRecipes keeps an answer's well-formed recipes (pinned images, a
// previous that differs from its current), at most followAnswerMax.
func cleanRecipes(in []followRecipe) []followRecipe {
	out := []followRecipe{}
	for _, r := range in {
		if len(out) == followAnswerMax {
			break
		}
		if r.Name == "" || !rt.ImagePinned(r.Current.Image) {
			continue
		}
		c := followRecipe{Name: cutLine(r.Name, 64), Current: cleanImage(r.Current)}
		if r.Previous != nil && rt.ImagePinned(r.Previous.Image) && r.Previous.Image != r.Current.Image {
			p := cleanImage(*r.Previous)
			c.Previous = &p
		}
		out = append(out, c)
	}
	return out
}

// cleanImage keeps an answer's image fields that are well formed.
func cleanImage(in followImage) followImage {
	out := followImage{Image: in.Image}
	if in.Artifact && in.Size > 0 {
		out.Artifact, out.Source, out.Size, out.Expired = true, cutLine(in.Source, 64), in.Size, in.Expired
	}
	return out
}

// wantedImages are the images recipes ask a lender to follow, current
// before previous, the first followRecipesMax recipes'; over are the rest's.
func wantedImages(recipes []followRecipe) (want, over []string) {
	add := func(to *[]string, im string) {
		if !slices.Contains(want, im) && !slices.Contains(over, im) {
			*to = append(*to, im)
		}
	}
	for i, r := range recipes {
		if i < followRecipesMax {
			add(&want, r.Current.Image)
		}
	}
	for i, r := range recipes {
		if i < followRecipesMax && r.Previous != nil {
			add(&want, r.Previous.Image)
		}
	}
	for i, r := range recipes {
		if i >= followRecipesMax {
			add(&over, r.Current.Image)
			if r.Previous != nil {
				add(&over, r.Previous.Image)
			}
		}
	}
	return want, over
}

// report is what this machine follows for project now. f.mu not held.
func (f *hostFollow) report(project string) computeapi.FollowedImages {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out computeapi.FollowedImages
	keys := make([]string, 0, len(f.accepted))
	for k := range f.accepted {
		if strings.HasPrefix(k, project+"\x00") {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		mergeFollowed(&out, f.accepted[k])
	}
	f.mergePulling(&out, project+"\x00", "")
	return out
}

// view is binding's followed images across every project, for the owner's
// host list; nil when it follows nothing.
func (f *hostFollow) view(binding string) *computeapi.FollowedImages {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out computeapi.FollowedImages
	keys := make([]string, 0, len(f.accepted))
	for k := range f.accepted {
		if strings.HasSuffix(k, "\x00"+binding) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		mergeFollowed(&out, f.accepted[k])
	}
	f.mergePulling(&out, "", "\x00"+binding)
	if len(out.Lends) == 0 && len(out.Missing) == 0 {
		return nil
	}
	return &out
}

func mergeFollowed(out *computeapi.FollowedImages, set followSet) {
	for _, im := range set.add {
		if !slices.Contains(out.Lends, im) {
			out.Lends = append(out.Lends, im)
		}
	}
	for _, m := range set.missing {
		if !slices.ContainsFunc(out.Missing, func(o computeapi.FollowedMissing) bool { return o.Image == m.Image }) && len(out.Missing) < followReportMax {
			out.Missing = append(out.Missing, m)
		}
	}
}

// mergePulling adds each image a fetch runs for now, wanted by a key with
// prefix and suffix, that out does not name yet. f.mu held.
func (f *hostFollow) mergePulling(out *computeapi.FollowedImages, prefix, suffix string) {
	keys := make([]string, 0, len(f.wanting))
	for k := range f.wanting {
		if strings.HasPrefix(k, prefix) && strings.HasSuffix(k, suffix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, im := range f.wanting[k] {
			if f.pulling[im] && !slices.Contains(out.Lends, im) && len(out.Missing) < followReportMax &&
				!slices.ContainsFunc(out.Missing, func(o computeapi.FollowedMissing) bool { return o.Image == im }) {
				out.Missing = append(out.Missing, computeapi.FollowedMissing{Image: im, Why: string(followPulling)})
			}
		}
	}
}

// followed are the images b lends project beside the owner's: none unless
// the last pass accepted them for the images b has now.
func (s *Service) followed(project string, b computeapi.RunTarget) []string {
	f := s.follow()
	f.mu.Lock()
	defer f.mu.Unlock()
	if fp := f.st.Projects[project]; fp == nil || !fp.Lent {
		return nil
	}
	set, ok := f.accepted[followKey(project, b.Name)]
	if !ok || !slices.Equal(set.owner, b.Images) {
		return nil
	}
	return slices.Clone(set.add)
}

// effective is b with the images it lends project: its own, then the
// followed ones.
func (s *Service) effective(project string, b computeapi.RunTarget) (computeapi.RunTarget, []string) {
	add := s.followed(project, b)
	if len(add) > 0 {
		b.Images = slices.Concat(b.Images, add)
	}
	return b, add
}

// pinnedIn is the image of images a box acquire naming name boots, as the
// driver finds it: the first that is name, or whose name is.
func pinnedIn(images []string, name string) (string, bool) {
	for _, im := range images {
		if im == name || rt.ImageName(im) == name && strings.Contains(im, "@") {
			return im, true
		}
	}
	return "", false
}

// followedAcquire checks a relayed acquire against b's effective images
// (b is effective already; added are its followed ones). A database
// acquire naming a followed image b does not lend now is refused. A followed image boots only for
// a database acquire naming it, or a dependency layer's builder (a
// request_id only the daemon makes) naming its full pin, and only while
// it is still in Docker. image is the followed image it boots, if any.
func (s *Service) followedAcquire(ctx context.Context, b computeapi.RunTarget, added []string, m map[string]json.RawMessage, rid string) (image string, err error) {
	var db *protocol.Database
	if raw, ok := m["database"]; ok {
		if json.Unmarshal(raw, &db) != nil || db == nil {
			return "", api.Errorf(api.CodeBadRequest, "a relayed acquire's database is a recipe")
		}
		if _, ok := pinnedIn(b.Images, db.Image); !ok && s.followHeld(db.Image) {
			// Withdrawn here (gone from Docker, not accepted yet, or for
			// another project): never handed to the driver.
			return "", api.Errorf(api.CodeBadRequest, "run target %s does not lend database %s's image %s", b.Name, db.Name, db.Image)
		}
	}
	if len(added) == 0 {
		return "", nil
	}
	var name string
	if raw, ok := m["image"]; ok && json.Unmarshal(raw, &name) != nil {
		return "", api.Errorf(api.CodeBadRequest, "a relayed acquire's image is a string")
	}
	if name == "" {
		return "", nil // the binding's first image: the owner's
	}
	im, ok := pinnedIn(b.Images, name)
	if !ok || !slices.Contains(added, im) {
		return "", nil
	}
	_, id, _ := splitActorKey(rid)
	switch {
	case db != nil && db.Image == im:
	case db == nil && builderRequest(id) && name == im:
	default:
		return "", api.Errorf(api.CodeForbidden, "image %s is lent on %s for database snapshots only: ask for it with --database", im, b.Name)
	}
	if !s.ociHolds(ctx, b.Config["oci_cli"], im) {
		s.followVanished(im)
		return "", api.Errorf(api.CodeUnavailable, "run target %s no longer holds image %s: it is fetched again", b.Name, im)
	}
	return im, nil
}

// followHeld says whether image is one this machine holds for following.
func (s *Service) followHeld(image string) bool {
	f := s.follow()
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.st.Held[image]
	return ok
}

// followVanished withdraws image from every binding at once (it left
// Docker behind the daemon); the next pass fetches it again.
func (s *Service) followVanished(image string) {
	f := s.follow()
	f.mu.Lock()
	for k, set := range f.accepted {
		if i := slices.Index(set.add, image); i >= 0 {
			set.add = slices.Delete(slices.Clone(set.add), i, i+1)
			set.missing = append(set.missing, computeapi.FollowedMissing{Image: image, Why: string(followNotInDocker)})
			f.accepted[k] = set
		}
	}
	f.mu.Unlock()
	s.kickFollow()
	if s.link != nil {
		s.link.KickBeat()
	}
}

// followUsed records that handle booted the followed image.
func (s *Service) followUsed(handle, image string) {
	f := s.follow()
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.st.Uses == nil {
		f.st.Uses = map[string]string{}
	}
	f.st.Uses[handle] = image
	f.save()
}

// ociHolds says whether cli's engine holds image at its exact digest, as
// potluck host asks before a pull (imagepins.Held).
func (s *Service) ociHolds(ctx context.Context, cli, image string) bool {
	if cli == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, followHeldLimit)
	defer cancel()
	out, err := exec.CommandContext(ctx, cli, imagepins.HeldArgs(image)...).Output()
	return err == nil && imagepins.Held(string(out), image)
}

// followLoop runs RefreshFollowedImages at start, every followEvery, and
// when an answer changes what is followed, until ctx ends.
func (s *Service) followLoop(ctx context.Context) {
	t := time.NewTicker(followEvery)
	defer t.Stop()
	kick := s.host.follow.kicker()
	for {
		s.RefreshFollowedImages(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-kick:
		}
	}
}

// RefreshFollowedImages is one pass of the follow: fetch what is wanted
// and missing, check what is held is still in Docker, accept each
// binding's followed images through a describe, and remove from Docker
// what nothing wants or uses any more.
func (s *Service) RefreshFollowedImages(ctx context.Context) {
	if ctx.Err() != nil || !s.host.done.Load() {
		return
	}
	f := s.follow()
	f.pass.Lock()
	defer f.pass.Unlock()
	s.host.mu.Lock()
	ts, err := s.hostBindings()
	s.host.mu.Unlock()
	if err != nil {
		return
	}
	f.mu.Lock()
	var projects []string
	recipes := map[string][]followRecipe{}
	lent := map[string]bool{}
	for p, fp := range f.st.Projects {
		projects = append(projects, p)
		recipes[p], lent[p] = slices.Clone(fp.Recipes), fp.Lent
	}
	prev := f.accepted
	f.mu.Unlock()
	sort.Strings(projects)

	// What each project wants, within the budget: followRecipesMax recipes
	// a project, followImagesMax images the machine.
	why := map[string]computeapi.FollowedMissing{} // followKey(project, image) -> why it is not lent
	wants := map[string][]string{}                 // project -> images, current before previous
	over := map[string]map[string]bool{}           // project -> images over the budget
	var order []string                             // distinct images to hold, in want order
	cliOf := map[string]string{}
	wantedBy := map[string][]string{} // image -> projects within the budget
	wanting := map[string][]string{}
	for _, p := range projects {
		fs := followers(ts, p)
		if !lent[p] || len(fs) == 0 {
			continue
		}
		want, past := wantedImages(recipes[p])
		over[p] = map[string]bool{}
		for _, im := range past {
			over[p][im] = true
		}
		for _, im := range want {
			if !slices.Contains(order, im) {
				if len(order) >= followImagesMax {
					over[p][im] = true
					continue
				}
				order = append(order, im)
				cliOf[im] = fs[0].Config["oci_cli"]
			}
			wantedBy[im] = append(wantedBy[im], p)
		}
		wants[p] = slices.Concat(want, past)
		for _, b := range fs {
			wanting[followKey(p, b.Name)] = wants[p]
		}
	}
	f.mu.Lock()
	f.wanting = wanting
	f.mu.Unlock()

	// Each image once per machine, fetched from its GitHub-artifact source
	// (hostfetch.go), and lent only to the projects a fetch with their
	// authority's links loaded it for. No registry is ever asked: the
	// engine would send its owner's stored logins.
	srcOf := map[string]followImage{} // followKey(project, image) -> the answer's image
	current := map[string]bool{}
	for _, p := range projects {
		if !lent[p] {
			continue
		}
		for _, r := range recipes[p] {
			srcOf[followKey(p, r.Current.Image)] = r.Current
			current[r.Current.Image] = true
			if r.Previous != nil {
				srcOf[followKey(p, r.Previous.Image)] = *r.Previous
			}
		}
	}
	for _, im := range order {
		if ctx.Err() != nil {
			return
		}
		cli, ps := cliOf[im], wantedBy[im]
		present := s.ociHolds(ctx, cli, im)
		h := f.held(im)
		if !present && len(h.For) > 0 && !f.fetching(im) {
			h.For = nil // gone from Docker: fetched again before it is lent again
			f.setHeld(im, h)
		}
		var need, sourced []string
		for _, p := range ps {
			if !slices.Contains(h.For, p) {
				need = append(need, p)
				if srcOf[followKey(p, im)].Artifact {
					sourced = append(sourced, p)
				}
			}
		}
		if len(need) == 0 {
			continue
		}
		m := computeapi.FollowedMissing{Image: im, Why: string(followNoSource)}
		if len(sourced) > 0 {
			m = s.artifactStep(ctx, ts, cli, im, srcOf[followKey(sourced[0], im)], sourced, current[im], present)
		}
		for _, p := range need {
			if slices.Contains(sourced, p) {
				why[followKey(p, im)] = m
			} else {
				why[followKey(p, im)] = computeapi.FollowedMissing{Image: im, Why: string(followNoSource)}
			}
		}
	}

	// Each binding's followed images, through its driver's describe.
	accepted := map[string]followSet{}
	for _, p := range projects {
		for _, b := range followers(ts, p) {
			if len(wants[p]) == 0 {
				continue
			}
			key := followKey(p, b.Name)
			set := followSet{owner: slices.Clone(b.Images)}
			var cands []string
			room := followAdvertMax - len(b.Images)
			for _, im := range wants[p] {
				switch m, bad := why[followKey(p, im)]; {
				case slices.Contains(b.Images, im): // the owner lends it already
				case over[p][im]:
					set.missing = append(set.missing, computeapi.FollowedMissing{Image: im, Why: string(followOverBudget)})
				case bad:
					set.missing = append(set.missing, m)
				case len(cands) >= room:
					set.missing = append(set.missing, computeapi.FollowedMissing{Image: im, Why: string(followAdvertFull)})
				default:
					cands = append(cands, im)
				}
			}
			add, more := s.followDescribe(ctx, b, cands, prev[key])
			set.add, set.missing = add, append(set.missing, more...)
			accepted[key] = set
		}
	}
	f.mu.Lock()
	changed := !followSetsEqual(f.accepted, accepted)
	f.accepted = accepted
	f.mu.Unlock()
	if changed && s.link != nil {
		s.link.KickBeat() // the next heartbeat advertises them at once
	}
	s.dropFollowed(ctx, ts)
}

// followDescribe is which of cands b lends beside its own images: all, when
// the driver describes b with them, lists database snapshots and the class
// still isolates (as a bind checks); else each one that passes alone with
// those before it. A set the last pass accepted for the same images is
// kept without asking again.
func (s *Service) followDescribe(ctx context.Context, b computeapi.RunTarget, cands []string, last followSet) (add []string, missing []computeapi.FollowedMissing) {
	if len(cands) == 0 {
		return nil, nil
	}
	if slices.Equal(last.owner, b.Images) && slices.Equal(last.add, cands) {
		return slices.Clone(cands), nil
	}
	try := func(extra []string) (followWhy, string) {
		eb := b
		eb.Images = slices.Concat(b.Images, extra)
		d, err := s.describeOf(ctx, eb)
		switch {
		case err != nil:
			return followDriverRefuse, oneLine(errText(err))
		case !slices.Contains(d.Capabilities, protocol.CapDatabase):
			return followNoDatabase, ""
		case !stricter(eb, d).UntrustedCapable():
			return followNoIsolation, stricter(eb, d).CannotIsolate("potluck-driver-" + eb.Driver)
		}
		return "", ""
	}
	if w, _ := try(cands); w == "" {
		return slices.Clone(cands), nil
	}
	for _, im := range cands {
		if w, detail := try(append(slices.Clone(add), im)); w != "" {
			missing = append(missing, computeapi.FollowedMissing{Image: im, Why: string(w), Detail: detail})
			continue
		}
		add = append(add, im)
	}
	return add, missing
}

func followSetsEqual(a, b map[string]followSet) bool {
	if len(a) != len(b) {
		return false
	}
	for k, x := range a {
		y, ok := b[k]
		if !ok || !slices.Equal(x.owner, y.owner) || !slices.Equal(x.add, y.add) || !reflect.DeepEqual(x.missing, y.missing) {
			return false
		}
	}
	return true
}

// held is how the follow holds image (zero: it does not).
func (f *hostFollow) held(image string) followHeld {
	f.mu.Lock()
	defer f.mu.Unlock()
	if h := f.st.Held[image]; h != nil {
		return followHeld{CLI: h.CLI, Pulled: h.Pulled, For: slices.Clone(h.For)}
	}
	return followHeld{}
}

func (f *hostFollow) setHeld(image string, h followHeld) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.st.Held == nil {
		f.st.Held = map[string]*followHeld{}
	}
	f.st.Held[image] = &h
	f.save()
}

func (f *hostFollow) setPulling(image string, on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.pulling == nil {
		f.pulling = map[string]bool{}
	}
	if on {
		f.pulling[image] = true
	} else {
		delete(f.pulling, image)
	}
}

// dropFollowed removes from Docker each image the follow loaded that no
// project's answer names, no owner's binding names and no handle listed by
// its driver uses.
func (s *Service) dropFollowed(ctx context.Context, ts []computeapi.HostRunTarget) {
	f := s.follow()
	f.mu.Lock()
	named := map[string]bool{}
	for _, fp := range f.st.Projects {
		for _, r := range fp.Recipes {
			named[r.Current.Image] = true
			if r.Previous != nil {
				named[r.Previous.Image] = true
			}
		}
	}
	held := map[string]followHeld{}
	for im, h := range f.st.Held {
		if !named[im] {
			held[im] = *h
		}
	}
	uses := map[string]string{}
	for h, im := range f.st.Uses {
		uses[h] = im
	}
	for im := range f.st.Sizes {
		if !named[im] && f.st.Held[im] == nil {
			delete(f.st.Sizes, im)
		}
	}
	f.mu.Unlock()
	if len(held) == 0 && len(uses) == 0 {
		return
	}
	owners, live, ok := s.followUses(ctx, ts, uses)
	if !ok {
		return // an owner's binding unread could name one
	}
	for h := range uses {
		if !live[h] {
			f.forgetUse(h)
		}
	}
	for im, h := range held {
		if ctx.Err() != nil {
			return
		}
		if owners[im] || !h.Pulled {
			f.release(im) // the owner's, or in Docker before the follow: never the follow's to remove
			continue
		}
		inUse := false
		for h, u := range uses {
			if u == im && live[h] {
				inUse = true
			}
		}
		if inUse {
			continue
		}
		if err := s.removeFollowed(ctx, h.CLI, im); err != nil {
			s.logInfo("run targets: a followed image not removed yet", "image", im, "err", oneLine(err.Error()))
			continue
		}
		f.release(im)
		s.logInfo("run targets: removed a followed image no recipe names", "image", im)
	}
}

// followUses are the images owners' bindings name, and which of uses'
// handles their driver still lists, running or stopped (unknown is not
// ended); ok false when the owners' bindings could not be read. One whose
// binding is gone is not live (the engine itself still refuses to remove
// an image a container uses).
func (s *Service) followUses(ctx context.Context, ts []computeapi.HostRunTarget, uses map[string]string) (owners, live map[string]bool, ok bool) {
	owners = map[string]bool{}
	sites, ok := s.imageSites()
	if !ok {
		return nil, nil, false
	}
	for _, st := range sites {
		for _, im := range st.b.Images {
			owners[im] = true
		}
	}
	live = map[string]bool{}
	for _, t := range ts {
		var mine []string
		for h := range uses {
			if handleOfBinding(h, t.RunTarget) {
				mine = append(mine, h)
			}
		}
		if len(mine) == 0 {
			continue
		}
		var v computeapi.RunTargetView
		s.addLive(ctx, &v, t.RunTarget)
		for _, h := range mine {
			if v.Error != "" || slices.Contains(v.Live, h) {
				live[h] = true
			}
		}
	}
	return owners, live, true
}

// followInUse are the images owners' bindings name and the followed images
// a live handle uses.
func (s *Service) followInUse(ctx context.Context, ts []computeapi.HostRunTarget) (owners, used map[string]bool, ok bool) {
	f := s.follow()
	f.mu.Lock()
	uses := maps.Clone(f.st.Uses)
	f.mu.Unlock()
	owners, live, ok := s.followUses(ctx, ts, uses)
	if !ok {
		return nil, nil, false
	}
	used = map[string]bool{}
	for h, im := range uses {
		if live[h] {
			used[im] = true
		}
	}
	return owners, used, true
}

func (f *hostFollow) forgetUse(handle string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.st.Uses[handle]; ok {
		delete(f.st.Uses, handle)
		f.save()
	}
}

// release forgets image as this machine's followed image.
func (f *hostFollow) release(image string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.st.Held[image]; ok {
		delete(f.st.Held, image)
		f.save()
	}
}

// removeFollowed removes the follow's name for image, an image the follow
// loaded: the image goes with it unless someone else named it since. Never
// by its pin: removing a pin removes every name on that image, an owner's
// too.
func (s *Service) removeFollowed(ctx context.Context, cli, image string) error {
	own := followName(image)
	if !s.ociHas(ctx, cli, own) {
		return nil
	}
	return removeImage(ctx, cli, own)
}

// removeImage removes image from the OCI engine. Without --force, the
// engine itself refuses an image a container still uses.
func removeImage(ctx context.Context, cli, image string) error {
	ctx, cancel := context.WithTimeout(ctx, followRmLimit)
	defer cancel()
	out, err := exec.CommandContext(ctx, cli, "image", "rm", "--", image).CombinedOutput()
	if err != nil {
		return cmdErr(err, out)
	}
	return nil
}

func cmdErr(err error, out []byte) error {
	tail := strings.TrimSpace(string(out))
	if len(tail) > 300 {
		tail = "..." + strings.ToValidUTF8(tail[len(tail)-300:], "")
	}
	return api.Errorf(api.CodeInternal, "%s", cmp.Or(tail, err.Error()))
}
