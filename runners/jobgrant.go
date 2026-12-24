package runners

// Job grants for a repository in one step (docs/daemon.md "Job grants for a
// repository"): POST /v0/runners/job_grants connects the repository, adds
// the potluck issuer's job rule for its workflows and one potluck-token job
// grant per workflow, each step an ensure (already there: nothing changes).
// When the App is not given the repository yet, the request waits here for
// the owner's one click on GitHub's settings page and finishes itself.

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/ghapp"
	"github.com/sengirunners/potluck/grants"
	"github.com/sengirunners/potluck/issuers"
	"github.com/sengirunners/potluck/jobrule"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/events"
	"github.com/sengirunners/potluck/kit/project"
	"github.com/sengirunners/potluck/kit/store"
)

// JobGrantRequest is POST /v0/runners/job_grants and
// /v0/runners/job_grants/plan: give Repo's Workflows a per-run Potluck token.
type JobGrantRequest struct {
	Repo string `json:"repo"` // owner/name
	// Workflows are the workflow files (".github/workflows/x.yml"; a bare
	// "x.yml" means that).
	Workflows []string `json:"workflows"`
	// Events the jobs run on (none: push and schedule).
	Events []string `json:"events,omitempty"`
	// Project and Area are where the jobs' token acts ("": the pool
	// project, in the area its installation is linked to).
	Project string `json:"project,omitempty"`
	Area    string `json:"area,omitempty"`
	Role    string `json:"role,omitempty"` // guest or member (default member)
	// Rights go on each grant as asked (issuers.PotluckCeiling.Rights): names
	// the embedding program gives a meaning. None by default.
	Rights []string `json:"rights,omitempty"`
	Name   string   `json:"name,omitempty"` // the secret's file name in the box (default POTLUCK_TOKEN)
	Public bool     `json:"public,omitempty"`
	// Wait (apply only): when the App is not given the repository yet, keep
	// the request and finish it once GitHub shows the repository (default
	// on: false answers needs_owner and keeps nothing).
	Wait *bool `json:"wait,omitempty"`
}

// The answer's states.
const (
	JobGrantDone        = "done"         // every step is in place
	JobGrantWouldChange = "would_change" // a dry run: the steps say what an apply adds
	JobGrantNeedsOwner  = "needs_owner"  // GitHub needs a person's click first (Next)
	JobGrantWaiting     = "waiting"      // kept: finishes itself after that click (Next)
)

// The steps' states.
const (
	stepAlready  = "already"
	stepAdded    = "added"
	stepWouldAdd = "would add"
	stepMissing  = "missing"
	stepOK       = "ok"
	stepWarn     = "warn"
)

// JobGrantStep is one step of the answer.
type JobGrantStep struct {
	Step  string `json:"step"`  // app, link, connect, rule, grant <workflow>, ruleset
	State string `json:"state"` // already, added, would add, missing, ok, warn
	Say   string `json:"say,omitempty"`
}

// JobGrantNext is the one thing a person does next.
type JobGrantNext struct {
	Say string `json:"say"`
	URL string `json:"url,omitempty"`
}

// JobGrantAnswer answers the job grant routes.
type JobGrantAnswer struct {
	Repo      string         `json:"repo"`
	Workflows []string       `json:"workflows"`
	State     string         `json:"state"`
	Steps     []JobGrantStep `json:"steps"`
	Next      *JobGrantNext  `json:"next,omitempty"`
	Request   string         `json:"request,omitempty"` // the waiting request (GET /v0/runners/job_grants)
	Warnings  []string       `json:"warnings,omitempty"`
}

// JobGrantWait is one waiting request (GET /v0/runners/job_grants).
type JobGrantWait struct {
	ID        string          `json:"id"`
	Request   JobGrantRequest `json:"request"`
	By        string          `json:"by"`
	State     string          `json:"state"` // waiting, done, refused, expired, cancelled
	Say       string          `json:"say,omitempty"`
	URL       string          `json:"url,omitempty"`
	Created   string          `json:"created"`
	Tried     string          `json:"tried,omitempty"`
	Ended     string          `json:"ended,omitempty"`
	ExpiresAt string          `json:"expires_at"`
}

