package owners

// Join by GitHub (SPEC 22; owners-2026-11-01 Q11): a person's machine,
// on the tailnet, asks this authority to join a team project by name. The
// authority runs the GitHub login itself for any project name, known or
// not. When the joining node collects the outcome, it takes the strongest
// GitHub grant for the approving account (its own, or an org's it is an
// active member of, asked live when GitHub answered), finds or creates the
// identity linked to the account, and admits the node exactly as a
// redeemed invite does. An unknown project, one with no GitHub grants and
// no grant for this account are one byte-identical refusal, given only
// after the flow: nobody learns which projects exist. No code.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"github.com/sengirunners/potluck/kit/config"
	"net/http"
	"strings"
	"time"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/events"
	"github.com/sengirunners/potluck/kit/ids"
	"github.com/sengirunners/potluck/kit/project"
	"github.com/sengirunners/potluck/kit/store"
)

func (s *Service) joinRoutes(r *core.Router) {
	r.HandleFunc("GET /v0/join/github", core.Public, "none: \"a "+config.Program+" authority\", its protocol and machine; no project input, no project list", jsonH(s.handleDiscover))
	r.HandleFunc("POST /v0/join/github", core.Public, "a tailnet node WhoIs identified (not the socket, not this machine, not a tagged node), or a tunnel caller's key (not the home's own); any project name starts a login; optional area and role scope it (the tunnel requires an area and is guest only); only that node or key collects; at most 4 logins in flight per node", jsonH(s.handleJoin))
}

func (s *Service) handleDiscover(r *http.Request) (any, error) {
	return api.GitHubAuthority{Authority: true, Protocol: api.WireProtocol, Machine: s.d.Config.Machine, GitHub: s.dev != nil}, nil
}

func (s *Service) handleJoin(r *http.Request) (any, error) {
	ctx := r.Context()
	rm := core.RemoteOf(ctx)
	tunnel := rm != nil && rm.Via == core.ViaTunnel
	switch {
	case core.IsLocal(ctx):
		return nil, api.Errorf(api.CodeForbidden, "a GitHub join comes from the member's own machine").WithHint("run " + config.Command("join", "<project>") + " on the member's machine")
	case rm == nil || rm.NodeID == "":
		return nil, api.Errorf(api.CodeUnauthenticated, "unknown tailnet node").WithHint("join through the tailnet: " + config.Command("join", "<project>"))
	case rm.Self:
		return nil, api.Errorf(api.CodeForbidden, "a GitHub join does not come from the authority's own machine")
	case rm.Tagged:
		return nil, api.Errorf(api.CodeForbidden, "a tagged node is a server, not a person's machine").
			WithHint("machines and agents join with an invite: " + config.Command("invite", "<project> --as <name>"))
	}
	var req api.GitHubJoinRequest
	if err := api.DecodeJSON(r, &req); err != nil {
		return nil, err
	}
	machine := strings.TrimSpace(req.Machine)
	if !api.ValidName(machine) || machine != strings.ToLower(machine) {
		return nil, api.Errorf(api.CodeBadRequest, "bad machine name %q", req.Machine)
	}
	if machine == s.d.Config.Machine {
		return nil, api.Errorf(api.CodeConflict, "machine name %s is taken at this authority by another node", machine).
			WithHint("join with --machine <another name>")
	}
	ref := strings.TrimSpace(req.Project)
	if ref == "" || len(ref) > 200 {
		return nil, api.Errorf(api.CodeBadRequest, "name the project to join")
	}
	area, role := strings.TrimSpace(req.Area), strings.ToLower(strings.TrimSpace(req.Role))
	if area != "" && !api.ValidSlug(area) {
		return nil, api.Errorf(api.CodeBadRequest, "bad area name %q", req.Area)
	}
	if role != "" {
		if _, err := authz.ParseRelation(role); err != nil {
			return nil, err
		}
	}
	if tunnel {
		// Anyone can make a key: over https a GitHub join is one area, as
		// a guest unless more is asked (and granted), never a whole
		// project and never the strongest grant by default.
		if area == "" {
			return nil, api.Errorf(api.CodeBadRequest, "a GitHub join over https names one area").WithHint(config.Command("join", "<project>/<area>", "--from https://<host>#<fingerprint>"))
		}
		if role == "" {
			role = api.RoleGuest
		}
		// A stranger can ask for any role and phish a grant holder into
		// approving the code: over the internet a join is a guest's.
		if role != api.RoleGuest {
			return nil, api.Errorf(api.CodeBadRequest, "a GitHub join over https is a guest's, not %s", role).
				WithHint("a member or owner joins over the tailnet, or with an invite: " + config.Command("invite", "<project> --as <name>"))
		}
	}
	name := rm.Node
	if name == "" {
		name = "?"
	}
	from := fmt.Sprintf("node %s (%s, tailnet login %s) as machine %s", name, rm.NodeID, rm.Login, machine)
	if tunnel {
		from, name = fmt.Sprintf("key %s over https as machine %s", rm.NodeID, machine), "https"
	}
	if area != "" {
		from += fmt.Sprintf(", for area %s as %s", area, orGrant(role))
	} else if role != "" {
		from += ", as " + role
	}
	return s.begin(ctx, &login{purpose: PurposeJoin, node: rm.NodeID, nodeName: name, project: ref, machine: machine, area: area, role: role, from: from,
		tunnel: tunnel, addr: addrOf(tunnel, rm)})
}

