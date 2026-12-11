package runners

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/sengirunners/potluck/ghapp"
	"github.com/sengirunners/potluck/jobrule"
	"github.com/sengirunners/potluck/kit/api"
)

// repoTokenLimit bounds one mint of repoToken.
const repoTokenLimit = 30 * time.Second

// repoToken is rt.RepoToken: a token of the broker's App for repo alone,
// actions read, when repo is connected to project's pool through a linked
// installation. A database recipe's GitHub-artifact source is read and
// resolved with it at the pool's authority (runtarget/dbsource.go); the
// caller revokes it.
func (s *Service) repoToken(ctx context.Context, project, repo string) (*ghapp.Client, ghapp.Token, error) {
	if !jobrule.ValidRepo(repo) {
		return nil, ghapp.Token{}, api.Errorf(api.CodeBadRequest, "the repository must be owner/name")
	}
	p, err := s.pool()
	if err != nil {
		return nil, ghapp.Token{}, err
	}
	if p.ID != project {
		return nil, ghapp.Token{}, api.Errorf(api.CodeBadRequest, "this machine's runner broker serves project %s, not this one: a database source names a repository connected to the project's own pool", p.Slug)
	}
	var inst int64
	err = s.db().QueryRowContext(ctx, `SELECT r.installation FROM runners_repos r JOIN runners_links l ON l.installation = r.installation
		WHERE r.repo = ? AND l.project = ? LIMIT 1`, repo, p.ID).Scan(&inst)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ghapp.Token{}, api.Errorf(api.CodeBadRequest, "%s is not connected to this pool (%s)", repo, s.allowHint(repo, false))
	}
	if err != nil {
		return nil, ghapp.Token{}, err
	}
	cl, err := s.client(ctx)
	if err != nil {
		return nil, ghapp.Token{}, err
	}
	mctx, cancel := context.WithTimeout(ctx, repoTokenLimit)
	defer cancel()
	tok, err := cl.MintToken(mctx, inst, repo, ghapp.Perms{"actions": "read", "metadata": "read"})
	if err != nil {
		var ae *ghapp.AnswerError
		if errors.As(err, &ae) && ae.Unrevoked.Reveal() != "" {
			rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), repoTokenLimit)
			_ = cl.RevokeToken(rctx, ae.Unrevoked)
			rcancel()
		}
		return nil, ghapp.Token{}, err
	}
	return cl, tok, nil
}
