package boxpush

// A remote branch beside the checkout (MakeOptions.Against), so a command in
// the box that compares with it works as it does here: git diff
// origin/main..., git merge-base, a test runner's --changed origin/main.
//
// Those need three trees and how their commits are related, not the history
// between, and that history stays home as in every push. The box gets the
// commit the two sides forked from (Fork, as git merge-base names it) without
// parents, and each side as a commit whose parent is that one:
//
//   - the branch's tip itself when it is the fork point (the checkout is up to
//     date with it), else a commit with the tip's tree on Fork (its message
//     names the tip);
//   - the checkout's HEAD itself when it is the fork point, else a commit with
//     its tree whose parents are the commit sent and Fork. An uncommitted
//     changes' commit is one already and only gains the second parent.
//
// So trees, diffs and merge-base in the box are the ones here; a commit id of
// the branch, its log and a count of commits are not.

import (
	"context"
	"fmt"
	"strings"
)

// AgainstRef is the ref a bundle names the remote branch by.
const AgainstRef = "refs/zm/against"

// Against is a remote branch a push carries; the zero value is none.
type Against struct {
	Ref  string // its full name, here and in the box: refs/remotes/origin/main
	Tip  string // the commit the box gets for it
	Fork string // the commit the branch and the commit sent forked from
}

// commits are the ones a bundle holds for a.
func (a Against) commits() []string {
	if a.Ref == "" {
		return nil
	}
	return []string{a.Tip, a.Fork}
}

// against resolves branch and relates it to s, whose Head may become a new
// commit on top of the one resolved.
func (s *Source) against(ctx context.Context, branch string) error {
	name := func(rev string) ([]byte, error) {
		return git(ctx, s.Repo, nil, nil, "rev-parse", "--symbolic-full-name", "--verify", "--end-of-options", rev)
	}
	full, err := name("refs/remotes/" + branch) // first: a local branch may be called origin/main too
	if err != nil {
		full, err = name(branch)
	}
	ref := line(full)
	if i := strings.LastIndexByte(ref, '\n'); i >= 0 {
		ref = ref[i+1:] // some gits echo --end-of-options
	}
	if err != nil || !strings.HasPrefix(ref, "refs/remotes/") {
		return fmt.Errorf("%q names no remote branch here: fetch it, and name it like origin/main", branch)
	}
	t, err := git(ctx, s.Repo, nil, nil, "rev-parse", "--verify", ref+"^{commit}")
	if err != nil {
		return err
	}
	tip := line(t)
	// In the order git diff branch...HEAD asks: of two equal ones the first side's wins.
	m, err := git(ctx, s.Repo, nil, nil, "merge-base", tip, s.Commit)
	if err != nil {
		return fmt.Errorf("%s and %s share no commit in this checkout (a shallow clone lacks it: git fetch --unshallow)", short(s.Commit), branch)
	}
	a := Against{Ref: ref, Tip: tip, Fork: line(m)}
	if a.Fork != tip {
		if a.Tip, err = commitTree(ctx, s.Repo, tip, "zm: "+branch+" at "+tip+"\n", a.Fork); err != nil {
			return err
		}
	}
	if a.Fork != s.Commit {
		if s.Head, err = commitTree(ctx, s.Repo, s.Head, "zm: "+s.Commit+" and any uncommitted changes, on its fork from "+branch+"\n", s.Commit, a.Fork); err != nil {
			return err
		}
		s.Shallow += " " + a.Fork
	}
	s.Against = a
	return nil
}
