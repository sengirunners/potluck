package runners

// Placement (SPEC 20 "GitHub runner broker", Placement): a job goes to any
// box binding of the pool project that serves GitHub runners, fits the size
// and OS its labels ask for and is on a trusted host, in the pool's order
// (package placement); the next is tried when one refuses.

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/imagepins"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/placement"
	"github.com/sengirunners/potluck/protocol"
	"github.com/sengirunners/potluck/runtarget/rt"
)

// placeMax is how many boxes one try asks: each refusal costs a runner
// minted and deleted (two GitHub calls).
const placeMax = 3

var (
	osLabels   = []string{"linux", "macos", "windows"}
	archLabels = []string{"x64", "arm64", "arm"}
)

// want is what a job's labels ask of a box: size, OS and named image.
type want struct{ size, os, image string }

// labels reads a job's labels. ours: it names the pool's label (plain or
// <label>:<size>) or a label of runners.labels; then w is the box it wants,
// or why says why the pool cannot serve it. self-hosted and GitHub's OS and
// arch labels may come with it, along with a published named-image label
// such as xcode. A job naming no size gets default_size, else any size
// (the smallest box that fits); one naming no OS gets linux.
func (s *Service) labels(labels []string) (w want, ours bool, why string) {
	c := s.conf()
	return parseLabels(labels, labelRule{pool: c.Label, defaultSize: c.Pool.DefaultSize, mapped: c.Labels})
}

// labelRule is what of the pool's setup reads a job's labels.
type labelRule struct {
	pool, defaultSize string
	mapped            map[string]config.RunnersLabel
}

// reserved: a mapped label never takes one of these; they keep their own
// meaning (the pool's label, GitHub's labels, a published named image).
func (r labelRule) reserved(ll string) bool {
	label := strings.ToLower(r.pool)
	return label != "" && (ll == label || strings.HasPrefix(ll, label+":")) ||
		ll == "self-hosted" || slices.Contains(osLabels, ll) || slices.Contains(archLabels, ll) || imagepins.NamedImage(ll)
}

// mappedFor is every runners.labels entry whose label is ll without regard
// to case (two keys can fold together), sorted by key.
func (r labelRule) mappedFor(ll string) (keys []string, out []config.RunnersLabel) {
	for k := range r.mapped {
		if strings.ToLower(k) == ll {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, r.mapped[k])
	}
	return keys, out
}

// mappedProblem is why a runners.labels entry cannot be served, or "".
func mappedProblem(m config.RunnersLabel) string {
	switch {
	case !sizeRe.MatchString(strings.ToLower(m.Size)):
		return fmt.Sprintf("size %q is not a size name", m.Size)
	case m.OS != "" && !slices.Contains(osLabels, strings.ToLower(m.OS)):
		return fmt.Sprintf("os %q is not one of %s", m.OS, strings.Join(osLabels, ", "))
	case m.Image != "" && !imagepins.NamedImage(strings.ToLower(m.Image)):
		return fmt.Sprintf("image %q is not a published named image", m.Image)
	}
	return ""
}

// namesOS reports whether labels name an OS themselves: an OS label, or a
// mapped label whose entry has one.
func (r labelRule) namesOS(labels []string) bool {
	for _, l := range labels {
		ll := strings.ToLower(l)
		if slices.Contains(osLabels, ll) {
			return true
		}
		if r.reserved(ll) {
			continue
		}
		if _, ms := r.mappedFor(ll); slices.ContainsFunc(ms, func(m config.RunnersLabel) bool { return m.OS != "" }) {
			return true
		}
	}
	return false
}

// labelMapNotices are what the pool's owner should know about
// runners.labels, in plain words: keys the broker never reads as mapped
// (they keep their own meaning, or no runs-on label can match them) and
// entries it cannot serve (a job naming one is refused), including keys
// that differ only in case and disagree.
func labelMapNotices(c config.Runners) []string {
	pool := c.Label
	if pool == "" {
		pool = c.Pool.Project
	}
	r := labelRule{pool: pool}
	var out []string
	for k, m := range c.Labels {
		switch {
		case k == "" || strings.TrimSpace(k) != k:
			out = append(out, fmt.Sprintf("runners.labels %q in config.json does nothing: a runs-on label is never empty and has no spaces at its ends; fix the key", k))
		case r.reserved(strings.ToLower(k)):
			out = append(out, fmt.Sprintf("runners.labels %q in config.json does nothing: it is the pool's own label or one of GitHub's, which keep their meaning; delete it or rename it", k))
		default:
			if p := mappedProblem(m); p != "" {
				out = append(out, fmt.Sprintf("runners.labels %q in config.json cannot be served (%s): a job naming it is refused; fix the entry", k, p))
			}
		}
	}
	// Keys that fold together: only those noticed nowhere above, compared as
	// parseLabels reads them (lowercased).
	folded := map[string][]string{}
	for k, m := range c.Labels {
		if k != "" && strings.TrimSpace(k) == k && !r.reserved(strings.ToLower(k)) && mappedProblem(m) == "" {
			folded[strings.ToLower(k)] = append(folded[strings.ToLower(k)], k)
		}
	}
	lower := func(m config.RunnersLabel) config.RunnersLabel {
		return config.RunnersLabel{Size: strings.ToLower(m.Size), OS: strings.ToLower(m.OS), Image: strings.ToLower(m.Image)}
	}
	for _, keys := range folded {
		slices.Sort(keys)
		for _, k := range keys[1:] {
			if lower(c.Labels[k]) != lower(c.Labels[keys[0]]) {
				out = append(out, fmt.Sprintf("runners.labels %q in config.json cannot be served: labels match without regard to case, and %q and %q ask for different boxes; keep one", keys[0], keys[0], k))
				break
			}
		}
	}
	slices.Sort(out)
	return out
}