func addrOf(tunnel bool, rm *core.Remote) string {
	if !tunnel {
		return ""
	}
	return core.AddrBucket(rm.Addr)
}

func orGrant(role string) string {
	if role == "" {
		return "its grant allows"
	}
	return role
}

// noGrant is the one refusal for an unknown project, a project with no
// GitHub grants, a project that is not a team project and no grant for
// this account: the same bytes but for what the joiner typed. Its hint
// names the approving account's login and what the join asked for, both
// the joiner's own, so it tells no project apart.
func noGrant(l *login, acc Account) *api.Error {
	role, target := l.role, l.project
	if role == "" {
		role = api.RoleMember
	}
	if l.area != "" {
		target += "/" + l.area
	}
	return api.Errorf(api.CodeForbidden, "no grant for you in %q on this authority", l.project).
		WithHint("the project's owner runs: " + config.Command("grant", "@"+acc.Login, role, target))
}

// refuse is noGrant, saying so when the identity this account is linked to
// already holds a grant in the project another way (an invite, a grant to
// the identity; never one a GitHub join made, by its source): a GitHub join
// takes only GitHub grants. That person already reads the project, so the
// note tells a stranger nothing.
func (s *Service) refuse(ctx context.Context, l *login, acc Account, pid string) error {
	e := noGrant(l, acc)
	var name, rel, area string
	if err := s.d.Store.Registry().QueryRowContext(ctx, `SELECT i.name, g.relation, g.area FROM owner_links l
		JOIN grants g ON g.subject = l.identity JOIN identities i ON i.id = l.identity
		WHERE l.account = ? AND g.project = ? AND g.created_by NOT LIKE 'github:% grant:%' ORDER BY l.linked, l.identity, g.area != '', g.area LIMIT 1`, acc.ID, pid).Scan(&name, &rel, &area); err != nil {
		return e
	}
	what := l.project
	if area != "" {
		what += "/" + area
	}
	e.Message += fmt.Sprintf(": GitHub @%s is linked to %s, which is %s of %s another way (an invite or a grant to %s), and a GitHub join takes only GitHub grants",
		acc.Login, name, rel, what, name)
	e.Hint += ", or makes a code for " + name + ": " + config.Command("invite", l.project, "--as", name)
	return e
}

