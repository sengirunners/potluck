package runtarget

// A lender fetches a followed image from its GitHub-artifact source
// (oncall-f27kz.22.13; the authority's side is dbsource.go). It holds no
// registry login and no GitHub token: its pool's authority hands it a
// download link (GitHub's signed blob URL, good for minutes) in the
// heartbeat's databases part, one link per request.
//
// One fetch at a time per machine, one per image however many bindings
// follow it. The zip goes to a temp file under $ZM_HOME/followed-images.
// Any break is resumed with a fresh link from the byte it reached (Range,
// If-Match on the first answer's ETag); a changed ETag, or a 200 to a ranged
// request, starts again from zero. A try that made no progress backs off
// (fetchBackoff); one that did resumes at once. The whole zip must match the
// size and sha256 GitHub named, image.tar's archive must name exactly the
// recipe's pin and nothing outside its repository, and once loaded the
// engine must list the pin itself (imagepins.Held); else what was loaded is
// removed. Docker's containerd image store only: elsewhere a loaded image's
// digest is not the pushed one. A followed image is held only under its own
// name (followName), never the archive's tags, and removed only by it.
//
// Disk: a fetch starts only with room for the zip and the image above the
// machine's floor (persist_min_free_gb), and while followed images stay
// under followed_max_gb (default 20, the smallest a following binding sets).
// Short of room for a current recipe's image, an unused previous one is
// removed first, when that is enough; else nothing is removed and the
// status says no room.
//
// The fetch guard (fetchClient): https only, no redirects, no proxy, no
// credentials, and the connection's address checked at dial, after DNS:
// never loopback, private, link-local, shared (CGNAT, the tailnet) or one
// of this machine's own.

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/runtarget/rt"
)

const (
	// fetchDir holds downloads in progress, under the zm home.
	fetchDir = "followed-images"
	// fetchStartWithin: a link not used within this of its arrival is
	// thrown away and another asked for.
	fetchStartWithin = time.Minute
	// fetchIdle ends a download that moved no byte for this long.
	fetchIdle = time.Minute
	// followedMaxGBKey is the binding key of the per-machine cap on followed
	// images, in GiB; followedMaxGBDefault when no following binding sets it.
	followedMaxGBKey     = "followed_max_gb"
	followedMaxGBDefault = 20
	// floorKey is the binding key of the machine's free-space floor, in GiB
	// (vmhost's persist_min_free_gb and its default).
	floorKey     = "persist_min_free_gb"
	floorDefault = 10
	// fetchNamesMax bounds index.json and manifest.json in an archive.
	fetchNamesMax = 1 << 20
	// containerdSnapshotter is Docker's driver-type with the containerd
	// image store, where a loaded image keeps its pushed digest.
	containerdSnapshotter = "io.containerd.snapshotter.v1"
)

const (
	followSourceExpired followWhy = sourceExpired
	followNoRoom        followWhy = "no room"
	followNoLink        followWhy = "the pool's authority gave no download link"
	followFetchFailed   followWhy = "the download failed"
	followBadZip        followWhy = "the download is not the artifact GitHub named"
	followNoImageTar    followWhy = "the artifact holds no image.tar"
	followWrongDigest   followWhy = "loaded image is not the recipe's digest"
	followTagTaken      followWhy = "image.tar would move a tag Docker already holds for another image"
	followNoContainerd  followWhy = "this Docker does not use the containerd image store: a loaded image would not keep its digest"
)

// fetchBackoff is the wait after each try that made no progress; past the
// last, the fetch ends and the follow tries again fetchBackoff's last later.
var fetchBackoff = []time.Duration{time.Minute, 2 * time.Minute, 5 * time.Minute, 10 * time.Minute}

// artifactFetch is the one fetch of image running on this machine, for
// project (whose authority hands it links).
type artifactFetch struct {
	image, project, cli string
	source              string
	links               chan gotLink
	cancel              context.CancelFunc
	mu                  sync.Mutex
	wanting             bool
	from                int64
}

type gotLink struct {
	artifactURL
	got time.Time
}

// fetchFail is why the last fetch of an image failed, and when the next may
// start.
type fetchFail struct {
	m      computeapi.FollowedMissing
	next   time.Time
	source string // the artifact it failed on: another one is tried at once
}

// fetchSeams are what tests change: the backoff, how long a fetch waits for
// a link, free space, and the guard's exceptions.
type fetchSeams struct {
	backoff  []time.Duration
	linkWait time.Duration
	free     func(path string) (uint64, bool)
	client   *http.Client
	failNext time.Duration // after a failed fetch, the next starts this much later
}

func (f *hostFollow) backoff() []time.Duration {
	if f.seams.backoff != nil {
		return f.seams.backoff
	}
	return fetchBackoff
}

// ---- the beat ----

