package issuers

// The potluck issuer's job rules, edited live (docs/daemon.md "Job rules,
// edited live"): a job-only rule of its config ceiling added or removed
// through JobRuleEditor is saved to config.json and served from the next
// check on, with no restart. Every other part of the issuer (its kind, its
// as, its rules without workflows) is config.json's alone, read at start.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/grants"
	"github.com/sengirunners/potluck/jobrule"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/events"
)

// JobRule is a job-only rule of a potluck issuer's ceiling: the jobs of
// Repo's Workflows files (on Events; none: push and schedule) get a token
// acting in Project (slug or ULID, as config names it) and Area ("": the
// whole project), with at most Role (guest or member).
type JobRule = computeapi.SecretJobRule

// The states the editor answers.
const (
	JobRuleAlready  = "already"
	JobRuleWouldAdd = "would add"
	JobRuleAdded    = "added"
	JobRuleRemoved  = "removed"
	JobRuleAbsent   = "absent"
)

const jobRulesService = "issuers.jobrules"

// JobRuleEditor adds and removes the potluck issuer's job rules: each edit
// is config.json as it is on disk now, changed, checked whole (Specs) and
// saved (config.Update), then served at once. A failure changes neither the
// file nor what is served.
type JobRuleEditor struct {
	home string
	iss  *Minted
	b    *potluckBackend
	wake func() // re-arms the issuers' loop after a removal

	mu sync.Mutex // one edit at a time: its save and its swap of the spec, in order
}

// JobRules is the potluck issuer's job rules editor, nil when no potluck
// issuer runs here.
func JobRules(d *core.Deps) *JobRuleEditor {
	e, _ := d.Service(jobRulesService).(*JobRuleEditor)
	return e
}

// newJobRuleEditor is the editor of iss's rules in home's config.json, nil
// when iss is not a potluck issuer.
func newJobRuleEditor(home string, iss *Minted, wake func()) *JobRuleEditor {
	sb, _ := iss.b.(safeBackend)
	b, _ := sb.backend.(*potluckBackend)
	if b == nil {
		return nil
	}
	if wake == nil {
		wake = func() {}
	}
	return &JobRuleEditor{home: home, iss: iss, b: b, wake: wake}
}

// Issuer is the potluck issuer's name in config.
func (e *JobRuleEditor) Issuer() string { return e.iss.Name() }

// Rules is the job rules served now, in config order.
func (e *JobRuleEditor) Rules() []JobRule {
	out := []JobRule{}
	for _, r := range e.b.rules().Ceiling {
		if len(r.Workflows) > 0 {
			out = append(out, JobRule{Project: r.Project, Area: r.Area, Role: r.Role, Repo: r.Repo,
				Workflows: slices.Clone(r.Workflows), Events: slices.Clone(r.Events)})
		}
	}
	return out
}

// Plan answers what Ensure would do with rule: JobRuleAlready or
// JobRuleWouldAdd, or the error it would refuse with. It asks no
// authorization and changes nothing.
func (e *JobRuleEditor) Plan(rule JobRule) (string, error) {
	ctx := context.Background()
	rule, ref, err := e.normalize(rule)
	if err != nil {
		return "", err
	}
	held := e.asHolds(ctx, rule, ref)
	e.mu.Lock()
	defer e.mu.Unlock()
	c, err := config.LoadClientFrom(e.home)
	if err != nil {
		return "", err
	}
	state, _, err := e.add(&c.File, rule, held)
	if err != nil {
		return "", err
	}
	if state == JobRuleAdded {
		state = JobRuleWouldAdd
	}
	return state, nil
}

