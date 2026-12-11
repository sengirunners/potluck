package runtarget

// A database recipe's image source (oncall-f27kz.22.13): where a lender with
// no registry login and no GitHub token fetches a private snapshot image.
// The one kind is github-artifact {repo, run_id, artifact}: a GitHub Actions
// artifact whose zip holds the image as image.tar. A pool admin names it on
// database set; the authority reads the artifact's id, zip size, zip sha256
// and expiry with its runner broker's App, for a repository connected to
// this pool and named by the recipe's manifest, and keeps them per recipe
// image in the project's own store (never project.toml, never the
// protocol.Database a driver compares). Nothing a pool admin sets is a URL.
//
// A lender asks for a download link in the heartbeat's databases part
// (FollowedImages.Wants). The authority resolves it in the background: it
// mints a token for that one repository with actions read, asks GitHub for
// the artifact's zip without following the redirect, revokes the token
// whatever GitHub answered, and keeps only the redirect's https location,
// which the lender's next beat carries away once. The token never leaves the
// authority; the link is good for minutes and for one request.

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/database"
	"github.com/sengirunners/potluck/ghapp"
	"github.com/sengirunners/potluck/jobrule"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/store"
	"github.com/sengirunners/potluck/protocol"
	"github.com/sengirunners/potluck/runtarget/rt"
)

var databaseSourceMigrations = []store.Migration{
	{Kind: store.KindProject, Name: "runtarget/0015_database_source", Script: `CREATE TABLE run_database_source (
  name        TEXT NOT NULL,
  image       TEXT NOT NULL,
  repo        TEXT NOT NULL,
  run_id      INTEGER NOT NULL,
  artifact    TEXT NOT NULL,
  artifact_id INTEGER NOT NULL,
  size        INTEGER NOT NULL,
  zip_sha256  TEXT NOT NULL,
  expires     INTEGER NOT NULL,
  gone        INTEGER NOT NULL DEFAULT 0,
  PRIMARY KEY (name, image)
);`},
}

const (
	// sourceExpired is what a lender and sandbox database say of an
	// artifact GitHub no longer serves.
	sourceExpired = "source expired, waits for the next publish"
	// sourceResolveLimit bounds one resolve: a mint, one GitHub call, a
	// revoke.
	sourceResolveLimit = time.Minute
	// sourceLinkLife is how long GitHub's signed link is good for (lane M0
	// measured 10 minutes); a link that says less is believed.
	sourceLinkLife = 10 * time.Minute
	// sourceLinkKept is how long a resolved link waits for its lender's
	// next beat before it is dropped (the lender must start within 60 s).
	sourceLinkKept = time.Minute
	// sourceCool is how long a lender waits for another link of one image
	// after a resolve failed.
	sourceCool = 10 * time.Minute
	// sourceWantsMax bounds the wants one beat may ask for.
	sourceWantsMax = 2 * followRecipesMax
	// sourceMintBurst and sourceMintEvery bound the tokens one recipe makes
	// the authority mint, sets and resolves together: a burst (a download
	// that breaks often resumes with a fresh link each time), then one every
	// sourceMintEvery: at most 720 an hour, under the App's 5,000.
	sourceMintBurst = 30
	sourceMintEvery = 5 * time.Second
	// sourceMintAllBurst and sourceMintAllEvery bound the tokens all
	// recipes together make the authority mint (one answer carries up to
	// followRecipesMax): at most 3,660 an hour, under the App's 5,000
	// whatever each recipe's own budget allows.
	sourceMintAllBurst = 60
	sourceMintAllEvery = time.Second
)