// fetchWants are the links this machine's fetches for project wait for.
func (f *hostFollow) fetchWants(project string) []computeapi.FollowedWant {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []computeapi.FollowedWant
	for _, a := range f.fetches {
		a.mu.Lock()
		if a.project == project && a.wanting {
			out = append(out, computeapi.FollowedWant{Image: a.image, FromByte: a.from})
		}
		a.mu.Unlock()
	}
	return out
}

// takeLinks hands each link of project's answer to the fetch that wants it;
// the rest are dropped. Links are never written anywhere.
func (f *hostFollow) takeLinks(project string, links []artifactURL) {
	now := time.Now()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, l := range links {
		a := f.fetches[l.Image]
		if a == nil || a.project != project {
			continue
		}
		a.mu.Lock()
		wanting := a.wanting
		a.mu.Unlock()
		if !wanting {
			continue
		}
		select {
		case a.links <- gotLink{artifactURL: l, got: now}:
		default:
		}
	}
}

// ---- the pass ----

// artifactStep is the pass's step for im, a GitHub-artifact image that the
// projects need lend: started, running, waiting after a failure, or why it
// cannot start. A fetch's success lends im to need[0] (runFetch); the next
// pass sees it. present: the engine holds im now (not the follow's to
// remove, unless the follow fetched it into Docker).
func (s *Service) artifactStep(ctx context.Context, ts []computeapi.HostRunTarget, cli, im string, fi followImage, need []string, current, present bool) computeapi.FollowedMissing {
	f := s.follow()
	f.mu.Lock()
	a := f.fetches[im]
	fail, failed := f.fails[im]
	busy := len(f.fetches) > 0
	f.mu.Unlock()
	switch {
	case fi.Expired:
		if a != nil {
			a.cancel()
		}
		return computeapi.FollowedMissing{Image: im, Why: string(followSourceExpired)}
	case a != nil:
		return computeapi.FollowedMissing{Image: im, Why: string(followPulling)}
	case failed && fail.source == fi.Source && time.Now().Before(fail.next):
		return fail.m
	case busy:
		return computeapi.FollowedMissing{Image: im, Why: string(followPulling), Detail: "waits for another image's download"}
	}
	eng, err := s.engineOf(ctx, cli)
	if err != nil {
		return computeapi.FollowedMissing{Image: im, Why: string(followFetchFailed), Detail: oneLine(err.Error())}
	}
	if !eng.containerd {
		return computeapi.FollowedMissing{Image: im, Why: string(followNoContainerd)}
	}
	if m, ok := s.fetchRoom(ctx, ts, eng, im, fi.Size, f.size(im), current); !ok {
		return m
	}
	if !present { // before the load: after a crash the image is still known as the follow's
		f.setHeld(im, followHeld{CLI: cli, Pulled: true})
	}
	fctx, cancel := context.WithCancel(s.background())
	a = &artifactFetch{image: im, project: need[0], cli: cli, source: fi.Source, links: make(chan gotLink, 1), cancel: cancel}
	f.mu.Lock()
	if f.fetches == nil {
		f.fetches = map[string]*artifactFetch{}
	}
	f.fetches[im] = a
	delete(f.fails, im)
	f.mu.Unlock()
	f.setPulling(im, true)
	go s.runFetch(fctx, ts, eng, a, current)
	return computeapi.FollowedMissing{Image: im, Why: string(followPulling)}
}

// runFetch runs a and records how it ended.
func (s *Service) runFetch(ctx context.Context, ts []computeapi.HostRunTarget, eng engine, a *artifactFetch, current bool) {
	m, ok := s.fetchArtifact(ctx, ts, eng, a, current)
	f := s.follow()
	if ok {
		h := f.held(a.image)
		if h.CLI == "" {
			h.CLI = a.cli
		}
		if !slices.Contains(h.For, a.project) {
			h.For = append(h.For, a.project)
		}
		f.setHeld(a.image, h)
		s.logInfo("run targets: fetched a followed image from its artifact", "image", a.image)
	} else {
		s.logInfo("run targets: a followed image's artifact not fetched", "image", a.image, "why", m.Why, "detail", m.Detail)
	}
	f.mu.Lock()
	delete(f.fetches, a.image)
	if !ok {
		if f.fails == nil {
			f.fails = map[string]fetchFail{}
		}
		next := f.seams.failNext
		if next == 0 {
			b := f.backoff()
			next = b[len(b)-1]
		}
		f.fails[a.image] = fetchFail{m: m, next: time.Now().Add(next), source: a.source}
	}
	f.mu.Unlock()
	a.cancel()
	f.setPulling(a.image, false)
	s.kickFollow()
	if s.link != nil {
		s.link.KickBeat()
	}
}

// fetching says whether a fetch of im runs now.
func (f *hostFollow) fetching(im string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fetches[im] != nil
}

// ---- one fetch ----

