package runners

// Reading the broker of a pool the caller named (potluck runners jobs|ls|repos
// with the pool flag): ?project= on the broker's read routes. A member's
// machine sends such a read to the machine that runs the pool (namedReads),
// and the broker there answers for that pool or refuses (namedPool), never
// for another. The Zm-Project header does not do it: commands that read this
// machine's own broker carry it for other reasons.

import (
	"net/http"
	"strings"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/teamlink"
)

// namedReads are the proxy's rows for the reads that take ?project=.
// Without it they are answered here, also in a joined project's checkout.
func namedReads() []teamlink.RouteRule {
	hook := &teamlink.RouteHook{NoCopy: true, When: func(r *http.Request) bool { return poolNamed(r) != "" }}
	var rows []teamlink.RouteRule
	for _, p := range []string{"GET /v0/runners/jobs", "GET /v0/runners/links", "GET /v0/runners/repos"} {
		rows = append(rows, teamlink.RouteRule{Pattern: p, Kind: teamlink.KindWrite, Hedge: teamlink.Hedged, Hook: hook})
	}
	return rows
}

// poolNamed is the pool r names (a slug or id, with an optional /area).
func poolNamed(r *http.Request) string { return r.URL.Query().Get("project") }

// readPool is the pool a read of namedReads answers for: the one r names
// (namedPool), else what unnamed says.
func (s *Service) readPool(r *http.Request, unnamed func(*http.Request) (api.ProjectRef, error)) (api.ProjectRef, error) {
	if poolNamed(r) != "" {
		return s.namedPool(r)
	}
	return unnamed(r)
}

// namedPool is the pool r names, when this machine's broker serves it and
// the caller may read some of what it serves. An area in the name must be
// one the caller reads; it does not narrow the answer, which is every
// readable area's as for a read that names no pool (a link of the whole pool
// would otherwise go missing without a word).
func (s *Service) namedPool(r *http.Request) (api.ProjectRef, error) {
	scope := core.SubjectOf(r.Context()).Scope
	name, area, _ := strings.Cut(poolNamed(r), "/")
	seen, err := s.d.Projects.Get(scope, name)
	if err != nil {
		return api.ProjectRef{}, err
	}
	if area != "" && (!s.d.Projects.HasArea(seen.ID, area) || !scope.Can(authz.Read, authz.Object{Project: seen.ID, Area: area})) {
		return api.ProjectRef{}, api.NotFound("area", area)
	}
	p, err := s.pool()
	if err != nil || p.ID != seen.ID {
		return api.ProjectRef{}, api.Errorf(api.CodeNotFound, "pool %s has no runner broker on the machine that runs it (%s)", seen.Slug, s.d.Config.Machine).
			WithHint(s.cmd("runners setup "+seen.Slug) + " there turns one on")
	}
	if scope.WholeProject(p.ID) {
		return p, nil
	}
	// Said of a caller who reads some areas only, whether or not the pool
	// has links elsewhere: an empty list would look like a pool with no jobs.
	areaSQL, args := scope.AreaSQL(p.ID, "area", authz.Read)
	var n int
	if err := s.db().QueryRowContext(r.Context(), `SELECT count(*) FROM runners_links WHERE project = ? AND `+areaSQL, append([]any{p.ID}, args...)...).Scan(&n); err != nil {
		return api.ProjectRef{}, err
	}
	if n == 0 {
		return api.ProjectRef{}, api.Errorf(api.CodeForbidden, "you may not read pool %s's runner broker: no GitHub account is linked to an area you read", p.Slug).
			WithHint("what serves the whole pool is read by members of the whole pool: ask its owner")
	}
	return p, nil
}

// poolAnswer is a read's answer: rows under key and, when the caller named
// the pool, the pool they are of. A daemon from before pools could be named
// leaves that out, which is how a client tells that its name was ignored.
func poolAnswer(r *http.Request, p api.ProjectRef, key string, rows any) map[string]any {
	out := map[string]any{key: rows}
	if poolNamed(r) != "" {
		out["pool"] = p.Slug
	}
	return out
}