// artifactNameRE bounds an artifact's name as a pool admin gives it.
var artifactNameRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,255}$`)

// zipDigestRE is the Artifacts API's digest of an artifact's zip.
var zipDigestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

// dbSource is one recipe image's source as the authority keeps it.
type dbSource struct {
	Repo       string
	RunID      int64
	Artifact   string
	ArtifactID int64
	Size       int64
	ZipSHA256  string // hex
	Expires    time.Time
	Gone       bool // GitHub said the artifact is gone: nothing is resolved for it
}

func (d dbSource) view() *computeapi.DatabaseSource {
	v := &computeapi.DatabaseSource{Kind: computeapi.DatabaseSourceGitHubArtifact, Repo: d.Repo, RunID: d.RunID, Artifact: d.Artifact,
		Size: d.Size, ExpiresAt: d.Expires.UTC().Format(time.RFC3339)}
	if d.gone(time.Now()) {
		v.State = sourceExpired
	}
	return v
}

// gone says whether nothing can be resolved for d at now.
func (d dbSource) gone(now time.Time) bool { return d.Gone || !now.Before(d.Expires) }

// artifactURL is one download link the authority hands a lender, once.
type artifactURL struct {
	Image     string    `json:"image"`
	URL       string    `json:"url"`
	ZipSHA256 string    `json:"zip_sha256"`
	Size      int64     `json:"size"`
	ExpiresAt time.Time `json:"expires_at"`
}

// sourceShape refuses a source a pool admin gave that is not one this
// authority reads: the kind, the repository (which must be the one the
// manifest's project names), the run and the artifact's name.
func sourceShape(src *computeapi.DatabaseSource, rec protocol.Database) error {
	if src.Kind != computeapi.DatabaseSourceGitHubArtifact {
		return api.Errorf(api.CodeBadRequest, "a database source is kind %s", computeapi.DatabaseSourceGitHubArtifact)
	}
	if !jobrule.ValidRepo(src.Repo) {
		return api.Errorf(api.CodeBadRequest, "a database source's repository must be owner/name")
	}
	if src.RunID <= 0 {
		return api.Errorf(api.CodeBadRequest, "a database source's run id must be positive")
	}
	if !artifactNameRE.MatchString(src.Artifact) {
		return api.Errorf(api.CodeBadRequest, "a database source's artifact name must be 1-256 letters, digits, '.', '_' or '-'")
	}
	m, err := database.Check(&rec)
	if err != nil {
		return err
	}
	if !strings.EqualFold(m.Project, src.Repo) {
		return api.Errorf(api.CodeBadRequest, "the source's repository %s is not the manifest's project %s", src.Repo, m.Project)
	}
	return nil
}

// sourceMints bounds token mints: per recipe, and for the authority as a
// whole.
type sourceMints struct {
	mu  sync.Mutex
	b   map[string]*mintBucket // project \x00 recipe
	all *mintBucket
}

type mintBucket struct {
	tokens float64
	at     time.Time
}

// take spends one mint of key's budget and of the authority's: false,
// spending neither, when either is spent.
func (m *sourceMints) take(key string, now time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.b == nil {
		m.b = map[string]*mintBucket{}
	}
	b := m.b[key]
	if b == nil {
		b = &mintBucket{tokens: sourceMintBurst, at: now}
		m.b[key] = b
	}
	if m.all == nil {
		m.all = &mintBucket{tokens: sourceMintAllBurst, at: now}
	}
	b.refill(now, sourceMintBurst, sourceMintEvery)
	m.all.refill(now, sourceMintAllBurst, sourceMintAllEvery)
	if b.tokens < 1 || m.all.tokens < 1 {
		return false
	}
	b.tokens--
	m.all.tokens--
	return true
}

func (b *mintBucket) refill(now time.Time, burst int, every time.Duration) {
	b.tokens = min(float64(burst), b.tokens+float64(now.Sub(b.at))/float64(every))
	b.at = now
}

// errMintsSpent is a recipe's token budget spent for now: nothing was asked
// of GitHub, so a lender's next beat may ask again.
var errMintsSpent = api.Errorf(api.CodeRateLimited, "a database source was read too often: try again in a minute")

// withRepoToken runs f with a token of the broker's App for repo, then
// revokes the token whatever f answered. A recipe's mints, and all
// recipes' together, are bounded.
func (s *Service) withRepoToken(ctx context.Context, project, recipe, repo string, f func(*ghapp.Client, ghapp.Token) error) error {
	if !s.srcMints.take(project+"\x00"+recipe, s.now()) {
		return errMintsSpent
	}
	mint := s.repoToken
	if mint == nil {
		mint = rt.RepoTokenFrom(s.d)
	}
	if mint == nil {
		return api.Errorf(api.CodeUnavailable, "this daemon runs no runner broker: a database source names a repository connected to the pool's broker")
	}
	cl, tok, err := mint(ctx, project, repo)
	if err != nil {
		return err
	}
	defer func() {
		rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		if err := cl.RevokeToken(rctx, tok); err != nil {
			s.logInfo("database source: a token was not revoked; it lapses within the hour", "repo", repo, "err", oneLine(err.Error()))
		}
	}()
	return f(cl, tok)
}

// readSource reads src's artifact from GitHub: its id, zip size and sha256
// and expiry. A missing or expired one is refused.
func (s *Service) readSource(ctx context.Context, project, recipe string, src *computeapi.DatabaseSource) (dbSource, error) {
	out := dbSource{Repo: src.Repo, RunID: src.RunID, Artifact: src.Artifact}
	err := s.withRepoToken(ctx, project, recipe, src.Repo, func(cl *ghapp.Client, tok ghapp.Token) error {
		a, err := cl.RunArtifact(ctx, tok, src.Repo, src.RunID, src.Artifact)
		if errors.Is(err, ghapp.ErrArtifactGone) {
			return api.Errorf(api.CodeBadRequest, "run %d of %s has no unexpired artifact %s", src.RunID, src.Repo, src.Artifact)
		}
		if err != nil {
			return api.Errorf(api.CodeUnavailable, "reading the artifact from GitHub: %s", oneLine(err.Error()))
		}
		if !zipDigestRE.MatchString(a.Digest) || a.Size <= 0 || a.ID <= 0 {
			return api.Errorf(api.CodeBadRequest, "GitHub names no sha256 digest and size for artifact %s: it cannot be checked, so it is not used", src.Artifact)
		}
		if !a.ExpiresAt.After(time.Now()) {
			return api.Errorf(api.CodeBadRequest, "artifact %s of run %d has expired", src.Artifact, src.RunID)
		}
		out.ArtifactID, out.Size, out.ZipSHA256, out.Expires = a.ID, a.Size, strings.TrimPrefix(a.Digest, "sha256:"), a.ExpiresAt.UTC()
		return nil
	})
	return out, err
}

// saveSource keeps src as image's source for recipe name (nil: image has
// none), and forgets every source of name whose image is neither current
// nor previous.
func (s *Service) saveSource(ctx context.Context, project, name, current string, src *dbSource) error {
	db, err := s.d.Store.Project(s.d.System().Scope, authz.Write, project)
	if err != nil {
		return err
	}
	if src == nil {
		_, err = db.ExecContext(ctx, `DELETE FROM run_database_source WHERE name=? AND image=?`, name, current)
	} else {
		_, err = db.ExecContext(ctx, `INSERT OR REPLACE INTO run_database_source (name, image, repo, run_id, artifact, artifact_id, size, zip_sha256, expires, gone)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 0)`, name, current, src.Repo, src.RunID, src.Artifact, src.ArtifactID, src.Size, src.ZipSHA256, src.Expires.Unix())
	}
	if err != nil {
		return err
	}
	prev := ""
	if p := s.previousRecipe(ctx, &protocol.Database{Project: project, Name: name, Image: current}); p != nil {
		prev = p.Image
	}
	_, err = db.ExecContext(ctx, `DELETE FROM run_database_source WHERE name=? AND image<>? AND image<>?`, name, current, prev)
	return err
}

// forgetSources drops every source of recipe name (its removal).
func (s *Service) forgetSources(ctx context.Context, project, name string) error {
	db, err := s.d.Store.Project(s.d.System().Scope, authz.Write, project)
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM run_database_source WHERE name=?`, name)
	return err
}