// fetchArtifact downloads a's zip, checks it and loads image.tar.
func (s *Service) fetchArtifact(ctx context.Context, ts []computeapi.HostRunTarget, eng engine, a *artifactFetch, current bool) (computeapi.FollowedMissing, bool) {
	miss := func(w followWhy, detail string) (computeapi.FollowedMissing, bool) {
		return computeapi.FollowedMissing{Image: a.image, Why: string(w), Detail: detail}, false
	}
	dir := filepath.Join(s.d.Config.Home, fetchDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return miss(followFetchFailed, oneLine(err.Error()))
	}
	sum := sha256.Sum256([]byte(a.image))
	path := filepath.Join(dir, hex.EncodeToString(sum[:16])+".zip")
	file, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|os.O_TRUNC, 0o600)
	if err != nil {
		return miss(followFetchFailed, oneLine(err.Error()))
	}
	defer func() { _ = file.Close(); _ = os.Remove(path) }()

	f := s.follow()
	var have, size int64
	var etag, zipSum string
	tries := 0
	for size == 0 || have < size {
		l, ok := s.awaitLink(ctx, a, have)
		if !ok {
			if ctx.Err() != nil {
				return miss(followFetchFailed, "stopped")
			}
			return miss(followNoLink, "")
		}
		if time.Since(l.got) > fetchStartWithin {
			continue // too old to start: ask again
		}
		if l.Size <= 0 || len(l.ZipSHA256) != 64 {
			return miss(followFetchFailed, "the link names no size or sha256")
		}
		if l.Size != size || l.ZipSHA256 != zipSum { // the first link, or a new artifact: from zero
			size, zipSum, have, etag = l.Size, l.ZipSHA256, 0, ""
		}
		got, tag, err := s.download(ctx, l.artifactURL, file, have, etag, size)
		progress := got > have || (got > 0 && tag != etag)
		have, etag = got, tag
		switch {
		case err == nil && have == size:
		case progress:
			tries = 0
			continue
		default:
			if ctx.Err() != nil {
				return miss(followFetchFailed, "stopped")
			}
			b := f.backoff()
			if tries == len(b) {
				return miss(followFetchFailed, oneLine(errText(err)))
			}
			select {
			case <-ctx.Done():
				return miss(followFetchFailed, "stopped")
			case <-time.After(b[tries]):
			}
			tries++
		}
	}
	// The whole zip, as GitHub named it.
	if st, err := file.Stat(); err != nil || st.Size() != size {
		return miss(followBadZip, "its size is not the artifact's")
	}
	h := sha256.New()
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return miss(followFetchFailed, oneLine(err.Error()))
	}
	if _, err := io.Copy(h, file); err != nil {
		return miss(followFetchFailed, oneLine(err.Error()))
	}
	if hex.EncodeToString(h.Sum(nil)) != zipSum {
		return miss(followBadZip, "its sha256 is not the artifact's")
	}
	return s.loadZip(ctx, ts, eng, a, path, size, current)
}

// awaitLink asks the authority for a link to read a's zip from byte from,
// and waits for one (a beat carries it).
func (s *Service) awaitLink(ctx context.Context, a *artifactFetch, from int64) (gotLink, bool) {
	select { // one left over from before this ask is never used
	case <-a.links:
	default:
	}
	a.mu.Lock()
	a.wanting, a.from = true, from
	a.mu.Unlock()
	defer func() {
		a.mu.Lock()
		a.wanting = false
		a.mu.Unlock()
	}()
	wait := s.follow().seams.linkWait
	if wait == 0 {
		wait = 3 * time.Minute
	}
	deadline := time.NewTimer(wait)
	defer deadline.Stop()
	kick := time.NewTicker(3 * time.Second)
	defer kick.Stop()
	for {
		if s.link != nil {
			s.link.KickBeat()
		}
		select {
		case l := <-a.links:
			return l, true
		case <-ctx.Done():
			return gotLink{}, false
		case <-deadline.C:
			return gotLink{}, false
		case <-kick.C:
		}
	}
}

// errRestart is a download that must start again from zero.
var errRestart = errors.New("the artifact changed under the download: it starts again")

