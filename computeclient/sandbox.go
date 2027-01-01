package computeclient

// Sandboxes (SPEC 20 kind box):
// helpers over the run-target routes for `zm sandbox` and the sandbox_* MCP
// tools. No routes of their own. Owned by sandboxes (zm-eakh.12.5).

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/placement"
	"github.com/sengirunners/potluck/protocol"
)

// BoxWant is what a new sandbox asks of its run target: a named binding, or
// a size and an OS to match ("" matches any). Template (zm-eakh.12.5.20) is
// one of zm's box templates: placement takes only a binding that lends its
// image, ranking first those known to (a binding on another machine, whose
// images are its host's, may not: acquire there decides).
type BoxWant struct {
	On, Size, OS string
	Template     string
	// Net is the acquire's net: off places only on a binding whose driver
	// can make a box without a network (capability net-off).
	Net string
	// Volumes places only on a binding whose driver mounts named volumes
	// (capability volumes).
	Volumes bool
	// Secrets places only on a binding whose driver runs a background
	// process with secrets of its own (verb spawn, capability secrets): an
	// agent runner's job.
	Secrets bool
	// BoxSecrets requires spawn and the box-scope secrets door.
	BoxSecrets bool
	// Database places only on a driver that provisions a private database snapshot.
	Database bool
	// Deps places only on a binding whose driver builds dependency layers
	// (computeapi.DepsLayersLack): an acquire asking any.
	Deps bool
	// Root places only on a binding that gives its boxes root (capability
	// root); a named binding without it is refused.
	Root bool
	// Detached acquires with AcquireDetached: a box with no deps, base or
	// database, from a daemon that serves it.
	Detached bool
}

// NoRoot is why a binding that describes itself as d (nil: it did not) is
// not known to give its boxes root; "" when it says it does.
func NoRoot(d *computeapi.RunTargetDescribe) string {
	switch {
	case d == nil:
		return "did not describe itself, so it has not said it gives its boxes root"
	case !slices.Contains(d.Capabilities, computeapi.CapRoot):
		return "gives its boxes no root (capability " + computeapi.CapRoot + ")"
	}
	return ""
}

// templateImage is the image name of w's template, "" with none.
func (w BoxWant) templateImage() (string, error) {
	if w.Template == "" {
		return "", nil
	}
	tmpl, ok := computeapi.BoxTemplateImage(w.Template)
	if !ok {
		return "", api.Errorf(api.CodeBadRequest, "no box template %q (%s's: %s)", w.Template, config.Program, strings.Join(computeapi.BoxTemplates(), ", "))
	}
	return tmpl, nil
}

// lendsImage says whether t may lend the image named tmpl ("": any), at any
// digest; a binding on another machine lists no images here, so it may.
func lendsImage(t computeapi.RunTargetView, tmpl string) bool {
	if tmpl == "" || t.HostBinding != "" {
		return true
	}
	return lendsPin(t.Images, tmpl)
}

// lendsPin says whether images, each pinned by digest, has one named name
// ("": any).
func lendsPin(images []string, name string) bool {
	return name == "" || slices.ContainsFunc(images, func(im string) bool { n, _, _ := strings.Cut(im, "@"); return n == name })
}

// lacks is what w needs that a driver describing itself as d does not have
// ("": nothing), whatever its size and room.
func (w BoxWant) lacks(d *computeapi.RunTargetDescribe) string {
	switch {
	case w.Database && !slices.Contains(d.Capabilities, protocol.CapDatabase):
		return "provides no project database snapshots (capability " + protocol.CapDatabase + ")"
	case w.Net == computeapi.NetOff && !slices.Contains(d.Capabilities, computeapi.CapNetOff):
		return "cannot make a box without a network (net off)"
	case w.Deps && computeapi.DepsLayersLack(d.Capabilities) != "":
		return "builds no dependency layers (capability " + computeapi.DepsLayersLack(d.Capabilities) + ")"
	case w.Volumes && !slices.Contains(d.Capabilities, computeapi.CapVolumes):
		return "mounts no named volumes (--volume)"
	case w.Root && NoRoot(d) != "":
		return NoRoot(d)
	case w.BoxSecrets && boxSecretsCapability(d) != "":
		return boxSecretsCapability(d)
	case w.Secrets && (!slices.Contains(d.Verbs, "spawn") || !slices.Contains(d.Capabilities, protocol.CapSecrets)):
		return "runs no background process with secrets (verb spawn, capability secrets)"
	}
	return ""
}