func parseLabels(labels []string, r labelRule) (w want, ours bool, why string) {
	label := strings.ToLower(r.pool)
	if label == "" && len(r.mapped) == 0 {
		return want{}, false, ""
	}
	var other, clash, bad []string
	// from is which label set each of w's fields, and whether it was mapped:
	// a mapped label that disagrees with another label is a clash.
	type source struct {
		label  string
		mapped bool
	}
	from := map[string]source{}
	set := func(field string, dst *string, v string, src source) {
		switch {
		case v == "":
		case *dst == "":
			*dst, from[field] = v, src
		case *dst != v && (src.mapped || from[field].mapped):
			clash = append(clash, fmt.Sprintf("%s asks %s %s, %s asks %s %s", from[field].label, field, *dst, src.label, field, v))
		case *dst != v:
			other = append(other, src.label)
		}
	}
	for _, l := range labels {
		ll := strings.ToLower(l)
		switch {
		case label != "" && ll == label:
			ours = true
		case label != "" && strings.HasPrefix(ll, label+":"):
			ours = true
			set("size", &w.size, ll[len(label)+1:], source{label: l})
		case imagepins.NamedImage(ll):
			set("image", &w.image, ll, source{label: l})
		case ll == "self-hosted", slices.Contains(archLabels, ll): // arch: no box states one; the runner's own labels decide
		case slices.Contains(osLabels, ll):
			set("os", &w.os, ll, source{label: l})
		default:
			keys, ms := r.mappedFor(ll)
			if len(ms) == 0 {
				other = append(other, l)
				continue
			}
			ours = true
			for i, m := range ms {
				if p := mappedProblem(m); p != "" {
					bad = append(bad, fmt.Sprintf("%s: %s", keys[i], p))
					continue
				}
				src := source{label: keys[i], mapped: true}
				set("size", &w.size, strings.ToLower(m.Size), src)
				set("os", &w.os, strings.ToLower(m.OS), src)
				set("image", &w.image, strings.ToLower(m.Image), src)
			}
		}
	}
	switch {
	case !ours:
		return want{}, false, ""
	case len(bad) > 0:
		return w, true, "runners.labels in config.json cannot be served: " + strings.Join(bad, "; ")
	case len(clash) > 0:
		return w, true, "its labels ask for different boxes: " + strings.Join(clash, "; ")
	case len(other) > 0:
		return w, true, "it asks for labels the pool does not serve: " + strings.Join(other, ", ")
	case w.size != "" && !sizeRe.MatchString(w.size):
		return w, true, fmt.Sprintf("no size %q in the pool", w.size)
	}
	if w.size == "" {
		w.size = r.defaultSize
	}
	if w.os == "" {
		w.os = "linux" // as GitHub's own runs-on: a job names macos or windows to get one
	}
	return w, true, ""
}

// placed is a box binding place chose, and what its guard can check.
type placed struct {
	name string
	// guardsPrivate: its driver lists protocol.CapJITGuardPrivate, so an
	// open guard can check at the job's start that the repository is still
	// private (guard); a runner on any other gets no open guard.
	guardsPrivate bool
	// reguards: its driver lists protocol.CapJITGuardReguard, so a box held
	// to one run can be re-guarded to a job of another run (takeOver).
	reguards bool
	size     *computeapi.RunTargetSize // its driver's box size; nil when it names none
}