// download reads l into file from byte have (with the first answer's etag)
// and answers how far file now holds and the etag it holds it under. A
// response must start before the link expires; one that stops moving ends.
func (s *Service) download(ctx context.Context, l artifactURL, file *os.File, have int64, etag string, size int64) (int64, string, error) {
	u, err := url.Parse(l.URL)
	if err != nil || u.Scheme != "https" || u.User != nil || u.Host == "" {
		return have, etag, errors.New("the download link is not an https link")
	}
	if have > 0 && etag == "" { // nothing to resume against
		have = 0
	}
	if have == 0 {
		if err := file.Truncate(0); err != nil {
			return 0, "", err
		}
	}
	dctx, cancel := context.WithCancel(ctx)
	defer cancel()
	req, err := http.NewRequestWithContext(dctx, http.MethodGet, l.URL, nil)
	if err != nil {
		return have, etag, errors.New("the download link is not a link")
	}
	if have > 0 {
		req.Header.Set("Range", "bytes="+strconv.FormatInt(have, 10)+"-")
		req.Header.Set("If-Match", etag)
	}
	late := time.AfterFunc(time.Until(l.ExpiresAt), cancel) // no answer before the link expires
	resp, err := s.fetchClient().Do(req)
	started := late.Stop()
	if err != nil {
		return have, etag, dlErr(err)
	}
	defer resp.Body.Close()
	if !started {
		return have, etag, errors.New("the link expired before the download started")
	}
	switch resp.StatusCode {
	case http.StatusOK: // the whole zip: a first read, or a ranged one answered whole
		have, etag = 0, resp.Header.Get("ETag")
		if err := file.Truncate(0); err != nil {
			return 0, "", err
		}
	case http.StatusPartialContent:
		var start int64
		if _, err := fmt.Sscanf(resp.Header.Get("Content-Range"), "bytes %d-", &start); err != nil || start != have ||
			(resp.Header.Get("ETag") != "" && resp.Header.Get("ETag") != etag) {
			_ = file.Truncate(0)
			return 0, "", errRestart
		}
	case http.StatusPreconditionFailed:
		_ = file.Truncate(0)
		return 0, "", errRestart
	default:
		return have, etag, fmt.Errorf("the download link answered %d", resp.StatusCode)
	}
	if _, err := file.Seek(have, io.SeekStart); err != nil {
		return have, etag, err
	}
	idle := time.AfterFunc(fetchIdle, cancel)
	defer idle.Stop()
	n, err := io.Copy(file, &idleReader{r: io.LimitReader(resp.Body, size-have+1), t: idle})
	have += n
	if have > size {
		_ = file.Truncate(0)
		return 0, "", errors.New("the download is larger than the artifact")
	}
	if err != nil {
		return have, etag, dlErr(err)
	}
	if have < size {
		return have, etag, errors.New("the download ended early")
	}
	return have, etag, nil
}

// dlErr is a download's error without its link: url.Error names the URL,
// whose query is the signature.
func dlErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		err = ue.Err
	}
	return errors.New("the download broke: " + oneLine(err.Error()))
}

// idleReader resets t on every read that moved bytes.
type idleReader struct {
	r io.Reader
	t *time.Timer
}

func (r *idleReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.t.Reset(fetchIdle)
	}
	return n, err
}

// ---- load ----

// loadZip loads image.tar out of the checked zip at path, when its archive
// names exactly a's pin and there is room for it; what does not end held
// at the pin is removed.
func (s *Service) loadZip(ctx context.Context, ts []computeapi.HostRunTarget, eng engine, a *artifactFetch, path string, zipSize int64, current bool) (computeapi.FollowedMissing, bool) {
	miss := func(w followWhy, detail string) (computeapi.FollowedMissing, bool) {
		return computeapi.FollowedMissing{Image: a.image, Why: string(w), Detail: detail}, false
	}
	zr, err := zip.OpenReader(path)
	if err != nil {
		return miss(followBadZip, "not a zip")
	}
	defer zr.Close()
	var entry *zip.File
	for _, e := range zr.File {
		if e.Name == "image.tar" {
			if entry != nil {
				return miss(followNoImageTar, "it holds two")
			}
			entry = e
		}
	}
	if entry == nil {
		return miss(followNoImageTar, "")
	}
	f := s.follow()
	imageSize := int64(entry.UncompressedSize64)
	if entry.UncompressedSize64 > uint64(s.followedCap(ts)) {
		return miss(followOverBudget, fmt.Sprintf("image.tar is %s, over the followed-image cap", gb(imageSize)))
	}
	f.setSize(a.image, imageSize)
	// The room for the image, the zip still on disk beside it.
	if m, ok := s.fetchRoom(ctx, ts, eng, a.image, zipSize, imageSize, current); !ok {
		return m, false
	}
	names, err := archiveNames(entry)
	if err != nil {
		return miss(followWrongDigest, oneLine(err.Error()))
	}
	refs, err := names.check(a.image)
	if err != nil {
		return miss(followWrongDigest, oneLine(err.Error()))
	}
	// docker load puts every tag the archive names on the loaded image, and
	// on the containerd store an image whose last name moves away is gone,
	// pin and all. So a followed image is held only under its own name
	// (followName), unique to its digest: right after the load the image is
	// tagged with it and the archive's tags are removed (by name, never the
	// image), so no later load moves a name a followed image needs. A tag of
	// the archive's that Docker holds on another image is the owner's, and
	// the load is refused; one left on a followed image (a load cut short
	// before its tags were removed) is removed first.
	own := followName(a.image)
	var fresh []string // names Docker does not hold now: the load's to remove
	for _, r := range refs {
		id, ok := s.ociID(ctx, a.cli, r)
		if !ok {
			fresh = append(fresh, r)
			continue
		}
		at := rt.ImageName(a.image) + "@" + id
		switch {
		case at == a.image: // already on this image: nothing moves, and it stays
		case f.held(at).Pulled && removeImage(ctx, a.cli, r) == nil:
			fresh = append(fresh, r)
		default:
			_ = os.Remove(path)
			return miss(followTagTaken, r)
		}
	}
	ownFresh := !s.ociHas(ctx, a.cli, own)
	rc, err := entry.Open()
	if err != nil {
		return miss(followBadZip, oneLine(err.Error()))
	}
	cmd := exec.CommandContext(ctx, a.cli, "load")
	in := &exactReader{r: rc, n: imageSize}
	cmd.Stdin = in
	out, lerr := cmd.CombinedOutput()
	_ = rc.Close()
	_ = zr.Close()
	_ = os.Remove(path)
	var terr error // naming it the follow's own, after the load
	if lerr == nil && in.err == nil && s.ociHolds(ctx, a.cli, a.image) {
		// Its own name first, so removing the archive's tags never leaves
		// it without one.
		if terr = tagImage(ctx, a.cli, a.image, own); terr == nil {
			for _, r := range fresh {
				if terr = removeImage(ctx, a.cli, r); terr != nil {
					break
				}
			}
			if terr == nil && s.ociHolds(ctx, a.cli, a.image) {
				return computeapi.FollowedMissing{}, true
			}
		}
	}
	if ownFresh {
		fresh = append(fresh, own)
	}
	for _, r := range fresh {
		if s.ociHas(ctx, a.cli, r) {
			_ = removeImage(ctx, a.cli, r)
		}
	}
	if in.err != nil {
		return miss(followBadZip, in.err.Error())
	}
	if lerr != nil {
		return miss(followFetchFailed, oneLine(cmdErr(lerr, out).Error()))
	}
	if terr != nil {
		return miss(followFetchFailed, oneLine(terr.Error()))
	}
	return miss(followWrongDigest, "")
}

