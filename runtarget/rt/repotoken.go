package rt

import (
	"context"

	"github.com/sengirunners/potluck/ghapp"
	"github.com/sengirunners/potluck/kit/core"
)

// repoTokenName is the service the runner broker provides: RepoToken.
const repoTokenName = "runners.repotoken"

// RepoToken mints a token of the runner broker's App for repo alone, with
// actions read (and the metadata read GitHub adds), when repo is connected
// to project's runner pool (potluck runners repos); the client is the one
// to call GitHub and revoke the token with. The caller revokes it as soon
// as its calls are done. A repo not connected, or a daemon that runs no
// broker for project, is refused with a reason a pool admin can act on.
type RepoToken func(ctx context.Context, project, repo string) (*ghapp.Client, ghapp.Token, error)

// ProvideRepoToken registers the broker's RepoToken (its New).
func ProvideRepoToken(d *core.Deps, f RepoToken) { d.Provide(repoTokenName, f) }

// RepoTokenFrom is the broker's RepoToken on d, nil when none is wired.
func RepoTokenFrom(d *core.Deps) RepoToken {
	f, _ := d.Service(repoTokenName).(RepoToken)
	return f
}