// place answers the box bindings to try for w, best first (at most
// placeMax), or why none fits. A size named in sizes goes to that binding
// alone (the owner's word). needPrivate keeps only boxes whose guard can be
// open (placed.guardsPrivate), before the cut to placeMax, so boxes that
// cannot take the job never crowd out one that can; their reason is kept
// for the job's wait. Bindings that refused lately come last, so full hosts
// asked again soon never crowd out one with room either.
func (s *Service) place(ctx context.Context, sub *authz.Subject, svc rt.Service, l link, w want, ttl int, needPrivate bool) ([]placed, string, error) {
	list, err := svc.List(ctx, sub, l.project, true)
	if err != nil {
		return nil, "", err
	}
	names, why := bindingFits(list.Targets, s.conf().Pool.Sizes, w, s.load(ctx), s.cooling(), ttl)
	var out []placed
	var cannot []string
	for _, n := range names {
		p := placed{name: n}
		for _, v := range list.Targets {
			if v.Name == n && v.Describe != nil {
				p.guardsPrivate = slices.Contains(v.Describe.Capabilities, protocol.CapJITGuardPrivate)
				p.reguards = slices.Contains(v.Describe.Capabilities, protocol.CapJITGuardReguard)
				if sz := v.Describe.Size; sz != nil {
					c := *sz // a subscriber gets its own copy
					p.size = &c
				}
			}
		}
		if needPrivate && !p.guardsPrivate {
			cannot = append(cannot, p.name+": "+noPrivateGuard)
			continue
		}
		out = append(out, p)
	}
	if len(cannot) > 0 {
		if why != "" {
			cannot = append(cannot, why)
		}
		why = strings.Join(cannot, "; ")
	}
	if len(out) == 0 && len(cannot) > 0 {
		return nil, why, nil
	}
	lately := s.refusedLately()
	slices.SortStableFunc(out, func(a, b placed) int { return cmp.Compare(lately[a.name], lately[b.name]) })
	if len(out) > placeMax {
		out = out[:placeMax]
	}
	return out, why, nil
}

// bindingFits applies the owner's alias selection without bypassing the
// binding's image, OS, trust, availability or required lifetime. Keep the
// input slice intact: RunsOn tries several candidates against one snapshot.
func bindingFits(views []computeapi.RunTargetView, sizes map[string]string, w want, load map[string]int, cool map[string]string, ttl int) ([]string, string) {
	if binding := sizes[w.size]; w.size != "" && binding != "" {
		selected := []computeapi.RunTargetView{}
		for _, v := range views {
			if v.Name == binding {
				selected = append(selected, v)
			}
		}
		if len(selected) == 0 {
			return nil, binding + " (mapped binding) is not listed in the pool; check that host's connection and runner advertisement"
		}
		views = selected
		w.size = ""
	}
	return fits(views, w, load, cool, ttl)
}

// refusal is a binding's latest refusal: placement skips the binding until
// until, and ranks it last until RefuseCool after at.
type refusal struct {
	at, until time.Time
	why       string
}

// retryFloor is the soonest a full host's retry time is taken for: each ask
// mints and deletes a runner on GitHub.
const retryFloor = 30 * time.Second

// refusalRun is a binding's refusals since it last gave a box: when the
// first came, how many, and the latest reason.
type refusalRun struct {
	since time.Time
	n     int
	why   string
}

// refusedBy notes that target refused a box, or that a box it gave failed
// before its job started (boxGone): placement skips it for RefuseCool, or
// for retry when the host is only full for now and named a sooner time to ask
// again (0: none), so a box freed after that time (nudge) finds the binding
// open. A hold that ends later stands. The
// daemon log gets the first refusal of a run and each change of reason, so
// a stall can be named after its jobs were served (a job's why is cleared
// when it gets a box).
func (s *Service) refusedBy(target, why string, retry time.Duration) {
	why = oneLine(why)
	s.flight.Lock()
	hold := s.RefuseCool
	if retry > 0 {
		hold = min(max(retry, retryFloor), hold)
	}
	last := s.refused[target]
	last.at = s.now()
	if until := last.at.Add(hold); until.After(last.until) {
		last.until, last.why = until, why
	}
	s.refused[target] = last
	r, ok := s.refusing[target]
	if !ok {
		r.since = s.now()
	}
	changed := !ok || r.why != why
	r.n++
	r.why = why
	s.refusing[target] = r
	s.flight.Unlock()
	if changed {
		s.logf("runners: binding %s refused or failed a box (refusal %d since %s): %s", target, r.n, r.since.UTC().Format(time.RFC3339), why)
	}
}

// gaveBox ends target's run of refusals, if any, and logs how long it was.
func (s *Service) gaveBox(target string) {
	s.flight.Lock()
	r, ok := s.refusing[target]
	delete(s.refusing, target)
	s.flight.Unlock()
	if ok {
		s.logf("runners: binding %s gave a box again after %d refusals since %s (the last: %s)", target, r.n, r.since.UTC().Format(time.RFC3339), r.why)
	}
}