// exactReader reads r's first n bytes, then refuses unless r ends there:
// image.tar's header names its size, and the load never takes a byte past
// it, nor an archive whose header understated it.
type exactReader struct {
	r   io.Reader
	n   int64
	err error
}

var errOverlong = errors.New("image.tar is longer than its header says")

func (e *exactReader) Read(p []byte) (int, error) {
	if e.err != nil {
		return 0, e.err
	}
	if e.n <= 0 {
		var one [1]byte
		if k, err := e.r.Read(one[:]); k > 0 || (err != nil && err != io.EOF) {
			e.err = errOverlong
			return 0, e.err
		}
		return 0, io.EOF
	}
	if int64(len(p)) > e.n {
		p = p[:e.n]
	}
	k, err := e.r.Read(p)
	e.n -= int64(k)
	if err == io.EOF && e.n > 0 {
		e.err = io.ErrUnexpectedEOF
		return k, e.err
	}
	if err != nil && err != io.EOF {
		e.err = err
	}
	return k, err
}

// archiveNames are what docker load would name: image.tar's index.json and
// manifest.json, read in one pass over the archive.
type archiveNamesT struct {
	index *struct {
		Manifests []ociDescriptor `json:"manifests"`
	}
	manifest []struct {
		RepoTags []string `json:"RepoTags"`
	}
	hasMan bool
}

type ociDescriptor struct {
	Digest      string            `json:"digest"`
	Annotations map[string]string `json:"annotations"`
}

func archiveNames(e *zip.File) (archiveNamesT, error) {
	var out archiveNamesT
	rc, err := e.Open()
	if err != nil {
		return out, err
	}
	defer rc.Close()
	tr := tar.NewReader(rc)
	for {
		h, err := tr.Next()
		if err == io.EOF {
			return out, nil
		}
		if err != nil {
			return out, errors.New("image.tar is not a tar archive")
		}
		if h.Typeflag != tar.TypeReg || (h.Name != "index.json" && h.Name != "manifest.json") {
			continue
		}
		if h.Size > fetchNamesMax {
			return out, errors.New("image.tar's " + h.Name + " is too large")
		}
		b, err := io.ReadAll(io.LimitReader(tr, fetchNamesMax))
		if err != nil {
			return out, err
		}
		if h.Name == "index.json" {
			if json.Unmarshal(b, &out.index) != nil {
				return out, errors.New("image.tar's index.json is not JSON")
			}
		} else {
			out.hasMan = true
			if json.Unmarshal(b, &out.manifest) != nil {
				return out, errors.New("image.tar's manifest.json is not a Docker manifest")
			}
		}
	}
}