// sourceOf is image's source for recipe name, nil when it has none.
func (s *Service) sourceOf(ctx context.Context, project, name, image string) *dbSource {
	db, err := s.d.Store.Project(s.d.System().Scope, authz.Read, project)
	if err != nil {
		return nil
	}
	var d dbSource
	var exp int64
	err = db.QueryRowContext(ctx, `SELECT repo, run_id, artifact, artifact_id, size, zip_sha256, expires, gone FROM run_database_source WHERE name=? AND image=?`,
		name, image).Scan(&d.Repo, &d.RunID, &d.Artifact, &d.ArtifactID, &d.Size, &d.ZipSHA256, &exp, &d.Gone)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			s.logInfo("database source: unreadable", "project", project, "name", name, "err", err)
		}
		return nil
	}
	d.Expires = time.Unix(exp, 0).UTC()
	return &d
}

// sourceGone records that GitHub no longer serves image's artifact: nothing
// is resolved for it until a set names a new one.
func (s *Service) sourceGone(ctx context.Context, project, name, image string) {
	db, err := s.d.Store.Project(s.d.System().Scope, authz.Write, project)
	if err == nil {
		_, err = db.ExecContext(ctx, `UPDATE run_database_source SET gone=1 WHERE name=? AND image=?`, name, image)
	}
	if err != nil {
		s.logInfo("database source: gone not recorded", "project", project, "name", name, "err", err)
	}
}

