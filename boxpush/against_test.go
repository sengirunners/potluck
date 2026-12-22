package boxpush_test

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/boxpush"
)

// forked is a checkout whose branch and origin/main have moved apart, main
// having merged work that began before the fork (so a history cut at the fork
// point alone would have two merge bases).
func forked(t *testing.T) string {
	t.Helper()
	dir := repo(t, 64<<10)
	g := func(args ...string) string {
		return gitOut(t, dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@x"}, args...)...)
	}
	file := func(name, text string) {
		write(t, filepath.Join(dir, name), text)
		g("add", name)
		g("commit", "-q", "-m", name)
	}
	g("checkout", "-q", "-b", "old")
	file("old.txt", "old work")
	g("checkout", "-q", "-b", "trunk", "HEAD^")
	file("trunk.txt", "before the fork")
	g("checkout", "-q", "-b", "mine")
	g("merge", "-q", "--no-ff", "-m", "merge old", "old")
	file("secret.txt", "removed again below")
	g("rm", "-q", "secret.txt")
	g("commit", "-q", "-m", "rm")
	file("mine.txt", "mine")
	g("checkout", "-q", "trunk")
	file("gone-from-main.txt", "removed from the branch")
	g("rm", "-q", "gone-from-main.txt")
	g("commit", "-q", "-m", "rm")
	file("theirs.txt", "theirs")
	g("update-ref", "refs/remotes/origin/main", "trunk")
	g("checkout", "-q", "mine")
	return dir
}

// What a command in the box asks about origin/main, by content. H is the
// commit that stands for the checkout: here one of the uncommitted changes
// too, if any, as the box's HEAD is.
const compare = `git diff --name-status origin/main...$H; echo; git diff --name-status origin/main $H; echo; ` +
	`git diff --name-status "$(git merge-base origin/main $H)"; echo; git merge-base --all origin/main $H | wc -l | tr -d ' '`

func here(t *testing.T, dir string) string {
	t.Helper()
	cmd := exec.Command("sh", "-c", `H=$(git stash create); H=${H:-HEAD}; `+compare)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	return string(out)
}

func TestPushAgainstARemoteBranch(t *testing.T) {
	ctx := context.Background()
	dir := forked(t)
	secret := gitOut(t, dir, "rev-parse", "HEAD~2:secret.txt")
	theirs := gitOut(t, dir, "rev-parse", "origin/main~2:gone-from-main.txt")
	write(t, filepath.Join(dir, "v.txt"), "not committed")
	fork := gitOut(t, dir, "merge-base", "HEAD", "origin/main")
	for _, x := range []struct {
		name  string
		setup func(t *testing.T) string // makes the box hold a base; its directory
	}{
		{"a fresh box", func(*testing.T) string { return "" }},
		{"a base from before the fork", func(t *testing.T) string { return gitOut(t, dir, "rev-parse", fork+"^") }},
		{"a base after the fork, which lacks it", func(t *testing.T) string { return gitOut(t, dir, "rev-parse", "HEAD~2") }},
	} {
		t.Run(x.name, func(t *testing.T) {
			c, target, id := refBox(t)
			po := boxpush.PushOptions{}
			if at := x.setup(t); at != "" {
				if r := boxSh(t, c, target, id, `git init -q --bare base.git && git -C base.git fetch -q --depth 1 "file://`+dir+`" `+at+`:refs/heads/main`); r.Exit != 0 {
					t.Fatalf("making the base: %+v", r)
				}
				po.Base = "base.git"
			}
			for _, dirty := range []bool{true, false} {
				var made int
				res, err := boxpush.MakeAndPush(ctx, boxpush.Exec(c, target, id), boxpush.MakeOptions{Dir: dir, Dirty: dirty, Against: "origin/main"}, po, func(*boxpush.Bundle) { made++ })
				if err != nil {
					t.Fatal(err)
				}
				if made != 1 {
					t.Errorf("%d bundles made: the one on the base was refused", made)
				}
				if po.Base != "" && res.Bytes > 16<<10 {
					t.Errorf("%d bytes on a base", res.Bytes)
				}
				want := here(t, dir)
				if !dirty {
					want = strings.ReplaceAll(want, "M\tv.txt\n", "")
				}
				r := boxSh(t, c, target, id, `cd checkout && H=HEAD && git rev-parse HEAD^1 && `+compare+` && git status --porcelain && git fsck --connectivity-only 2>&1 | grep -v dangling || true`)
				if got := gitOut(t, dir, "rev-parse", "HEAD") + "\n" + want; r.Stdout != got {
					t.Fatalf("dirty %v: the box says %+v, want %q", dirty, r, got)
				}
				if r := boxSh(t, c, target, id, `cd checkout && git cat-file -e `+theirs); r.Exit == 0 {
					t.Error("the branch's history went into the box")
				}
				if po.Base == "" {
					if r := boxSh(t, c, target, id, `cd checkout && git cat-file -e `+secret); r.Exit == 0 {
						t.Error("the checkout's history went into the box")
					}
				}
			}
		})
	}
}

// Where one side is the fork point it is the renter's own commit in the box.
func TestPushAgainstKeepsTheCommitsItCan(t *testing.T) {
	ctx := context.Background()
	dir := forked(t)
	for _, x := range []struct{ name, head, main string }{
		{"up to date with main", "mine", "mine~3^1"},
		{"behind main", "trunk~2", "trunk"},
		{"at main", "mine", "mine"},
	} {
		t.Run(x.name, func(t *testing.T) {
			c, target, id := refBox(t)
			gitOut(t, dir, "checkout", "-q", "--detach", x.head)
			gitOut(t, dir, "update-ref", "refs/remotes/origin/main", x.main)
			if _, err := boxpush.MakeAndPush(ctx, boxpush.Exec(c, target, id), boxpush.MakeOptions{Dir: dir, Against: "origin/main"}, boxpush.PushOptions{}, nil); err != nil {
				t.Fatal(err)
			}
			fork := gitOut(t, dir, "merge-base", "HEAD", "origin/main")
			r := boxSh(t, c, target, id, `cd checkout && H=HEAD && git merge-base HEAD origin/main && `+compare)
			if want := fork + "\n" + here(t, dir); r.Stdout != want {
				t.Fatalf("the box says %+v, want %q", r, want)
			}
		})
	}
}

func TestPushAgainstRefusals(t *testing.T) {
	ctx := context.Background()
	dir := forked(t)
	for against, want := range map[string]string{"origin/nope": "no remote branch", "trunk": "no remote branch", "--all": "no remote branch"} {
		if _, err := boxpush.Resolve(ctx, boxpush.MakeOptions{Dir: dir, Against: against}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("against %q: %v", against, err)
		}
	}
	if _, err := boxpush.Resolve(ctx, boxpush.MakeOptions{Dir: dir, Against: "origin/main", Full: true}); err == nil {
		t.Error("--full with a branch was taken")
	}
	gitOut(t, dir, "-c", "user.name=t", "-c", "user.email=t@x", "checkout", "-q", "--orphan", "apart")
	gitOut(t, dir, "-c", "user.name=t", "-c", "user.email=t@x", "commit", "-q", "-m", "apart")
	if _, err := boxpush.Resolve(ctx, boxpush.MakeOptions{Dir: dir, Against: "origin/main"}); err == nil || !strings.Contains(err.Error(), "share no commit") {
		t.Errorf("no shared history: %v", err)
	}
}

// Pushes that follow another into the same box: the same commit again, a new
// one, another branch and none.
func TestPushAgainstAgain(t *testing.T) {
	ctx := context.Background()
	dir := forked(t)
	c, target, id := refBox(t)
	push := func(against string) boxpush.Result {
		t.Helper()
		res, err := boxpush.MakeAndPush(ctx, boxpush.Exec(c, target, id), boxpush.MakeOptions{Dir: dir, Against: against}, boxpush.PushOptions{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	same := func(when string) {
		t.Helper()
		r := boxSh(t, c, target, id, `cd checkout && H=HEAD && `+compare)
		if want := here(t, dir); r.Stdout != want {
			t.Fatalf("%s the box says %+v, want %q", when, r, want)
		}
	}
	push("origin/main")
	push("origin/main")
	same("pushed twice,")
	gitOut(t, dir, "checkout", "-q", "trunk")
	write(t, filepath.Join(dir, "theirs2.txt"), "theirs")
	gitOut(t, dir, "add", "theirs2.txt")
	gitOut(t, dir, "-c", "user.name=t", "-c", "user.email=t@x", "commit", "-q", "-m", "theirs2")
	gitOut(t, dir, "update-ref", "refs/remotes/origin/main", "trunk")
	gitOut(t, dir, "checkout", "-q", "mine")
	push("origin/main")
	same("after main moved,")
	write(t, filepath.Join(dir, "mine2.txt"), "mine")
	gitOut(t, dir, "add", "mine2.txt")
	gitOut(t, dir, "-c", "user.name=t", "-c", "user.email=t@x", "commit", "-q", "-m", "mine2")
	if res := push("origin/main"); res.Bytes > 16<<10 {
		t.Errorf("a small commit after the last push sent %d bytes", res.Bytes)
	}
	same("after a new commit,")
	gitOut(t, dir, "update-ref", "refs/remotes/up/main/x", "origin/main")
	gitOut(t, dir, "update-ref", "refs/remotes/up/other", "origin/main")
	push("up/main/x")
	gitOut(t, dir, "update-ref", "-d", "refs/remotes/up/main/x")
	gitOut(t, dir, "update-ref", "refs/remotes/up/main", "origin/main")
	push("up/main") // a name the last one's stood in the way of
	refs := func() string {
		return strings.TrimSpace(boxSh(t, c, target, id, `cd checkout && git for-each-ref --format='%(refname)' refs/remotes`).Stdout)
	}
	if got := refs(); got != "refs/remotes/up/main" {
		t.Errorf("the box's remote branches: %q", got)
	}
	push("")
	if got := refs(); got != "" {
		t.Errorf("a push without a branch left %q", got)
	}
	push("up/main")
	boxSh(t, c, target, id, `cd checkout && git update-ref refs/remotes/up/main HEAD`)
	push("")
	if got := refs(); got != "refs/remotes/up/main" {
		t.Errorf("a branch the box moved itself: %q", got)
	}
}

// Two merge bases of one date: git takes the first side's, and so does the push.
func TestPushAgainstTakesTheMergeBaseGitTakes(t *testing.T) {
	ctx := context.Background()
	dir := repo(t, 1<<10)
	t.Setenv("GIT_AUTHOR_DATE", "2026-01-01T00:00:00Z")
	t.Setenv("GIT_COMMITTER_DATE", "2026-01-01T00:00:00Z")
	g := func(args ...string) {
		gitOut(t, dir, append([]string{"-c", "user.name=t", "-c", "user.email=t@x"}, args...)...)
	}
	file := func(name string) {
		write(t, filepath.Join(dir, name), name)
		g("add", name)
		g("commit", "-q", "-m", name)
	}
	g("checkout", "-q", "-b", "trunk")
	g("checkout", "-q", "-b", "mine")
	file("a1")
	g("tag", "a")
	g("checkout", "-q", "trunk")
	file("b1")
	g("merge", "-q", "-m", "m1", "a")
	file("b2")
	g("update-ref", "refs/remotes/origin/main", "trunk")
	g("checkout", "-q", "mine")
	g("merge", "-q", "-m", "m2", "trunk~2")
	file("a2")
	g("branch", "origin/main", "mine") // a local branch of that name is not the one meant
	c, target, id := refBox(t)
	if _, err := boxpush.MakeAndPush(ctx, boxpush.Exec(c, target, id), boxpush.MakeOptions{Dir: dir, Against: "origin/main"}, boxpush.PushOptions{}, nil); err != nil {
		t.Fatal(err)
	}
	want := gitOut(t, dir, "diff", "--name-status", "refs/remotes/origin/main...mine")
	if r := boxSh(t, c, target, id, `cd checkout && git diff --name-status origin/main...HEAD`); strings.TrimSpace(r.Stdout) != want {
		t.Fatalf("the box says %+v, want %q", r, want)
	}
}