// check answers the refs the archive would make, when its index names
// exactly pin's digest under pin's repository and its Docker manifest names
// nothing outside that repository.
func (n archiveNamesT) check(pin string) ([]string, error) {
	repo := rt.ImageName(pin)
	_, digest, _ := strings.Cut(pin, "@")
	ours := func(ref string) bool {
		return strings.HasPrefix(ref, repo+":") && !strings.ContainsAny(ref[len(repo)+1:], "/@")
	}
	if n.index == nil || len(n.index.Manifests) != 1 || n.index.Manifests[0].Digest != digest {
		return nil, errors.New("the archive's index does not name exactly " + pin)
	}
	name := n.index.Manifests[0].Annotations["io.containerd.image.name"]
	if !ours(name) {
		return nil, errors.New("the archive's index names an image outside " + repo)
	}
	if strings.HasPrefix(name, repo+":"+followTagPrefix) {
		return nil, errors.New("the archive's index names a tag the follow keeps for itself")
	}
	refs := []string{name}
	if n.hasMan {
		if len(n.manifest) > 1 {
			return nil, errors.New("the archive's Docker manifest names more than one image")
		}
		for _, m := range n.manifest {
			for _, t := range m.RepoTags {
				if !ours(t) {
					return nil, errors.New("the archive's Docker manifest names an image outside " + repo)
				}
				if strings.HasPrefix(t, repo+":"+followTagPrefix) {
					return nil, errors.New("the archive's Docker manifest names a tag the follow keeps for itself")
				}
				if !slices.Contains(refs, t) {
					refs = append(refs, t)
				}
			}
		}
	}
	return refs, nil
}

// ociHas says whether cli's engine has ref at all (a tag or a pin).
func (s *Service) ociHas(ctx context.Context, cli, ref string) bool {
	ctx, cancel := context.WithTimeout(ctx, followHeldLimit)
	defer cancel()
	return exec.CommandContext(ctx, cli, "image", "inspect", "--format", "{{.Id}}", "--", ref).Run() == nil
}

// followTagPrefix begins the name a followed image is held under.
const followTagPrefix = "potluck-follow-"

// followName is the name the follow holds pin's image under: its repository
// and a tag no archive may name, unique to its digest.
func followName(pin string) string {
	_, digest, _ := strings.Cut(pin, "@")
	hex := strings.TrimPrefix(digest, "sha256:")
	return rt.ImageName(pin) + ":" + followTagPrefix + hex[:min(12, len(hex))]
}

// tagImage gives src the name dst in cli's engine.
func tagImage(ctx context.Context, cli, src, dst string) error {
	ctx, cancel := context.WithTimeout(ctx, followRmLimit)
	defer cancel()
	out, err := exec.CommandContext(ctx, cli, "tag", src, dst).CombinedOutput()
	if err != nil {
		return cmdErr(err, out)
	}
	return nil
}

// ociID is the digest ref names in cli's engine (false: it holds no ref).
// With the containerd image store an image's Id is its index digest, so a
// tag's Id says which pin it is on.
func (s *Service) ociID(ctx context.Context, cli, ref string) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, followHeldLimit)
	defer cancel()
	out, err := exec.CommandContext(ctx, cli, "image", "inspect", "--format", "{{.Id}}", "--", ref).Output()
	if err != nil {
		return "", false
	}
	return strings.TrimSpace(string(out)), true
}

// ---- the engine and the disk ----

// engine is what a fetch needs of the OCI engine.
type engine struct {
	containerd bool
	root       string // Docker's root dir ("" unknown)
}

// engineOf asks cli's engine whether it stores images in containerd, and
// where.
func (s *Service) engineOf(ctx context.Context, cli string) (engine, error) {
	ctx, cancel := context.WithTimeout(ctx, followHeldLimit)
	defer cancel()
	out, err := exec.CommandContext(ctx, cli, "info", "--format", `{"driver_status":{{json .DriverStatus}},"root":{{json .DockerRootDir}}}`).Output()
	if err != nil {
		return engine{}, fmt.Errorf("%s info: %v", cli, err)
	}
	var v struct {
		DriverStatus [][]string `json:"driver_status"`
		Root         string     `json:"root"`
	}
	if json.Unmarshal(bytes.TrimSpace(out), &v) != nil {
		return engine{}, fmt.Errorf("%s info answered no driver status", cli)
	}
	e := engine{root: v.Root}
	for _, kv := range v.DriverStatus {
		if len(kv) == 2 && kv[0] == "driver-type" && kv[1] == containerdSnapshotter {
			e.containerd = true
		}
	}
	return e, nil
}

// followedCap is the machine's cap on followed images, in bytes: the
// smallest followed_max_gb its following bindings set.
func (s *Service) followedCap(ts []computeapi.HostRunTarget) int64 {
	return gib(s.followerKey(ts, followedMaxGBKey, followedMaxGBDefault, true))
}

// followFloor is the free space the machine keeps, in bytes: the largest
// persist_min_free_gb its following bindings set.
func (s *Service) followFloor(ts []computeapi.HostRunTarget) int64 {
	return gib(s.followerKey(ts, floorKey, floorDefault, false))
}

func (s *Service) followerKey(ts []computeapi.HostRunTarget, key string, def int, smallest bool) int {
	v, set := def, false
	for _, t := range ts {
		b := t.RunTarget
		if b.Kind != computeapi.RunTargetKindBox || b.Host != "" || b.Config["vm"] != "oci" {
			continue
		}
		n, err := strconv.Atoi(b.Config[key])
		if err != nil || n < 0 {
			continue
		}
		if !set || (smallest && n < v) || (!smallest && n > v) {
			v, set = n, true
		}
	}
	return v
}