// ---- resolving links for lenders ----

// srcResolves is the authority's links: those being resolved, those
// resolved and waiting for their lender's next beat, and the lenders that
// wait after a failed resolve. Keyed project, machine, image and artifact.
type srcResolves struct {
	mu       sync.Mutex
	inflight map[string]bool
	ready    map[string]readyLink
	cool     map[string]time.Time
	// checkHost stands in for checkPublicHost (tests: a loopback store).
	checkHost func(ctx context.Context, host string) error
}

type readyLink struct {
	link artifactURL
	at   time.Time
}

// sourceWanted is a recipe image a lender may ask a link for: the recipe's
// name and its source.
type sourceWanted struct {
	name string
	src  dbSource
}

// sourcedImages are the project's recipe images (current and previous)
// that have a source, by image.
func (s *Service) sourcedImages(ctx context.Context, project string, recipes []followRecipe) map[string]sourceWanted {
	out := map[string]sourceWanted{}
	for _, r := range recipes {
		for _, im := range []*followImage{&r.Current, r.Previous} {
			if im == nil {
				continue
			}
			if src := s.sourceOf(ctx, project, r.Name, im.Image); src != nil {
				out[im.Image] = sourceWanted{name: r.Name, src: *src}
			}
		}
	}
	return out
}

// linksFor answers machine's wants: each link resolved since its last beat
// (handed out once), and a resolve started for each want that has none in
// flight, is not cooling and whose source is not gone. It never waits on
// GitHub.
func (s *Service) linksFor(project, machine string, wants []computeapi.FollowedWant, sourced map[string]sourceWanted) []artifactURL {
	r := &s.srcRes
	now := time.Now()
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.ready == nil {
		r.inflight, r.ready, r.cool = map[string]bool{}, map[string]readyLink{}, map[string]time.Time{}
	}
	for k, l := range r.ready {
		if now.Sub(l.at) > sourceLinkKept {
			delete(r.ready, k)
		}
	}
	for k, t := range r.cool {
		if now.After(t) {
			delete(r.cool, k)
		}
	}
	var out []artifactURL
	seen := map[string]bool{}
	for i, w := range wants {
		if i == sourceWantsMax {
			break
		}
		sw, ok := sourced[w.Image]
		if !ok || seen[w.Image] || sw.src.gone(now) {
			continue
		}
		seen[w.Image] = true
		key := project + "\x00" + machine + "\x00" + w.Image + "\x00" + strconv.FormatInt(sw.src.ArtifactID, 10) // a new artifact is not cooling
		if l, ok := r.ready[key]; ok {
			delete(r.ready, key)
			out = append(out, l.link)
			continue
		}
		if r.inflight[key] || !r.cool[key].IsZero() {
			continue
		}
		r.inflight[key] = true
		go s.resolveLink(project, sw.name, w.Image, sw.src, key)
	}
	return out
}