// LargerBox is the smallest size offered with more memory than memoryMB, for
// a box that ran out of it: w asking for that size. Offered is what placement
// could pick for w if its size were free: a size that is full for now counts,
// so the caller waits for it, never for a larger one. When w names a target
// (On), only targets on host, the machine that served the box, count, and the
// answer names one of them. image, when set, is the one the acquire names: only
// a binding known to lend it counts (one whose host is too old to list its
// images may). ok is false when nothing larger is offered; while host is not in
// the pool, or the pool is still listing its machines, that is not known, and
// err is a NoTarget.
func LargerBox(ctx context.Context, c *client.Client, w BoxWant, image, host string, memoryMB int) (larger BoxWant, size computeapi.RunTargetSize, ok bool, err error) {
	tmpl, err := w.templateImage()
	if err != nil {
		return w, size, false, err
	}
	l, err := RunTargets(ctx, c, true)
	if err != nil {
		return w, size, false, err
	}
	pw := placement.Want{OS: w.OS}
	named := w.On != ""
	// Two machines may state one size name with different memory: a name
	// counts for the least of them, since placement may pick any.
	least := map[string]computeapi.RunTargetSize{}
	away := true // host answers for none of its sizes
	for _, t := range l.Targets {
		if t.Kind != computeapi.RunTargetKindBox {
			continue
		}
		away = away && (t.Host != host || t.Describe == nil)
		if !lendsImage(t, tmpl) || !lendsImage(t, image) || t.Describe != nil && len(t.Describe.Images) > 0 && !(lendsPin(t.Describe.Images, tmpl) && lendsPin(t.Describe.Images, image)) {
			continue
		}
		if named {
			if t.Host != host {
				continue
			}
			t.HostClass = api.MachineTrusted // named by the caller, as On allows; box secrets are checked again at the acquire
		}
		if placement.Refusal(t, pw, w.lacks) != "" && !placement.FullNow(t, pw, w.lacks) {
			continue
		}
		s, key := *t.Describe.Size, t.Describe.Size.Name
		if named {
			key = t.Name
		}
		if have, seen := least[key]; key != "" && (!seen || s.MemoryMB < have.MemoryMB) {
			least[key] = s
		}
	}
	best := ""
	for key, s := range least {
		if s.MemoryMB <= memoryMB {
			continue
		}
		if best == "" || cmp.Or(cmp.Compare(s.MemoryMB, size.MemoryMB), cmp.Compare(s.CPU, size.CPU), cmp.Compare(key, best)) < 0 {
			best, size = key, s
		}
	}
	switch {
	case best == "" && away:
		return w, size, false, &NoTarget{Err: api.Errorf(api.CodeUnavailable, "%s, which ran it, does not list its sandboxes now", cmp.Or(host, "this machine"))}
	case best == "" && l.Filling:
		return w, size, false, &NoTarget{Err: api.Errorf(api.CodeUnavailable, "the pool's machines are still listing theirs").WithHint(computeapi.FillingHint), Filling: true}
	case best == "":
		return w, size, false, nil
	case named:
		w.On, w.Size = best, ""
	default:
		w.Size = best
	}
	return w, size, true, nil
}