func gib(n int) int64 { return int64(n) << 30 }

func gb(n int64) string { return fmt.Sprintf("%.1f GB", float64(n)/(1<<30)) }

// fetchRoom says whether im (zip bytes, image bytes when known) fits under
// the cap and above the floor; short, and im a current recipe image, an
// unused previous one is removed first when that is enough.
func (s *Service) fetchRoom(ctx context.Context, ts []computeapi.HostRunTarget, eng engine, im string, zipBytes, imageBytes int64, current bool) (computeapi.FollowedMissing, bool) {
	f := s.follow()
	limit := s.followedCap(ts)
	fits := func() (computeapi.FollowedMissing, bool) {
		if used := f.followedBytes(im); used+imageBytes > limit {
			return computeapi.FollowedMissing{Image: im, Why: string(followOverBudget),
				Detail: fmt.Sprintf("followed images hold %s of the %s cap (%s)", gb(used), gb(limit), followedMaxGBKey)}, false
		}
		if short := s.shortOfRoom(ts, eng, zipBytes, imageBytes); short > 0 {
			return computeapi.FollowedMissing{Image: im, Why: string(followNoRoom),
				Detail: fmt.Sprintf("needs %s more free above the floor", gb(short))}, false
		}
		return computeapi.FollowedMissing{}, true
	}
	m, ok := fits()
	if ok || !current {
		return m, ok
	}
	if !s.dropPreviousForRoom(ctx, ts, func(freed int64) bool {
		used := f.followedBytes(im) - freed
		return used+imageBytes <= limit && s.shortOfRoom(ts, eng, zipBytes, imageBytes) <= freed
	}) {
		return m, false
	}
	return fits()
}

// shortOfRoom is how many bytes the zip and the image lack above the
// floor, on the zip's disk and the engine's (one disk when they share it).
func (s *Service) shortOfRoom(ts []computeapi.HostRunTarget, eng engine, zipBytes, imageBytes int64) int64 {
	floor := s.followFloor(ts)
	zipDir := filepath.Join(s.d.Config.Home, fetchDir)
	if _, err := os.Stat(zipDir); err != nil {
		zipDir = s.d.Config.Home
	}
	var short int64
	need := func(path string, bytes int64) {
		free, ok := s.freeBytes(path)
		if ok {
			short = max(short, bytes+floor-int64(free))
		}
	}
	roots := []string{}
	if eng.root != "" {
		roots = append(roots, eng.root)
	}
	if _, err := os.Stat("/var/lib/containerd"); err == nil {
		roots = append(roots, "/var/lib/containerd")
	}
	zipShared := false
	for _, r := range roots {
		if sameDisk(r, zipDir) {
			zipShared = true
			need(r, zipBytes+imageBytes)
		} else {
			need(r, imageBytes)
		}
	}
	if !zipShared {
		need(zipDir, zipBytes)
	}
	return short
}

func (s *Service) freeBytes(path string) (uint64, bool) {
	if fn := s.follow().seams.free; fn != nil {
		return fn(path)
	}
	var st syscall.Statfs_t
	if syscall.Statfs(path, &st) != nil {
		return 0, false
	}
	return st.Bavail * uint64(st.Bsize), true
}

// sameDisk says whether a and b are on one file system.
func sameDisk(a, b string) bool {
	sa, err1 := os.Stat(a)
	sb, err2 := os.Stat(b)
	if err1 != nil || err2 != nil {
		return false
	}
	da, ok1 := sa.Sys().(*syscall.Stat_t)
	db, ok2 := sb.Sys().(*syscall.Stat_t)
	return ok1 && ok2 && da.Dev == db.Dev
}

// dropPreviousForRoom removes the first followed image that only a recipe's
// previous names, that the follow fetched, no owner's binding names and no
// handle uses, when enough(its size) says that is enough.
func (s *Service) dropPreviousForRoom(ctx context.Context, ts []computeapi.HostRunTarget, enough func(freed int64) bool) bool {
	f := s.follow()
	f.mu.Lock()
	current, previous := map[string]bool{}, map[string]bool{}
	for _, fp := range f.st.Projects {
		for _, r := range fp.Recipes {
			current[r.Current.Image] = true
			if r.Previous != nil {
				previous[r.Previous.Image] = true
			}
		}
	}
	type cand struct {
		im   string
		cli  string
		size int64
	}
	var cands []cand
	for im, h := range f.st.Held {
		if previous[im] && !current[im] && h.Pulled && f.st.Sizes[im] > 0 {
			cands = append(cands, cand{im, h.CLI, f.st.Sizes[im]})
		}
	}
	f.mu.Unlock()
	slices.SortFunc(cands, func(a, b cand) int { return strings.Compare(a.im, b.im) })
	if len(cands) == 0 {
		return false
	}
	owners, live, ok := s.followInUse(ctx, ts)
	if !ok {
		return false
	}
	for _, c := range cands {
		if owners[c.im] || live[c.im] || !enough(c.size) {
			continue
		}
		if err := s.removeFollowed(ctx, c.cli, c.im); err != nil {
			continue
		}
		f.release(c.im)
		s.followVanished(c.im)
		s.logInfo("run targets: removed a previous followed image to make room for the current one", "image", c.im)
		return true
	}
	return false
}