// resolveLink resolves one link for key's lender.
func (s *Service) resolveLink(project, name, image string, src dbSource, key string) {
	ctx, cancel := context.WithTimeout(s.background(), sourceResolveLimit)
	defer cancel()
	link, err := s.artifactLink(ctx, project, name, src)
	link.Image = image
	r := &s.srcRes
	r.mu.Lock()
	delete(r.inflight, key)
	if err != nil && !errors.Is(err, errMintsSpent) {
		r.cool[key] = time.Now().Add(sourceCool)
	} else if err == nil {
		r.ready[key] = readyLink{link: link, at: time.Now()}
	}
	r.mu.Unlock()
	switch {
	case errors.Is(err, ghapp.ErrArtifactGone):
		s.sourceGone(ctx, project, name, image)
		s.logInfo("database source: the artifact is gone", "project", project, "name", name, "image", image)
	case err != nil:
		s.logInfo("database source: no link resolved", "project", project, "name", name, "image", image, "err", oneLine(errText(err)))
	}
}

// artifactLink mints, asks GitHub where src's zip is, revokes, and keeps the
// location if it is an https link to a public address.
func (s *Service) artifactLink(ctx context.Context, project, name string, src dbSource) (artifactURL, error) {
	var loc string
	err := s.withRepoToken(ctx, project, name, src.Repo, func(cl *ghapp.Client, tok ghapp.Token) error {
		var err error
		loc, err = cl.ArtifactZip(ctx, tok, src.Repo, src.ArtifactID)
		return err
	})
	if err != nil {
		return artifactURL{}, err
	}
	u, err := url.Parse(loc)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" {
		return artifactURL{}, errors.New("GitHub's redirect is not an https link: not used")
	}
	check := checkPublicHost
	if s.srcRes.checkHost != nil {
		check = s.srcRes.checkHost
	}
	if err := check(ctx, u.Hostname()); err != nil {
		return artifactURL{}, err
	}
	exp := time.Now().Add(sourceLinkLife)
	if se, err := time.Parse(time.RFC3339, u.Query().Get("se")); err == nil && se.Before(exp) {
		exp = se // the blob store's own expiry, when the link says it
	}
	return artifactURL{URL: loc, ZipSHA256: src.ZipSHA256, Size: src.Size, ExpiresAt: exp.UTC()}, nil
}

// checkPublicHost refuses a host that is, or resolves to, an address the
// fetch guard refuses (hostfetch.go).
func checkPublicHost(ctx context.Context, host string) error {
	refused := errors.New("GitHub's redirect names a loopback, private, link-local, shared or own address: not used")
	if ip := net.ParseIP(host); ip != nil {
		if blockedAddr(ip) {
			return refused
		}
		return nil
	}
	ips, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil {
		return errors.New("GitHub's redirect names a host that does not resolve: not used")
	}
	for _, ip := range ips {
		if blockedAddr(ip.IP) {
			return refused
		}
	}
	return nil
}

// background is the daemon's lifetime, for work a request starts and does
// not wait for.
func (s *Service) background() context.Context {
	if s.bg != nil {
		return s.bg
	}
	return context.Background()
}