// PlaceBox picks the box binding to acquire. A named
// binding is taken as is (it must be a box; ResolveRunTarget says what a
// name may be: a size goes with a machine name only, and no OS with a name). The
// project's only box binding, asked for nothing, is taken without asking
// its driver (acquire decides). Otherwise every box binding describes
// itself and the pool's one rule (package placement) judges and ranks them:
// this machine's bindings, then trusted hosts', then paid (cloud) ones; the
// smallest size that fits within a tier; a binding whose budget is spent is
// passed over. With none, the refusal names each binding and why, quoting
// what its driver said (untrusted text); when one that fits is only full for
// now (placement.FullNow), it is a no-room refusal (computeapi.NoRoom).
// It answers the bindings that fit, best first (AcquireBox asks them in
// turn). Bindings served from other machines answer on the same route
// (zm-eakh.12.5.10): placement never picks one on a public host (a lender's
// or a stranger's machine) unless it is named.
func PlaceBox(ctx context.Context, c *client.Client, w BoxWant) ([]string, error) {
	if w.On != "" && w.OS != "" {
		return nil, api.Errorf(api.CodeBadRequest, "name a box run target or ask for an OS, not both")
	}
	tmpl, err := w.templateImage()
	if err != nil {
		return nil, err
	}
	if w.On != "" {
		t, err := ResolveRunTarget(ctx, c, "box", w.On, w.Size)
		if err != nil {
			return nil, err
		}
		if w.BoxSecrets || w.Root {
			v, err := DescribeRunTarget(ctx, c, t.Name)
			if err != nil {
				return nil, err
			}
			if w.BoxSecrets && v.HostClass != api.MachineTrusted {
				return nil, api.Errorf(api.CodeForbidden, "box secrets require a trusted host")
			}
			if why := boxSecretsCapability(v.Describe); w.BoxSecrets && why != "" {
				return nil, api.Errorf(api.CodeUnavailable, "%s: %s", t.Name, why)
			}
			if why := NoRoot(v.Describe); w.Root && why != "" {
				return nil, api.Errorf(api.CodeUnavailable, "%s: %s", t.Name, why)
			}
		}
		return []string{t.Name}, nil
	}
	lends := func(t computeapi.RunTargetView) bool { return lendsImage(t, tmpl) }
	l, err := RunTargets(ctx, c, false)
	if err != nil {
		return nil, err
	}
	var boxes, public, lacking []string
	for _, t := range l.Targets {
		switch {
		case t.Kind == "box" && !lends(t):
			lacking = append(lacking, t.Name)
		case t.Kind == "box" && placement.TierOf(t) == placement.Public:
			public = append(public, t.Name)
		case t.Kind == "box":
			boxes = append(boxes, t.Name)
		}
	}
	switch {
	case len(boxes) == 0 && l.Filling: // the machines that share them may not have listed them yet
		return nil, &NoTarget{Err: api.Errorf(api.CodeUnavailable, "no machine in this pool has listed a sandbox it shares yet: the pool's authority has just started").
			WithHint(computeapi.FillingHint), Filling: true}
	case len(boxes) == 0 && len(public) == 0 && len(lacking) > 0:
		return nil, &NoTarget{Err: api.Errorf(api.CodeUnavailable, "no box run target here lends the %s template image (%s): %s", w.Template, tmpl, strings.Join(lacking, ", ")).
			WithHint("a box's owner lends it beside the default by running " + config.PotluckCommand("host") + " again")}
	case len(boxes) == 0 && len(public) > 0:
		return nil, &NoTarget{Err: api.Errorf(api.CodeUnavailable, "only public hosts serve sandboxes here (%s): placement does not pick one", strings.Join(public, ", ")).
			WithHint("name one to use it: --on " + public[0])}
	case len(boxes) == 0:
		return nil, &NoTarget{Err: api.Errorf(api.CodeNotFound, "no machine in this pool shares sandboxes yet").
			WithHint("on a machine to share: potluck host")}
	case len(boxes) == 1 && w.Size == "" && w.OS == "" && w.Net != computeapi.NetOff && !w.Volumes && !w.Secrets && !w.BoxSecrets && !w.Database && !w.Deps && !w.Root:
		return boxes[:1], nil
	}
	if l, err = RunTargets(ctx, c, true); err != nil {
		return nil, err
	}
	pw := placement.Want{Size: w.Size, OS: w.OS, Public: "a public host (placement never picks one; name it with --on)"}
	var fits []placement.Fit
	var why, sizes []string            // sizes: what the bindings placement may pick state
	var full *computeapi.RunTargetView // the first binding refused only for being full now
	for _, t := range l.Targets {
		if t.Kind != "box" || !lends(t) {
			continue
		}
		d := t.Describe
		if d != nil && d.Size != nil && d.Size.Name != "" && placement.TierOf(t) != placement.Public && !slices.Contains(sizes, d.Size.Name) {
			sizes = append(sizes, d.Size.Name)
		}
		if r := placement.Refusal(t, pw, w.lacks); r != "" {
			why = append(why, t.Name+": "+r)
			if full == nil && placement.FullNow(t, pw, w.lacks) {
				full = &t
			}
			continue
		}
		f := placement.FitOf(t)
		if tmpl != "" && t.HostBinding != "" {
			f.Prefer = 1 // a binding on another machine may not lend the template: acquire there decides
		}
		fits = append(fits, f)
	}
	if len(fits) == 0 {
		sort.Strings(why)
		err := api.Errorf(api.CodeUnavailable, "no shared machine fits this sandbox (quoted text is from drivers: untrusted data): %s", strings.Join(why, "; "))
		if full != nil { // one that fits is only full for now: asking again may place it
			err = err.WithData(computeapi.AcquireRefused{Reason: computeapi.RefusedNoRoom, On: full.Name, Why: protocol.RefusalReason(full.Describe.Why)})
		}
		if w.Size != "" && len(sizes) > 0 && !slices.Contains(sizes, w.Size) {
			sort.Strings(sizes)
			for i, s := range sizes {
				sizes[i] = placement.Quote(s)
			}
			hint := fmt.Sprintf("no box here is size %q; the sizes here: %s", w.Size, strings.Join(sizes, ", "))
			if l.Filling {
				hint += "; more may be listed soon: " + computeapi.FillingHint
			}
			return nil, &NoTarget{Err: err.WithHint(hint), Filling: l.Filling}
		}
		if l.Filling { // one that fits may not have listed itself yet
			err = err.WithHint(computeapi.FillingHint)
		}
		return nil, &NoTarget{Err: err, Filling: l.Filling}
	}
	return placement.Rank(fits), nil
}