// followedBytes is what the follow's own images other than except hold.
func (f *hostFollow) followedBytes(except string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	var n int64
	for im, h := range f.st.Held {
		if im != except && h.Pulled {
			n += f.st.Sizes[im]
		}
	}
	return n
}

// size is im's image size as a load learned it (0: not known).
func (f *hostFollow) size(im string) int64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.st.Sizes[im]
}

func (f *hostFollow) setSize(im string, n int64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.st.Sizes == nil {
		f.st.Sizes = map[string]int64{}
	}
	f.st.Sizes[im] = n
	f.save()
}

// ---- the fetch guard ----

// fetchClient is the guarded client of the download path.
func (s *Service) fetchClient() *http.Client {
	if c := s.follow().seams.client; c != nil {
		return c
	}
	return guardedClient(nil, nil)
}

// guardedClient is the download path's client: https only, no redirect, no
// proxy, the dialled address checked after DNS. allow (tests) lets an
// address the guard refuses through; roots (tests) are the TLS roots.
func guardedClient(allow func(net.IP) bool, tlsc *tls.Config) *http.Client {
	d := &net.Dialer{Timeout: 30 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return errFetchBlocked
		}
		ip := net.ParseIP(host)
		if ip == nil || (blockedAddr(ip) || ownAddr(ip)) && (allow == nil || !allow(ip)) {
			return errFetchBlocked
		}
		return nil
	}}
	tr := &http.Transport{Proxy: nil, DialContext: d.DialContext, TLSClientConfig: tlsc, ForceAttemptHTTP2: true,
		TLSHandshakeTimeout: 30 * time.Second, IdleConnTimeout: 30 * time.Second, MaxIdleConns: 2}
	return &http.Client{Transport: tr, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

var errFetchBlocked = errors.New("the download link's address is loopback, private, link-local, shared or this machine's own: refused")

// sharedNets are address ranges no download link may reach beyond what
// net.IP's own tests name: shared address space (CGNAT, the tailnet), this
// network. NAT64, IPv4-compatible, IPv4-translated and 6to4 addresses are
// checked through their embedded IPv4; site-local fec0::/10 is refused.
var sharedNets = func() []*net.IPNet {
	var out []*net.IPNet
	for _, c := range []string{"100.64.0.0/10", "0.0.0.0/8", "192.0.0.0/24", "198.18.0.0/15", "240.0.0.0/4"} {
		_, n, _ := net.ParseCIDR(c)
		out = append(out, n)
	}
	return out
}()

// blockedAddr says whether ip is an address a download link must never
// reach.
func blockedAddr(ip net.IP) bool {
	if v4 := ip.To4(); v4 != nil {
		ip = v4
	} else if len(ip) == net.IPv6len {
		zero := make([]byte, 12)
		switch {
		case bytes.Equal(ip[:12], []byte{0, 0x64, 0xff, 0x9b, 0, 0, 0, 0, 0, 0, 0, 0}): // NAT64
			return blockedAddr(net.IP(ip[12:16]))
		case bytes.Equal(ip[:12], zero): // IPv4-compatible ::a.b.c.d
			return blockedAddr(net.IP(ip[12:16]))
		case bytes.Equal(ip[:8], zero[:8]) && ip[8] == 0xff && ip[9] == 0xff && ip[10] == 0 && ip[11] == 0: // IPv4-translated ::ffff:0:a.b.c.d
			return blockedAddr(net.IP(ip[12:16]))
		case ip[0] == 0x20 && ip[1] == 0x02: // 6to4 2002:a.b.c.d::/48
			return blockedAddr(net.IP(ip[2:6]))
		case ip[0] == 0xfe && ip[1]&0xc0 == 0xc0: // site-local fec0::/10
			return true
		}
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() ||
		ip.IsMulticast() || ip.IsUnspecified() || ip.Equal(net.IPv4bcast) {
		return true
	}
	for _, n := range sharedNets {
		if n.Contains(ip) {
			return true
		}
	}
	return false
}

// ownAddr says whether ip is one of this machine's addresses.
func ownAddr(ip net.IP) bool {
	addrs, err := net.InterfaceAddrs()
	if err != nil {
		return true // unknown: refused
	}
	for _, a := range addrs {
		if n, ok := a.(*net.IPNet); ok && n.IP.Equal(ip) {
			return true
		}
	}
	return false
}
