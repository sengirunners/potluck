package issuers

// The door for identities (docs/daemon.md "Secrets issuers", "Asking as a
// box's holder"): POST /v0/secret_issues, where the identity holding a box
// asks the issuer of a kind for a credential in that box. The route decides
// only who asks and for which box: the subject is the caller as
// authenticated (Request.Caller, its token's cap included), the box's area
// is the run targets' record, and a box someone else holds is refused by
// run targets' own holder rule (rt.Service.HeldBox). Everything else (the
// grant, the config ceiling, the machine's class, renewal and revocation)
// is Issue's, exactly as for a job.

import (
	"net/http"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/teamlink"
	"github.com/sengirunners/potluck/runtarget/rt"
)

// routeIssue is the door's one route.
const routeIssue = "POST /v0/secret_issues"

// doorRoutes is the route's row for a member's proxy: it goes to the pool's
// authority, where the issuers and the boxes' record are, sealed on every
// leg (its body names a secret, as a grant's does).
func doorRoutes(d *core.Deps) {
	if link := teamlink.From(d); link != nil {
		link.RegisterRoutes("issuers", teamlink.RouteRule{Pattern: routeIssue, Kind: teamlink.KindWrite, Hedge: teamlink.Once,
			Why:  "it mints a credential; a repeat of the same request answers what the box holds",
			Hook: &teamlink.RouteHook{Seal: func([]byte) bool { return true }}})
	}
}

// Routes registers the door's issue route. It carries the grants module's
// name: it is the secrets door's, and a new name would be one more module a
// daemon must serve before potluck attaches to it (wiring.ComputeModules),
// which every daemon built on an older Potluck lacks.
func (m *Module) Routes(r *core.Router) {
	r = r.For("grants")
	r.HandleFunc(routeIssue, core.Authed, "the box's holder, operating in its area, under a secret grant of the kind", m.issueRoute)
	jobRuleRoutes(m.d, r)
}

func (m *Module) issueRoute(w http.ResponseWriter, r *http.Request) {
	out, err := m.issueAsked(r)
	if err != nil {
		api.WriteError(w, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, out)
}

// issueAsked is the caller's request as Issue takes it, issued.
func (m *Module) issueAsked(r *http.Request) (computeapi.IssuedSecret, error) {
	ctx := r.Context()
	var body computeapi.IssueSecretRequest
	if api.DecodeOneJSON(r, &body) != nil { // never the decoder's words: they may quote the body
		return computeapi.IssuedSecret{}, api.Errorf(api.CodeBadRequest, "the body is one JSON object: box, kind, name, repo, permissions and reason")
	}
	switch body.Kind {
	case KindGitHubToken:
	case KindProviderLease:
		if !m.Mints(KindProviderLease) { // for good, not for now: never unavailable, which a caller waits out
			return computeapi.IssuedSecret{}, api.Errorf(api.CodeNotImplemented, "%s", NoLeaseBackend)
		}
	default:
		return computeapi.IssuedSecret{}, api.Errorf(api.CodeBadRequest, "the door issues kinds %s and %s only", KindGitHubToken, KindProviderLease)
	}
	sub := core.SubjectOf(ctx)
	if sub == nil || sub.Identity.ID == "" {
		return computeapi.IssuedSecret{}, api.Errorf(api.CodeForbidden, "a credential is issued to an identity, and this caller has none")
	}
	if body.Box == "" {
		return computeapi.IssuedSecret{}, api.Errorf(api.CodeBadRequest, "no box")
	}
	t, err := m.d.WriteTarget(ctx, "", authz.Read)
	if err != nil {
		return computeapi.IssuedSecret{}, err
	}
	svc := rt.From(m.d)
	if svc == nil {
		return computeapi.IssuedSecret{}, api.Errorf(api.CodeUnavailable, "run targets are off on this machine")
	}
	area, err := svc.HeldBox(ctx, sub, t.Project.ID, body.Box)
	if err != nil {
		return computeapi.IssuedSecret{}, err
	}
	out, err := m.Issue(ctx, Request{Kind: body.Kind, Name: body.Name, Subject: Subject{IdentityID: sub.Identity.ID},
		Box: Box{Project: t.Project.ID, Area: area, ID: body.Box}, Repo: body.Repo, Permissions: body.Permissions,
		Reason: body.Reason, Provider: body.Provider, Model: body.Model, Caller: sub})
	if err != nil {
		return computeapi.IssuedSecret{}, err
	}
	ans := computeapi.IssuedSecret{Name: out.Name, Repo: out.Repo, Permissions: out.Permissions,
		ExpiresAt: out.ExpiresAt.UTC().Format(time.RFC3339), HashedToken: out.HashedToken}
	if core.OverTunnel(ctx) { // a secret's name never crosses a tunnel in the clear (docs/daemon.md "Secret grants")
		ans.Name = ""
	}
	return ans, nil
}