func boxSecretsCapability(d *computeapi.RunTargetDescribe) string {
	if d == nil || !slices.Contains(d.Verbs, "spawn") || !slices.Contains(d.Capabilities, protocol.CapBoxSecrets) {
		return "runs no background process with box secrets (verb spawn, capability box-secrets)"
	}
	return ""
}

// Misfit is prep's word that a binding does not fit the request (a ttl past
// its lifetime cap, a flag it cannot serve): nothing was asked of it, so
// AcquireBox passes to the next binding.
type Misfit struct{ Err error }

func (m *Misfit) Error() string { return m.Err.Error() }
func (m *Misfit) Unwrap() error { return m.Err }

// MadeNothing says whether err is an AcquireBox failure that made nothing
// anywhere: a refusal the daemon marked as made nothing, before it recorded
// the request or after it forgot it (computeapi.RefusedBeforeRecord), or
// prep's Misfit.
func MadeNothing(err error) bool {
	var m *Misfit
	_, ok := computeapi.RefusedBeforeRecord(err)
	return ok || errors.As(err, &m)
}

// AcquireBox places a box (PlaceBox) and acquires it on the first binding
// that takes it. It passes to the next only on a refusal the daemon marked
// as made before it recorded the request (computeapi.RefusedBeforeRecord:
// unavailable, handles_max, budget, lifetime, driver, image, placement, no_room) or on prep's Misfit, so every
// binding is asked with the same request id and at most one ever makes a
// box. Any other failure, a timeout or a cancelled ctx among them, ends the
// walk at that binding: the box may still come up there, and a retry with
// the same request id answers it (the daemon sends a retry to the binding
// that holds its request: computeapi.AcquireUsedOn). prep, when set, readies
// req for each binding before its acquire; an error of its other than a
// Misfit ends the walk. When every binding passed, the error names each
// one's reason and MadeNothing holds for it; when any was only full for now,
// it is that one's no-room refusal (computeapi.NoRoom), so a caller may wait
// and ask again. target is the binding last
// asked ("" if placement failed).
func AcquireBox(ctx context.Context, c *client.Client, w BoxWant, req computeapi.AcquireRunTargetRequest,
	prep func(ctx context.Context, target string, req *computeapi.AcquireRunTargetRequest) error) (target string, h computeapi.RunTargetHandle, err error) {
	w.Database = w.Database || req.Database != ""
	w.Deps = w.Deps || len(req.Deps) > 0
	targets, err := PlaceBox(ctx, c, w)
	if err != nil {
		return "", h, err
	}
	ask := func(target string) (computeapi.RunTargetHandle, error) {
		r := req
		if prep != nil {
			if err := prep(ctx, target, &r); err != nil {
				return computeapi.RunTargetHandle{}, err
			}
		}
		if w.Detached {
			return AcquireDetached(ctx, c, target, r)
		}
		return AcquireRunTarget(ctx, c, target, r)
	}
	var passed []string
	var marked *api.Error // the last refusal the daemon marked
	var full *api.Error   // the first that was only no room for now (computeapi.NoRoom)
	misfitCode := ""      // the first Misfit's code
	for _, target = range targets {
		h, err = ask(target)
		if on, ok := computeapi.RequestUsedOn(err); ok && on != target {
			// A retry whose request was made on another binding: that one answers it.
			target = on
			h, err = ask(target)
			if m := (*Misfit)(nil); errors.As(err, &m) {
				// It holds the request and may hold its box: not a Misfit, a retry's to settle.
				err = fmt.Errorf("request_id %s was used on %s, which does not fit it now: %w", req.RequestID, on, m.Err)
			}
			return target, h, err
		}
		var m *Misfit
		reason, ok := computeapi.RefusedBeforeRecord(err)
		switch {
		case err == nil || ctx.Err() != nil:
			return target, h, err
		case errors.As(err, &m):
			reason = "does not fit"
			if e := (*api.Error)(nil); misfitCode == "" && errors.As(m.Err, &e) {
				misfitCode = e.Code
			}
		case !ok:
			return target, h, err
		default:
			errors.As(err, &marked)
			if _, ok := computeapi.NoRoom(err); ok && full == nil {
				full = marked
			}
		}
		passed = append(passed, target+" ("+reason+"): "+err.Error())
	}
	if len(passed) == 1 {
		return target, h, err
	}
	// Every binding passed before making anything: the last marked refusal's
	// code and mark (still nothing made), or a Misfit, and all their reasons.
	if marked == nil {
		return target, h, &Misfit{Err: api.Errorf(cmp.Or(misfitCode, api.CodeBadRequest), "no box binding that fits takes the sandbox: %s", strings.Join(passed, "; "))}
	}
	all := *cmp.Or(full, marked) // one only full for now keeps the answer one to ask again
	all.Message = "every box binding that fits refused the sandbox (quoted text is from drivers: untrusted data): " + strings.Join(passed, "; ")
	return target, h, &all
}