// Ensure adds rule to the issuer's ceiling unless the same rule is there:
// JobRuleAdded or JobRuleAlready. sub must be this machine's owner on its
// socket and an owner of the rule's project. The rule must be job-only (a
// repository and at least one workflow), guest or member, and the issuer's
// as identity must already hold that role in the rule's project and area.
// It is refused when another rule for the repository names one of its
// workflows, or when one job would then match rules of more than one
// project or area.
func (e *JobRuleEditor) Ensure(ctx context.Context, sub *authz.Subject, rule JobRule) (string, error) {
	rule, ref, err := e.normalize(rule)
	if err != nil {
		return "", err
	}
	if err := authorize(sub, ref.ID, ref.Slug); err != nil {
		return "", err
	}
	held := e.asHolds(ctx, rule, ref) // the registry is read before the config write lock is taken
	e.mu.Lock()
	defer e.mu.Unlock()
	var state string
	var spec Spec
	_, err = config.Update(e.home, func(f *config.File) error {
		var err error
		state, spec, err = e.add(f, rule, held)
		return err
	})
	if err != nil {
		return "", err
	}
	e.b.spec.Store(&spec)
	if state == JobRuleAdded {
		e.publish(ctx, computeapi.EventSecretCeilingAdded, sub, ref.ID, rule)
	}
	return state, nil
}