const (
	defaultJobGrantName = "POTLUCK_TOKEN"
	// JobGrantWaitFor is how long a request waits for the owner's click.
	JobGrantWaitFor = 7 * 24 * time.Hour
)

var jobGrantMigrations = []store.Migration{
	{Kind: store.KindRegistry, Name: "runners/0018_job_grant_requests", Script: `CREATE TABLE runners_job_grant_requests (
	id      TEXT PRIMARY KEY,
	repo    TEXT NOT NULL COLLATE NOCASE,
	body    TEXT NOT NULL,
	by      TEXT NOT NULL,
	state   TEXT NOT NULL,
	say     TEXT NOT NULL DEFAULT '',
	url     TEXT NOT NULL DEFAULT '',
	created INTEGER NOT NULL,
	tried   INTEGER NOT NULL DEFAULT 0,
	next    INTEGER NOT NULL DEFAULT 0,
	ended   INTEGER NOT NULL DEFAULT 0,
	expires INTEGER NOT NULL
);
CREATE INDEX runners_job_grant_requests_state ON runners_job_grant_requests (state, next);`},
}

var secretName = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,63}$`)

// normalizeJobGrant checks req and fills its defaults.
func normalizeJobGrant(req JobGrantRequest) (JobGrantRequest, error) {
	req.Repo = strings.TrimSpace(req.Repo)
	if !jobrule.ValidRepo(req.Repo) {
		return req, api.Errorf(api.CodeBadRequest, "repo %q: owner/name", req.Repo)
	}
	if len(req.Workflows) == 0 {
		return req, api.Errorf(api.CodeBadRequest, "name at least one workflow file (.github/workflows/<file>.yml)")
	}
	var wfs []string
	for _, w := range req.Workflows {
		w = strings.TrimSpace(w)
		if !strings.Contains(w, "/") {
			w = ".github/workflows/" + w
		}
		if !jobrule.ValidWorkflow(w) {
			return req, api.Errorf(api.CodeBadRequest, "workflow %q: a file .github/workflows/<file>.yml or .yaml", w)
		}
		if !slices.Contains(wfs, w) {
			wfs = append(wfs, w)
		}
	}
	slices.Sort(wfs)
	req.Workflows = wfs
	evs, err := jobrule.RuleEvents(req.Events)
	if err != nil {
		return req, api.Errorf(api.CodeBadRequest, "%v", err)
	}
	evs = slices.Clone(evs)
	slices.Sort(evs)
	req.Events = slices.Compact(evs)
	switch req.Role {
	case "":
		req.Role = "member"
	case "guest", "member":
	default:
		return req, api.Errorf(api.CodeBadRequest, "role %q: a job's token is a guest or a member", req.Role)
	}
	if req.Name == "" {
		req.Name = defaultJobGrantName
	}
	if !secretName.MatchString(req.Name) {
		return req, api.Errorf(api.CodeBadRequest, "name %q: a secret's file name is [A-Z][A-Z0-9_]{0,63}", req.Name)
	}
	return req, nil
}

// jobGrantPlan is POST /v0/runners/job_grants/plan: what an apply would do,
// changing nothing, for an operator of the pool project (as GET
// /v0/secret_grants), who can read the token's project.
func (s *Service) jobGrantPlan(r *http.Request) (any, error) {
	var req JobGrantRequest
	if err := api.DecodeJSON(r, &req); err != nil {
		return nil, err
	}
	p, err := s.pool()
	if err != nil {
		return nil, err
	}
	sub := core.SubjectOf(r.Context())
	if err := sub.Check(authz.Operate, authz.Object{Project: p.ID}, "project", p.Slug); err != nil {
		return nil, err
	}
	return s.jobGrant(r.Context(), sub, req, false)
}

// jobGrantApply is POST /v0/runners/job_grants (local): the pool's owner,
// also an owner of the token's project, gives the jobs their grants.
func (s *Service) jobGrantApply(r *http.Request) (any, error) {
	var req JobGrantRequest
	if err := api.DecodeJSON(r, &req); err != nil {
		return nil, err
	}
	_, sub, err := s.poolOwner(r, "giving a repository's jobs their grants")
	if err != nil {
		return nil, err
	}
	return s.jobGrant(r.Context(), sub, req, true)
}

// jobGrant runs the steps for sub. An apply first plans every step, so a
// refusal anywhere writes nothing, then ensures each.
func (s *Service) jobGrant(ctx context.Context, sub *authz.Subject, req JobGrantRequest, apply bool) (JobGrantAnswer, error) {
	req, err := normalizeJobGrant(req)
	if err != nil {
		return JobGrantAnswer{}, err
	}
	if !apply {
		return s.jobGrantSteps(ctx, sub, req, false)
	}
	plan, err := s.jobGrantSteps(ctx, sub, req, false)
	switch {
	case err != nil:
		return plan, err
	case plan.State == JobGrantNeedsOwner:
		if req.Wait == nil || *req.Wait {
			id, err := s.keepJobGrant(ctx, sub, req, *plan.Next)
			if err != nil {
				return plan, err
			}
			plan.State, plan.Request = JobGrantWaiting, id
		}
		return plan, nil
	}
	return s.jobGrantSteps(ctx, sub, req, true)
}

// jobGrantSteps runs the steps on a normalized req: each one read, and
// with apply, ensured.
func (s *Service) jobGrantSteps(ctx context.Context, sub *authz.Subject, req JobGrantRequest, apply bool) (JobGrantAnswer, error) {
	var err error
	ans := JobGrantAnswer{Repo: req.Repo, Workflows: req.Workflows, State: JobGrantDone}
	step := func(name, state, say string) {
		ans.Steps = append(ans.Steps, JobGrantStep{Step: name, State: state, Say: say})
		if state == stepWouldAdd && ans.State == JobGrantDone {
			ans.State = JobGrantWouldChange
		}
	}
	p, err := s.pool()
	if err != nil {
		return ans, err
	}
	ctx = core.WithResolveInput(core.WithSubject(ctx, sub), project.ResolveInput{Explicit: p.ID})
	rules := issuers.JobRules(s.d)
	gs := grants.From(s.d)
	if rules == nil || gs == nil {
		return ans, api.Errorf(api.CodeUnavailable, "no potluck issuer runs here: a job grant needs one (config.json secrets.issuers, kind potluck)")
	}
	cl, err := s.client(ctx)
	if err != nil {
		return ans, err
	}

	// 1. GitHub: the App's installation is given the repository.
	inst, err := cl.RepoInstallation(ctx, req.Repo)
	if ghapp.NotFound(err) {
		next, err := s.coverageStep(ctx, cl, req.Repo)
		if err != nil {
			return ans, err
		}
		step("app", stepMissing, next.Say)
		ans.Next = &next
		ans.State = JobGrantNeedsOwner
		return ans, nil
	} else if err != nil {
		return ans, err
	}
	step("app", stepOK, fmt.Sprintf("the App's installation %d is given %s", inst, req.Repo))

	// 2. The installation is linked to this pool.
	l, err := s.link(ctx, inst)
	if errors.Is(err, sql.ErrNoRows) || err == nil && l.project != p.ID {
		return ans, api.Errorf(api.CodeConflict, "the App's installation %d on %s is not linked to this pool", inst, req.Repo).
			WithHint(s.cmd("runners link " + itoa(inst)))
	} else if err != nil {
		return ans, err
	}
	step("link", stepOK, fmt.Sprintf("installation %d is linked to area %q", inst, l.Area))

	// 3. The repository is connected.
	gr, err := s.repoNow(ctx, cl, inst, req.Repo)
	if err != nil {
		return ans, err
	}
	if gr.DefaultBranch == "" {
		return ans, api.Errorf(api.CodeConflict, "GitHub names no default branch for %s", gr.FullName)
	}
	req.Repo, ans.Repo = gr.FullName, gr.FullName
	switch {
	case gr.Public() && !req.Public:
		kind, who := ghapp.Audience(gr.Private, gr.Visibility)
		return ans, api.Errorf(api.CodeBadRequest, "%s is %s: %s can propose code to it", gr.FullName, kind, who).
			WithHint("pass --public, your yes to serve its own branches (never a fork's pull request)")
	case !gr.Public() && req.Public:
		// As allow: the yes is given while it is public, never ahead of it.
		return ans, api.Errorf(api.CodeBadRequest, "%s is private: --public is a yes given once it is public, not before", gr.FullName)
	}
	cur, err := s.repo(ctx, gr.FullName)
	switch {
	case err == nil && cur.Installation == inst && cur.Public == req.Public:
		step("connect", stepAlready, "")
	case err != nil && !errors.Is(err, sql.ErrNoRows):
		return ans, err
	case !apply:
		step("connect", stepWouldAdd, "")
	default:
		if _, err := s.connect(ctx, cl, sub, inst, gr, req.Public); err != nil {
			return ans, err
		}
		step("connect", stepAdded, "")
	}

	// 4. The potluck issuer's job rule.
	rule := issuers.JobRule{Project: req.Project, Area: req.Area, Role: req.Role, Repo: gr.FullName,
		Workflows: req.Workflows, Events: req.Events}
	if rule.Project == "" {
		rule.Project = p.Slug
		if rule.Area == "" {
			rule.Area = l.Area
		}
	}
	if rp, ok := s.d.Projects.Lookup(rule.Project); !ok {
		return ans, api.NotFound("project", rule.Project)
	} else if err := sub.Check(authz.Read, authz.Object{Project: rp.ID}, "project", rule.Project); err != nil {
		return ans, err
	}
	var state string
	if apply {
		state, err = rules.Ensure(ctx, sub, rule)
	} else {
		state, err = rules.Plan(rule)
	}
	if err != nil {
		if api.IsCode(err, api.CodeConflict) && sub.Via != authz.ViaLocal {
			// The rule in the way may be another project's, one this caller
			// cannot read: say only that it is there.
			return ans, api.Errorf(api.CodeConflict, "the issuer already has a job rule for %s that names one of these workflows with another reach", gr.FullName).
				WithHint("the pool machine's owner sees it: " + s.cmd("runners grant "+gr.FullName+" --dry-run") + " there")
		}
		return ans, err
	}
	step("rule", state, "issuer "+rules.Issuer()+": "+gr.FullName+" in "+rule.Project+areaWords(rule.Area)+" as "+rule.Role)

	// 5. One job grant per workflow, in the link's area of the pool.
	ceiling, _ := json.Marshal(issuers.PotluckCeiling{Role: req.Role, Rights: req.Rights})
	say := ""
	if len(req.Rights) > 0 {
		say = "with the right " + strings.Join(req.Rights, ", ")
	}
	for _, w := range req.Workflows {
		g := computeapi.AddSecretGrantRequest{
			Area: l.Area, Kind: computeapi.SecretKindPotluckToken, Name: req.Name, Ceiling: ceiling,
			HostClass: "trusted", Scopes: []string{"box"},
			To: computeapi.GrantTo{Job: &computeapi.GrantJob{Repo: gr.FullName, Workflow: w,
				Ref: "refs/heads/" + gr.DefaultBranch, Events: req.Events}},
		}
		if apply {
			_, existing, err := gs.Add(ctx, sub, g)
			if err != nil {
				return ans, err
			}
			step("grant "+w, map[bool]string{true: stepAlready, false: stepAdded}[existing], say)
		} else {
			var st string
			if state == issuers.JobRuleWouldAdd {
				// The rule this adds first is what admits the grant's ceiling.
				st, _, err = gs.PlanWith(ctx, sub, g, func(raw json.RawMessage) (json.RawMessage, error) { return rules.CeilingWith(rule, raw) })
			} else {
				st, _, err = gs.Plan(ctx, sub, g)
			}
			if err != nil {
				return ans, err
			}
			step("grant "+w, st, say)
		}
	}

	// 6. The default branch counts as reviewed (else a job of it gets no
	// grant at run time: jobsecrets.go): said, not refused, since a person
	// sets the ruleset on GitHub.
	ok, why, err := cl.Reviewed(ctx, inst, gr.FullName, gr.DefaultBranch)
	switch {
	case err != nil:
		step("ruleset", stepWarn, "could not be read: "+err.Error())
		ans.Warnings = append(ans.Warnings, "the ruleset of "+gr.DefaultBranch+" could not be read")
	case !ok:
		step("ruleset", stepWarn, why)
		ans.Warnings = append(ans.Warnings, "jobs get no grant until "+gr.DefaultBranch+" is protected: "+why)
	default:
		step("ruleset", stepOK, gr.DefaultBranch+" needs a reviewed pull request")
	}
	if apply {
		s.publish(ctx, p.ID, EventJobGrantDone, gr.FullName, sub, map[string]any{"repo": gr.FullName, "workflows": req.Workflows, "steps": ans.Steps})
	}
	return ans, nil
}

func areaWords(area string) string {
	if area == "" {
		return ""
	}
	return " area " + area
}

// coverageStep is what the person does so the App's installation is given
// repo: the installation's settings page, the one place GitHub adds a
// repository to it (no API call can, not even an admin's).
func (s *Service) coverageStep(ctx context.Context, cl *ghapp.Client, repo string) (JobGrantNext, error) {
	c := s.conf()
	web := strings.TrimRight(c.GitHub.WebURL, "/")
	if web == "" {
		web = "https://github.com"
	}
	owner, _, _ := strings.Cut(repo, "/")
	id, err := cl.OwnerInstallation(ctx, owner)
	if ghapp.NotFound(err) {
		return JobGrantNext{}, api.Errorf(api.CodeNotFound, "the App %s is not installed on %s", c.GitHub.Slug, owner).
			WithHint(s.cmd("runners link") + ": install it there, with " + repo + " among its repositories")
	} else if err != nil {
		return JobGrantNext{}, err
	}
	// The request can finish only through a link to this pool: say so now,
	// not after the owner's click.
	p, err := s.pool()
	if err != nil {
		return JobGrantNext{}, err
	}
	l, err := s.link(ctx, id)
	if errors.Is(err, sql.ErrNoRows) || err == nil && l.project != p.ID {
		return JobGrantNext{}, api.Errorf(api.CodeConflict, "the App's installation %d on %s is not linked to this pool", id, owner).
			WithHint(s.cmd("runners link " + itoa(id)))
	} else if err != nil {
		return JobGrantNext{}, err
	}
	// An organization's installation is set in its settings; a personal
	// account's in the person's own.
	url := web + "/organizations/" + owner + "/settings/installations/" + itoa(id)
	kind := l.AccountType
	if kind == "" {
		in, err := cl.Installation(ctx, id)
		if err != nil {
			return JobGrantNext{}, err
		}
		kind = in.AccountType
	}
	if kind == "User" {
		url = web + "/settings/installations/" + itoa(id)
	}
	return JobGrantNext{
		Say: "An owner of " + owner + " opens this page, adds " + repo + " under Repository access and saves. Nothing else: " + s.cmd("runners") + " sees it and finishes by itself.",
		URL: url,
	}, nil
}

// keepJobGrant stores req as waiting (one per repository and workflows:
// the same request again answers the one kept).
func (s *Service) keepJobGrant(ctx context.Context, sub *authz.Subject, req JobGrantRequest, next JobGrantNext) (string, error) {
	req.Wait = nil
	req.Repo = strings.ToLower(req.Repo)
	body, err := json.Marshal(req)
	if err != nil {
		return "", err
	}
	var id string
	err = s.db().QueryRowContext(ctx, `SELECT id FROM runners_job_grant_requests WHERE state = 'waiting' AND body = ?`, string(body)).Scan(&id)
	if err == nil {
		return id, nil
	} else if !errors.Is(err, sql.ErrNoRows) {
		return "", err
	}
	var b [8]byte
	_, _ = rand.Read(b[:])
	id = "jg_" + hex.EncodeToString(b[:])
	now := s.now()
	if _, err := s.db().ExecContext(ctx, `INSERT INTO runners_job_grant_requests (id, repo, body, by, state, say, url, created, next, expires)
		VALUES (?, ?, ?, ?, 'waiting', ?, ?, ?, ?, ?)`, id, req.Repo, string(body), sub.Address, next.Say, next.URL,
		now.Unix(), now.Add(time.Minute).Unix(), now.Add(JobGrantWaitFor).Unix()); err != nil {
		return "", err
	}
	if p, err := s.pool(); err == nil {
		s.publish(ctx, p.ID, EventJobGrantWaiting, req.Repo, sub, map[string]any{"id": id, "repo": req.Repo, "workflows": req.Workflows, "url": next.URL})
	}
	return id, nil
}

// finishJobGrants tries each waiting request that is due: GitHub is asked
// whether the App is given its repository now, and once it is, the steps
// run as this machine's owner (the one subject that could ask: the apply
// route is local), whose rights are judged again now. A try backs off from
// one minute to fifteen; a request expires after JobGrantWaitFor.
func (s *Service) finishJobGrants(ctx context.Context) {
	now := s.now()
	if _, err := s.db().ExecContext(ctx, `UPDATE runners_job_grant_requests SET state = 'expired', ended = ?,
		say = 'the App was not given the repository within 7 days' WHERE state = 'waiting' AND expires <= ?`, now.Unix(), now.Unix()); err != nil {
		s.logf("runners: job grant requests: %v", err)
		return
	}
	rows, err := s.db().QueryContext(ctx, `SELECT id, body, created FROM runners_job_grant_requests WHERE state = 'waiting' AND next <= ? ORDER BY next LIMIT 20`, now.Unix())
	if err != nil {
		s.logf("runners: job grant requests: %v", err)
		return
	}
	type due struct {
		id, body string
		created  int64
	}
	var all []due
	for rows.Next() {
		var d due
		if rows.Scan(&d.id, &d.body, &d.created) == nil {
			all = append(all, d)
		}
	}
	rows.Close()
	for _, d := range all {
		var req JobGrantRequest
		if err := json.Unmarshal([]byte(d.body), &req); err != nil {
			s.endJobGrant(ctx, d.id, "refused", "unreadable request: "+err.Error())
			continue
		}
		no := false
		req.Wait = &no
		sub := s.d.Projects.Local("")
		ans, err := s.jobGrant(ctx, sub, req, true)
		switch {
		case err != nil && retryable(err):
			s.backoffJobGrant(ctx, d.id, d.created, err.Error())
		case err != nil:
			s.endJobGrant(ctx, d.id, "refused", err.Error())
		case ans.State == JobGrantNeedsOwner:
			s.backoffJobGrant(ctx, d.id, d.created, "")
		default:
			s.endJobGrant(ctx, d.id, "done", strings.Join(ans.Warnings, "; "))
		}
	}
}

// retryable: GitHub or the network, not a refusal.
func retryable(err error) bool {
	var ae *api.Error
	if errors.As(err, &ae) {
		return ae.Code == api.CodeUnavailable
	}
	return true
}

func (s *Service) backoffJobGrant(ctx context.Context, id string, created int64, why string) {
	now := s.now()
	wait := time.Minute
	if age := now.Sub(time.Unix(created, 0)); age > time.Hour {
		wait = 15 * time.Minute
	} else if age > 10*time.Minute {
		wait = 5 * time.Minute
	}
	q := `UPDATE runners_job_grant_requests SET tried = ?, next = ? WHERE id = ? AND state = 'waiting'`
	args := []any{now.Unix(), now.Add(wait).Unix(), id}
	if why != "" {
		q = `UPDATE runners_job_grant_requests SET tried = ?, next = ?, say = ? WHERE id = ? AND state = 'waiting'`
		args = []any{now.Unix(), now.Add(wait).Unix(), "last try: " + why, id}
	}
	if _, err := s.db().ExecContext(ctx, q, args...); err != nil {
		s.logf("runners: job grant request %s: %v", id, err)
	}
}

func (s *Service) endJobGrant(ctx context.Context, id, state, say string) {
	now := s.now().Unix()
	if _, err := s.db().ExecContext(ctx, `UPDATE runners_job_grant_requests SET state = ?, say = ?, tried = ?, ended = ? WHERE id = ? AND state = 'waiting'`,
		state, say, now, now, id); err != nil {
		s.logf("runners: job grant request %s: %v", id, err)
		return
	}
	s.logf("runners: job grant request %s %s %s", id, state, say)
	if p, err := s.pool(); err == nil {
		s.publish(ctx, p.ID, EventJobGrantEnded, id, s.d.System(), map[string]any{"id": id, "state": state, "say": say})
	}
}

// The job grant events, on the pool project, for its admins.
const (
	EventJobGrantDone    = "dev.zm.runners.job_grant.done"
	EventJobGrantWaiting = "dev.zm.runners.job_grant.waiting"
	EventJobGrantEnded   = "dev.zm.runners.job_grant.ended"
)

func (s *Service) publish(ctx context.Context, project, typ, subject string, by *authz.Subject, data any) {
	if s.d.Events == nil {
		return
	}
	who := by.Identity.Name
	if who == "" {
		who = by.Address
	}
	m, _ := data.(map[string]any)
	if m != nil {
		m["by"] = who
	}
	if _, err := s.d.Events.Publish(context.WithoutCancel(ctx), events.Input{Type: typ, Subject: subject, Project: project,
		Data: data, Audience: grants.LedgerAudience(authz.Admin, nil)}); err != nil {
		s.logf("runners: event %s: %v", typ, err)
	}
}

// jobGrantWaits is GET /v0/runners/job_grants: the requests kept, newest
// first (?repo= narrows), for readers of the pool project.
func (s *Service) jobGrantWaits(r *http.Request) (any, error) {
	p, err := s.pool()
	if err != nil {
		return nil, err
	}
	sub := core.SubjectOf(r.Context())
	if err := sub.Check(authz.Operate, authz.Object{Project: p.ID}, "project", p.Slug); err != nil {
		return nil, err
	}
	q := `SELECT id, body, by, state, say, url, created, tried, ended, expires FROM runners_job_grant_requests`
	var args []any
	if repo := r.URL.Query().Get("repo"); repo != "" {
		q += ` WHERE repo = ?`
		args = append(args, repo)
	}
	rows, err := s.db().QueryContext(r.Context(), q+` ORDER BY created DESC LIMIT 100`, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []JobGrantWait{}
	stamp := func(t int64) string {
		if t == 0 {
			return ""
		}
		return time.Unix(t, 0).UTC().Format(time.RFC3339)
	}
	for rows.Next() {
		var w JobGrantWait
		var body string
		var created, tried, ended, expires int64
		if err := rows.Scan(&w.ID, &body, &w.By, &w.State, &w.Say, &w.URL, &created, &tried, &ended, &expires); err != nil {
			return nil, err
		}
		_ = json.Unmarshal([]byte(body), &w.Request)
		w.By = s.d.Redact(r.Context(), sub, w.By)
		w.Created, w.Tried, w.Ended, w.ExpiresAt = stamp(created), stamp(tried), stamp(ended), stamp(expires)
		out = append(out, w)
	}
	return map[string]any{"requests": out}, rows.Err()
}

// jobGrantCancel is DELETE /v0/runners/job_grants/{id} (local, the pool's
// owner): a waiting request is dropped.
func (s *Service) jobGrantCancel(r *http.Request) (any, error) {
	if _, _, err := s.poolOwner(r, "cancelling a job grant request"); err != nil {
		return nil, err
	}
	id := r.PathValue("id")
	res, err := s.db().ExecContext(r.Context(), `UPDATE runners_job_grant_requests SET state = 'cancelled', ended = ? WHERE id = ? AND state = 'waiting'`, s.now().Unix(), id)
	if err != nil {
		return nil, err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return nil, api.NotFound("waiting job grant request", id)
	}
	return map[string]string{"id": id, "state": "cancelled"}, nil
}