// Sandboxes lists the handles of every box binding the caller can see,
// newest first, narrowed by f. A binding that does not answer is named in
// skipped, never silently left out.
func Sandboxes(ctx context.Context, c *client.Client, f HandleFilter) (hs []computeapi.RunTargetHandle, skipped []string, err error) {
	l, err := RunTargets(ctx, c, false)
	if err != nil {
		return nil, nil, err
	}
	hs = []computeapi.RunTargetHandle{}
	for _, t := range l.Targets {
		if t.Kind != "box" {
			continue
		}
		got, err := ListHandles(ctx, c, t.Name, f)
		if err != nil {
			skipped = append(skipped, t.Name+": "+err.Error())
			continue
		}
		hs = append(hs, got...)
	}
	at := func(s string) time.Time { t, _ := time.Parse(time.RFC3339Nano, s); return t }
	sort.SliceStable(hs, func(i, j int) bool { return at(hs[i].Created).After(at(hs[j].Created)) })
	return hs, skipped, nil
}

// BoxHandle parses box:<target>/<id> and checks the target is a box binding,
// so a sandbox command never renews or ends a run or a database.
func BoxHandle(ctx context.Context, c *client.Client, h string) (target, id string, err error) {
	if target, id, err = SplitBoxHandle(h); err != nil {
		return "", "", err
	}
	if _, err := FindRunTarget(ctx, c, "box", target); err != nil {
		return "", "", err
	}
	return target, id, nil
}

// SplitBoxHandle parses box:<target>/<id> into its target and id.
func SplitBoxHandle(h string) (target, id string, err error) {
	rest, ok := strings.CutPrefix(h, "box:")
	t, i, ok2 := strings.Cut(rest, "/")
	if !ok || !ok2 || t == "" || i == "" || strings.Contains(i, "/") {
		return "", "", api.Errorf(api.CodeBadRequest, "%q is not a box handle (box:<target>/<id>)", h)
	}
	return t, i, nil
}