// admit runs when the joining node collects the outcome: the grant, the
// identity (found by its link, or created and linked in the admission's
// own transaction: never an orphan, never a name match), the admission,
// its record (so revoking the grant revokes it), the mail.
func (s *Service) admit(ctx context.Context, l *login, acc Account) (api.RedeemResponse, error) {
	if acc.Kind != KindUser {
		return api.RedeemResponse{}, api.Errorf(api.CodeForbidden, "@%s is a GitHub %s; only a person's account joins", acc.Login, acc.Kind)
	}
	p, ok := s.d.Projects.Lookup(l.project)
	if !ok || !s.d.Projects.IsTeam(p.ID) {
		return api.RedeemResponse{}, noGrant(l, acc)
	}
	scoped := l.area != "" || l.role != ""
	if l.area != "" && !s.d.Projects.HasArea(p.ID, l.area) {
		return api.RedeemResponse{}, s.refuse(ctx, l, acc, p.ID)
	}
	role, from, err := s.grantFor(ctx, p.ID, acc, l.orgs, scoped, l.area)
	if err != nil || role == "" || role == "none" {
		return api.RedeemResponse{}, s.refuse(ctx, l, acc, p.ID)
	}
	area := from.area
	if scoped {
		// Exactly the area asked for, at the role asked for when the grants
		// reach it: asking for more than they give is the one refusal.
		if l.role != "" {
			if authz.Max(authz.Relation(role), authz.Relation(l.role)) != authz.Relation(role) {
				return api.RedeemResponse{}, s.refuse(ctx, l, acc, p.ID)
			}
			role = l.role
		}
		area = l.area
	}
	src := source(acc.ID, from)
	var who api.Identity
	var out project.Admitted
	var created bool // the join made who: an account seen here for the first time
	for i := 1; i < 100; i++ {
		in := project.AdmitInput{Node: l.node, Machine: l.machine, Project: p.ID, Area: area, Role: role, By: src, Account: acc.ID,
			Note: fmt.Sprintf("joined from %s by GitHub @%s", l.machine, acc.Login)}
		// An account that owns several identities joins as the one it
		// linked first: a join picks one, the same one every time.
		if linked, err := s.joinsAs(ctx, acc.ID); err != nil {
			return api.RedeemResponse{}, err
		} else if linked != "" {
			if who, err = s.d.Projects.Identity(ctx, linked); err != nil {
				return api.RedeemResponse{}, err
			}
			in.Identity = who.Name
		} else {
			// A new identity named after the login (-2, -3 when taken),
			// created and linked in one transaction.
			in.Identity, in.MustCreate = identityName(acc, i), true
			in.Within = func(ctx context.Context, tx *sql.Tx, id string) error {
				if s.withinFault != nil {
					if err := s.withinFault(); err != nil {
						return err // tests: a failure between the identity and its link
					}
				}
				who = api.Identity{ID: id, Name: in.Identity, Kind: api.IdentityHuman}
				_, _, err := s.linkTx(ctx, tx, who, acc) // the join's mail says it
				return err
			}
		}
		created = in.MustCreate
		out, err = s.d.Projects.Admit(ctx, in)
		if project.IsIdentityTaken(err) {
			continue
		}
		break
	}
	if err != nil {
		return api.RedeemResponse{}, err
	}
	if _, err := s.d.Store.Registry().ExecContext(ctx, `INSERT INTO github_admissions (id, grant_account, grant_kind, grant_area, project,
		area, account, identity, node, token, source, created, checked) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		ids.New(), from.account, from.kind, from.area, p.ID, out.Cap.Area, acc.ID, who.ID, l.node, out.TokenID, src,
		store.Millis(time.Now()), store.Millis(time.Now())); err != nil {
		s.d.Log.Warn("owners: recording an admission", "err", err)
	}
	if out.NewNode {
		s.tell(ctx, who, []string{p.ID}, fmt.Sprintf("GitHub @%s (%s) joined %s as identity %s (%s%s) from %s. If that was not them: "+
			"%s (the machine owner or a project admin), and %s.",
			acc.Login, acc.ID, p.Slug, who.Name, out.Cap.Role, areaSuffix(out.Cap.Area), l.from,
			config.Command("identity unlink", "github", who.Name, "--revoke"), config.Command("revoke", "@"+acc.Login, p.Slug)))
		if from.kind == KindOrg && created {
			s.tellOrgJoinAfterRemoval(ctx, p, acc, who, from, out.Cap)
		}
	}
	if _, err := s.d.Events.Publish(ctx, events.Input{Type: api.EventTeamJoined, Subject: out.Machine, Data: api.TeamJoined{
		Project: api.ProjectRef{ID: out.Cap.Project, Slug: out.Cap.Slug}, Area: out.Cap.Area, Role: out.Cap.Role,
		Identity: out.Identity, Machine: out.Machine, Node: l.node}}); err != nil {
		s.d.Log.Warn("owners: publish joined", "err", err)
	}
	return out.RedeemResponse, nil
}

// tellOrgJoinAfterRemoval tells the owners of project p (not the joiner)
// that acc joined as who only through an org's grant while the project
// holds an owner's removal or lowering: a person an owner removed can get a
// second GitHub account into the org and join as a new person, whom no
// ceiling knows (zm-eakh.12.23.30). The join is not refused; the owners
// decide. The caller asks only for a join that made who (an account seen
// for the first time); an account an admin granted by name here is no
// stranger, so it is not told either.
func (s *Service) tellOrgJoinAfterRemoval(ctx context.Context, p api.ProjectRef, acc Account, who api.Identity, org grantKey, c api.TeamCap) {
	var named int
	if err := s.d.Store.Registry().QueryRowContext(ctx, `SELECT count(*) FROM github_grants WHERE project = ? AND account = ? AND kind = ?`,
		p.ID, acc.ID, KindUser).Scan(&named); err != nil {
		s.d.Log.Warn("owners: reading the account's grants", "err", err)
		return
	}
	if named > 0 {
		return
	}
	held, err := s.d.Projects.CeilingIdentities(ctx, p.ID)
	if err != nil {
		s.d.Log.Warn("owners: reading the project's ceilings", "err", err)
		return
	}
	if len(held) == 0 {
		return
	}
	var orgLogin string
	if err := s.d.Store.Registry().QueryRowContext(ctx, `SELECT login FROM github_grants WHERE account = ? AND project = ? AND area = ?`,
		org.account, p.ID, org.area).Scan(&orgLogin); err != nil {
		orgLogin = org.account
	}
	body := fmt.Sprintf("GitHub @%s (%s) joined %s as identity %s (%s%s) only through org @%s's grant, and an owner has removed or lowered %s in %s. "+
		"If @%s is one of them on another GitHub account: %s; and %s stops the org's members joining.",
		acc.Login, acc.ID, p.Slug, who.Name, c.Role, areaSuffix(c.Area), orgLogin, strings.Join(held, ", "), p.Slug,
		acc.Login, config.Command("identity unlink", "github", who.Name, "--revoke"), config.Command("revoke", "@"+orgLogin, p.Slug))
	if err := s.d.Notify(ctx, core.Notice{Project: p, To: "owners", Body: body}); err != nil && !errors.Is(err, core.ErrNoNotifier) {
		s.d.Log.Warn("owners: mail", "to", "owners", "project", p.Slug, "err", err)
	}
}

// joinsAs is the identity id account joins as: the one it linked first
// ("" when it has none yet), the same one every time.
func (s *Service) joinsAs(ctx context.Context, account string) (string, error) {
	var id string
	err := s.d.Store.Registry().QueryRowContext(ctx, `SELECT identity FROM owner_links WHERE account = ?
		ORDER BY linked, identity LIMIT 1`, account).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// identityName is the i-th name tried for a new identity of acc: the
// login, then login-2, login-3, ...
func identityName(acc Account, i int) string {
	base := strings.ToLower(acc.Login)
	if !api.ValidName(base) {
		base = "gh-" + strings.TrimPrefix(acc.ID, "github:")
	}
	if i > 1 {
		return fmt.Sprintf("%s-%d", base, i)
	}
	return base
}