// refusedLately is 1 for each binding that refused or failed a box within
// RefuseCool, held or not.
func (s *Service) refusedLately() map[string]int {
	s.flight.Lock()
	defer s.flight.Unlock()
	out := map[string]int{}
	for t, r := range s.refused {
		if s.now().Before(r.at.Add(s.RefuseCool)) {
			out[t] = 1
		} else {
			delete(s.refused, t)
		}
	}
	return out
}

// cooling is the bindings that refused or failed a box and are still held for
// it (refusedBy): however many jobs wait, only the serves that start between a
// hold's end and the next refusal (Serves at most) mint a runner for a
// binding that says available but refuses, and a job whose box failed is
// served again elsewhere first.
func (s *Service) cooling() map[string]string {
	s.flight.Lock()
	defer s.flight.Unlock()
	out := map[string]string{}
	for t, r := range s.refused {
		if s.now().Before(r.until) {
			out[t] = "no box: " + strconv.Quote(r.why) + " (refused or failed a job moments ago; retry after " + r.until.Format(time.RFC3339) + ")"
		}
	}
	return out
}

// load is how many jobs each binding serves now.
func (s *Service) load(ctx context.Context) map[string]int {
	out := map[string]int{}
	rows, err := s.db().QueryContext(ctx, `SELECT target, count(*) FROM runners_jobs WHERE state = ? GROUP BY target`, jobServing)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var t string
		var n int
		if rows.Scan(&t, &n) == nil {
			out[t] = n
		}
	}
	return out
}

// fits ranks the box bindings that may take w by the pool's one rule
// (package placement): on a trusted host (a jit_config never goes to any
// other; the acquire refuses it too), serving GitHub runners with the guard
// (github-jit, github-jit-guard), of w's named default image, available, of
// w's size and OS, whose lifetime cap holds a job's lease, under its budget,
// and that is not held for a refusal (cooling). The order is
// placement's (team, trusted, then paid; smallest first; least busy), with
// jobs naming no image preferring plain bindings within a tier. With none,
// why names each binding and why not, quoting drivers (untrusted text); it
// starts by saying so when no runner box of the pool has the size asked for,
// with the sizes there are (the job still waits: a host may come to share it).
func fits(views []computeapi.RunTargetView, w want, load map[string]int, cool map[string]string, ttl int) ([]string, string) {
	pw := placement.Want{Size: w.size, OS: w.os, TTLS: ttl, Lease: "job runtime plus 300s startup", Public: "not a trusted host (a runner goes only to one)"}
	can := func(d *computeapi.RunTargetDescribe) string {
		switch {
		case !slices.Contains(d.Capabilities, protocol.CapGitHubJIT) || !slices.Contains(d.Capabilities, protocol.CapGitHubJITGuard):
			return "serves no GitHub runner"
		case w.image != "" && d.ImageName != w.image:
			return "default image is not " + w.image
		case d.Size != nil && !sizeRe.MatchString(d.Size.Name):
			return "invalid size " + placement.Quote(d.Size.Name)
		}
		return ""
	}
	var ok []placement.Fit
	var why, sizes []string
	for _, v := range views {
		if v.Kind != computeapi.RunTargetKindBox {
			continue
		}
		d := v.Describe
		if placement.TierOf(v) != placement.Public && d != nil && d.Size != nil && sizeRe.MatchString(d.Size.Name) &&
			slices.Contains(d.Capabilities, protocol.CapGitHubJIT) && slices.Contains(d.Capabilities, protocol.CapGitHubJITGuard) {
			sizes = append(sizes, d.Size.Name)
		}
		r := placement.Refusal(v, pw, can)
		if r == "" && cool[v.Name] != "" {
			r = cool[v.Name]
		}
		if r != "" {
			why = append(why, v.Name+": "+r)
			continue
		}
		f := placement.FitOf(v)
		if w.image == "" && d.ImageName != "" {
			f.Prefer = 1
		}
		f.Load = load[v.Name]
		ok = append(ok, f)
	}
	if len(ok) == 0 {
		if len(why) == 0 {
			return nil, "no box in the pool serves jobs yet (a member lends a machine to the pool from that machine)"
		}
		sort.Strings(why)
		head := ""
		if w.size != "" && !slices.Contains(sizes, w.size) {
			slices.Sort(sizes)
			head = fmt.Sprintf("no host in the pool shares size %s (shared now: %s): ", w.size, cmp.Or(strings.Join(slices.Compact(sizes), ", "), "none"))
		}
		return nil, clip(head + "no box fits now (quoted text is from drivers): " + strings.Join(why, "; "))
	}
	return placement.Rank(ok), ""
}

// clip keeps a job's why short enough to show.
func clip(s string) string {
	if r := []rune(s); len(r) > 600 {
		return string(r[:600]) + "..."
	}
	return s
}