// Remove takes workflows out of repo's job rules (a rule left with none
// goes): JobRuleRemoved, or JobRuleAbsent when no rule of repo names any of
// them. sub must be this machine's owner on its socket and an owner of each
// changed rule's project. Every token held for a job of repo is then
// checked again at once, and one no rule serves any more is ended.
func (e *JobRuleEditor) Remove(ctx context.Context, sub *authz.Subject, repo string, workflows []string) (string, error) {
	if !jobrule.ValidRepo(repo) {
		return "", api.Errorf(api.CodeBadRequest, "repo %q: owner/name", repo)
	}
	if len(workflows) == 0 {
		return "", api.Errorf(api.CodeBadRequest, "name the workflows to remove")
	}
	for _, w := range workflows {
		if !jobrule.ValidWorkflow(w) {
			return "", api.Errorf(api.CodeBadRequest, "workflow %q: a file under .github/workflows/ (.yml or .yaml)", w)
		}
	}
	if sub == nil || sub.Remote || sub.Via != authz.ViaLocal {
		return "", errNotOwner()
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	var spec Spec
	var gone []JobRule
	var projects []string
	_, err := config.Update(e.home, func(f *config.File) error {
		is, cur, err := e.current(f)
		if err != nil {
			return err
		}
		gone, projects = nil, nil
		var keep []config.SecretsCeiling
		for _, r := range is.Ceiling {
			if len(r.Workflows) == 0 || !strings.EqualFold(r.Repo, repo) {
				keep = append(keep, r)
				continue
			}
			left := slices.DeleteFunc(slices.Clone(r.Workflows), func(w string) bool { return slices.Contains(workflows, w) })
			if len(left) == len(r.Workflows) {
				keep = append(keep, r)
				continue
			}
			id := r.Project
			if ref, ok := e.b.tokens.Lookup(r.Project); ok {
				id = ref.ID
			}
			if err := authorize(sub, id, r.Project); err != nil {
				return err
			}
			removed := r
			removed.Workflows = slices.DeleteFunc(slices.Clone(r.Workflows), func(w string) bool { return !slices.Contains(workflows, w) })
			gone, projects = append(gone, jobRuleOf(removed)), append(projects, id)
			if len(left) > 0 {
				r.Workflows = left
				keep = append(keep, r)
			}
		}
		if len(gone) == 0 {
			spec = cur
			return nil
		}
		is.Ceiling = keep
		spec, err = e.set(f, is)
		return err
	})
	if err != nil {
		return "", err
	}
	e.b.spec.Store(&spec)
	if len(gone) == 0 {
		return JobRuleAbsent, nil
	}
	e.iss.recheck(func(req Request) bool { return req.Subject.Job != nil && strings.EqualFold(req.Subject.Job.Repo, repo) })
	e.wake()
	for i, r := range gone {
		e.publish(ctx, computeapi.EventSecretCeilingRemoved, sub, projects[i], r)
	}
	return JobRuleRemoved, nil
}

// normalize checks rule's own shape and resolves its project.
func (e *JobRuleEditor) normalize(rule JobRule) (JobRule, api.ProjectRef, error) {
	bad := func(format string, a ...any) (JobRule, api.ProjectRef, error) {
		return JobRule{}, api.ProjectRef{}, asAsked{api.Errorf(api.CodeBadRequest, "job rule: %s", fmt.Sprintf(format, a...))}
	}
	rule.Project, rule.Area, rule.Repo = strings.TrimSpace(rule.Project), strings.TrimSpace(rule.Area), strings.TrimSpace(rule.Repo)
	rule.Role = strings.ToLower(strings.TrimSpace(rule.Role))
	if rule.Repo == "" || len(rule.Workflows) == 0 {
		return bad("a job rule names its repo and at least one workflow")
	}
	if _, err := potluckRole(rule.Role); err != nil {
		return bad("%v", err)
	}
	rule.Workflows = slices.Compact(slices.Sorted(slices.Values(rule.Workflows)))
	if len(rule.Events) > 0 {
		rule.Events = slices.Compact(slices.Sorted(slices.Values(rule.Events)))
	}
	if _, err := checkPotluckRule(ceilingOf(rule)); err != nil {
		return bad("%v", err)
	}
	ref, ok := e.b.tokens.Lookup(rule.Project)
	if !ok {
		return JobRule{}, api.ProjectRef{}, asAsked{api.Errorf(api.CodeNotFound, "job rule: no project %q here", rule.Project)}
	}
	if rule.Area != "" && !e.b.tokens.HasArea(ref.ID, rule.Area) {
		// The project as asked: its slug, asked by its ULID, is a reader's.
		return bad("area %s is not an area of project %s", rule.Area, rule.Project)
	}
	return rule, ref, nil
}

// authorize: an edit of a rule of project is its owner's, and only on this
// machine's socket (the machine's owner, never a token or the tailnet).
func authorize(sub *authz.Subject, project, name string) error {
	if sub == nil || sub.Remote || sub.Via != authz.ViaLocal {
		return errNotOwner()
	}
	if sub.Scope.Role(project) != authz.Owner {
		return api.Errorf(api.CodeForbidden, "a job rule for project %s is its owner's to edit", name)
	}
	return nil
}

func errNotOwner() error {
	return api.Errorf(api.CodeForbidden, "an issuer's ceiling is edited by this machine's owner, on its socket")
}

// current is f's issuer of this name and its validated spec. It refuses
// when config.json no longer has it, or when it differs from what runs (a
// hand edit since the daemon started, of its as, a rule without workflows
// or a job rule): an edit serves only what runs plus or minus its own
// change, never a hand edit early.
func (e *JobRuleEditor) current(f *config.File) (config.SecretsIssuer, Spec, error) {
	name := e.iss.Name()
	specs, err := Specs(*f)
	if err != nil {
		return config.SecretsIssuer{}, Spec{}, api.Errorf(api.CodeConflict, "config.json's secrets.issuers is not valid now: %v", err)
	}
	cur, ok := specs[name]
	if !ok || cur.Kind != KindPotluck {
		return config.SecretsIssuer{}, Spec{}, api.Errorf(api.CodeConflict, "config.json has no %s issuer %s now; restart the daemon", KindPotluck, name)
	}
	if !reflect.DeepEqual(cur, *e.b.rules()) {
		return config.SecretsIssuer{}, Spec{}, api.Errorf(api.CodeConflict,
			"secrets.issuers.%s in config.json was changed since the daemon started (by hand); restart the daemon, then edit its job rules", name)
	}
	return f.Secrets.Issuers[name], cur, nil
}

// asHolds is why adding rule would be refused because the issuer's as
// identity (as it runs now) does not hold the rule's role in its project
// and area, nil when it does. add returns it only for a rule it would add.
func (e *JobRuleEditor) asHolds(ctx context.Context, rule JobRule, ref api.ProjectRef) error {
	as := e.b.rules().As
	if as == "" {
		return api.Errorf(api.CodeConflict, "job rule: issuer %s names no identity for a job's token (as)", e.iss.Name())
	}
	role, _ := potluckRole(rule.Role)
	at := scope{project: ref.ID, area: rule.Area, what: "project " + ref.Slug + areaWords(rule.Area)}
	if _, why, err := e.b.holds(ctx, as, at, role); err != nil {
		return err
	} else if why != "" {
		return api.Errorf(api.CodeConflict, "job rule: %s (grant it first)", why)
	}
	return nil
}

// set writes is into f and answers the issuer's spec from the whole
// section, checked (Specs).
func (e *JobRuleEditor) set(f *config.File, is config.SecretsIssuer) (Spec, error) {
	name := e.iss.Name()
	f.Secrets.Issuers[name] = is
	specs, err := Specs(*f)
	if err != nil {
		return Spec{}, api.Errorf(api.CodeBadRequest, "%v", err)
	}
	return specs[name], nil
}

// add is Ensure's change to f: JobRuleAlready (f unchanged) or
// JobRuleAdded, and the spec to serve. held is asHolds' answer for rule,
// asked before the config write lock: current refuses an as that changed
// since.
func (e *JobRuleEditor) add(f *config.File, rule JobRule, held error) (string, Spec, error) {
	is, cur, err := e.current(f)
	if err != nil {
		return "", Spec{}, err
	}
	for i, r := range is.Ceiling {
		if len(r.Workflows) == 0 || !strings.EqualFold(r.Repo, rule.Repo) || !overlaps(r.Workflows, rule.Workflows) {
			continue
		}
		if e.same(jobRuleOf(r), rule) {
			return JobRuleAlready, cur, nil
		}
		return "", Spec{}, inTheWay{api.Errorf(api.CodeConflict, "job rule: ceiling[%d] of issuer %s (%s) already names %s for %s; remove it first",
			i, e.iss.Name(), describe(jobRuleOf(r)), strings.Join(both(r.Workflows, rule.Workflows), ", "), r.Repo)}
	}
	nr, _ := checkPotluckRule(ceilingOf(rule))
	pool := ""
	if p, ok := e.b.tokens.Lookup(f.Runners.Pool.Project); ok {
		pool = p.ID
	}
	mine, _ := e.jobScope(nr, pool)
	for i, r := range cur.Ceiling {
		if !servesSameJob(r, nr) {
			continue
		}
		if theirs, ok := e.jobScope(r, pool); ok && theirs != mine {
			return "", Spec{}, inTheWay{api.Errorf(api.CodeConflict, "job rule: a job it serves is also served by ceiling[%d] of issuer %s (project %s%s), so its token would be in two projects or areas and be refused; narrow that rule first",
				i, e.iss.Name(), r.Project, areaWords(r.Area))}
		}
	}
	if held != nil {
		return "", Spec{}, held
	}
	is.Ceiling = append(slices.Clone(is.Ceiling), ceilingOf(rule))
	spec, err := e.set(f, is)
	if err != nil {
		return "", Spec{}, err
	}
	return JobRuleAdded, spec, nil
}

// inTheWay is a refusal of Plan or Ensure because another job rule is in
// the way: one naming the same workflows with another reach, or one that
// serves the same job in another project or area. It is the conflict
// (*api.Error) it wraps.
type inTheWay struct{ err *api.Error }

func (e inTheWay) Error() string { return e.err.Error() }
func (e inTheWay) Unwrap() error { return e.err }

// RuleInTheWay reports whether err is Plan's or Ensure's refusal because
// another job rule is in the way, as against their other refusals (the
// rule itself, its project or area, the issuer's as identity, config.json).
func RuleInTheWay(err error) bool {
	var w inTheWay
	return errors.As(err, &w)
}

// asAsked is a refusal of Plan or Ensure of the rule itself: its shape, its
// project or its area. Its words name only what was asked (the project as
// asked, never its slug for a ULID). It is the error (*api.Error) it wraps.
type asAsked struct{ err *api.Error }

func (e asAsked) Error() string { return e.err.Error() }
func (e asAsked) Unwrap() error { return e.err }

// RuleAsAsked reports whether err is Plan's or Ensure's refusal of the rule
// itself (its shape, a project or area that is not there), whose words name
// only what the caller asked, as against every other refusal (a rule in the
// way, the issuer's as identity, config.json), which may name what the
// caller cannot read.
func RuleAsAsked(err error) bool {
	var a asAsked
	return errors.As(err, &a)
}

// jobScope is where a token for a job under r would act, as rule decides
// it: "box" for a rule of the pool project (the box's own project and
// area), the rule's project and area for a job-only rule of another
// project that names its repo. ok is false for a rule that serves no job's
// token.
func (e *JobRuleEditor) jobScope(r Rule, pool string) (string, bool) {
	id := strings.ToLower(r.Project)
	if p, ok := e.b.tokens.Lookup(r.Project); ok {
		id = p.ID
	}
	switch {
	case pool != "" && id == pool:
		return "box", true
	case len(r.Workflows) == 0 || r.Repo == "":
		return "", false
	}
	return id + "/" + r.Area, true
}

// servesSameJob reports whether a job that job-only rule nr serves may also
// match r: r names no repo or the same one, no workflows or one of nr's,
// and one of nr's events.
func servesSameJob(r, nr Rule) bool {
	if r.Repo != "" && !strings.EqualFold(r.Repo, nr.Repo) {
		return false
	}
	if len(r.Workflows) > 0 && !overlaps(r.Workflows, nr.Workflows) {
		return false
	}
	return overlaps(r.Events, nr.Events)
}

// same reports whether a and b are one rule: one project, area, role and
// repository, the same workflows and the same events (defaults applied).
func (e *JobRuleEditor) same(a, b JobRule) bool {
	id := func(p string) string {
		if ref, ok := e.b.tokens.Lookup(p); ok {
			return ref.ID
		}
		return strings.ToLower(p)
	}
	evs := func(x []string) []string {
		out, _ := jobrule.RuleEvents(x)
		return slices.Compact(slices.Sorted(slices.Values(out)))
	}
	set := func(x []string) []string { return slices.Compact(slices.Sorted(slices.Values(x))) }
	return id(a.Project) == id(b.Project) && a.Area == b.Area && strings.EqualFold(a.Role, b.Role) &&
		strings.EqualFold(a.Repo, b.Repo) && slices.Equal(set(a.Workflows), set(b.Workflows)) && slices.Equal(evs(a.Events), evs(b.Events))
}

func (e *JobRuleEditor) publish(ctx context.Context, typ string, sub *authz.Subject, project string, rule JobRule) {
	if e.iss.o.Events == nil {
		return
	}
	by := sub.Identity.Name
	if by == "" {
		by = sub.Address
	}
	_, err := e.iss.o.Events.Publish(context.WithoutCancel(ctx), events.Input{Type: typ, Subject: e.iss.Name(), Project: project, Area: rule.Area,
		Data: computeapi.SecretCeilingEvent{By: by, Issuer: e.iss.Name(), Rule: rule}, Audience: grants.LedgerAudience(authz.Admin, nil)})
	if err != nil {
		e.iss.o.Log.Error("secrets issuer: the event log refused an event", "issuer", e.iss.Name(), "event", typ, "err", err)
	}
}

func ceilingOf(r JobRule) config.SecretsCeiling {
	return config.SecretsCeiling{Project: r.Project, Area: r.Area, Role: r.Role, Repo: r.Repo,
		Workflows: slices.Clone(r.Workflows), Events: slices.Clone(r.Events)}
}

func jobRuleOf(r config.SecretsCeiling) JobRule {
	return JobRule{Project: r.Project, Area: r.Area, Role: r.Role, Repo: r.Repo, Workflows: slices.Clone(r.Workflows), Events: slices.Clone(r.Events)}
}

// describe names a rule in a refusal.
func describe(r JobRule) string {
	s := "project " + r.Project + areaWords(r.Area) + ", role " + r.Role + ", workflows " + strings.Join(r.Workflows, ", ")
	if len(r.Events) > 0 {
		s += ", events " + strings.Join(r.Events, ", ")
	}
	return s
}

func areaWords(area string) string {
	if area == "" {
		return ""
	}
	return " area " + area
}

func overlaps(a, b []string) bool { return len(both(a, b)) > 0 }

// both is what a and b have in common, in a's order.
func both(a, b []string) []string {
	var out []string
	for _, x := range a {
		if slices.Contains(b, x) {
			out = append(out, x)
		}
	}
	return out
}

// routeJobRules is the job rules' route (GET, POST and DELETE).
const routeJobRules = "/v0/secret_issuers/potluck/rules"

// jobRuleRoutes registers the job rules routes: local only (the machine's
// owner on the socket); an edit also takes an owner of the rule's project.
func jobRuleRoutes(d *core.Deps, r *core.Router) {
	editor := func() (*JobRuleEditor, error) {
		e := JobRules(d)
		if e == nil {
			return nil, api.Errorf(api.CodeUnavailable, "no %s issuer runs on this machine", KindPotluck)
		}
		return e, nil
	}
	answer := func(w http.ResponseWriter, v any, err error) {
		if err != nil {
			api.WriteError(w, err)
			return
		}
		api.WriteJSON(w, http.StatusOK, v)
	}
	r.HandleFunc("GET "+routeJobRules, core.Local, "local: the potluck issuer's job rules as served now", func(w http.ResponseWriter, r *http.Request) {
		e, err := editor()
		if err != nil {
			answer(w, nil, err)
			return
		}
		answer(w, computeapi.SecretJobRules{Issuer: e.Issuer(), Rules: e.Rules()}, nil)
	})
	r.HandleFunc("POST "+routeJobRules, core.Local, "local; owner of the rule's project; saves config.json and serves it at once", func(w http.ResponseWriter, r *http.Request) {
		e, err := editor()
		if err != nil {
			answer(w, nil, err)
			return
		}
		var body computeapi.AddSecretJobRuleRequest
		if api.DecodeOneJSON(r, &body) != nil {
			answer(w, nil, api.Errorf(api.CodeBadRequest, "the body is one JSON object: rule (project, area, role, repo, workflows, events) and dry_run"))
			return
		}
		var state string
		if body.DryRun {
			rule, ref, nerr := e.normalize(body.Rule)
			if err = nerr; err == nil {
				if err = authorize(core.SubjectOf(r.Context()), ref.ID, ref.Slug); err == nil {
					state, err = e.Plan(rule)
				}
			}
		} else {
			state, err = e.Ensure(r.Context(), core.SubjectOf(r.Context()), body.Rule)
		}
		if err != nil {
			answer(w, nil, err)
			return
		}
		rule, _, _ := e.normalize(body.Rule)
		answer(w, computeapi.SecretJobRuleAnswer{State: state, Rule: &rule}, nil)
	})
	r.HandleFunc("DELETE "+routeJobRules, core.Local, "local; owner of each changed rule's project; saves config.json, and held tokens of the repo are checked again at once", func(w http.ResponseWriter, r *http.Request) {
		e, err := editor()
		if err != nil {
			answer(w, nil, err)
			return
		}
		var body computeapi.RemoveSecretJobRuleRequest
		if api.DecodeOneJSON(r, &body) != nil {
			answer(w, nil, api.Errorf(api.CodeBadRequest, "the body is one JSON object: repo and workflows"))
			return
		}
		state, err := e.Remove(r.Context(), core.SubjectOf(r.Context()), body.Repo, body.Workflows)
		answer(w, computeapi.SecretJobRuleAnswer{State: state}, err)
	})
}

// CeilingWith judges a potluck-token grant's ceiling as the issuer would
// once rule is added too (a dry run of a step that adds it first): rule's
// role, else the rules the issuer serves now.
func (e *JobRuleEditor) CeilingWith(rule JobRule, raw json.RawMessage) (json.RawMessage, error) {
	c, r, err := parsePotluckCeiling(raw)
	if err != nil {
		return nil, err
	}
	if top, err := potluckRole(rule.Role); err == nil && roleWithin(r, top) {
		return json.Marshal(c)
	}
	return e.b.ceiling(raw)
}
