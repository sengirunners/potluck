package scripts_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"unicode/utf16"
)

// syncRepos makes a private clone that carries this checkout's public-sync.sh, the repository it calls origin,
// and a public repository holding the first commit. The address the script publishes to is read from the
// script and rewritten to the local public repository, so no test reaches the real one.
func syncRepos(t *testing.T) (private, public string) {
	t.Helper()
	script, err := os.ReadFile("public-sync.sh")
	if err != nil {
		t.Fatal(err)
	}
	address := regexp.MustCompile(`(?m)^PUBLIC="([^"]+)"$`).FindSubmatch(script)
	if address == nil {
		t.Fatal("public-sync.sh no longer names its public address as PUBLIC=\"...\"; this test cannot redirect it")
	}
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	bin := filepath.Join(dir, "bin")
	if err := os.MkdirAll(bin, 0700); err != nil {
		t.Fatal(err)
	}
	// The stand-in for gitleaks lists the folder it was asked to scan, so a test can see what was scanned.
	// It writes $LEAKS_JSON (default no hits) as its JSON report and exits with $LEAKS_EXIT (gitleaks exits 1
	// when it finds anything). When $LEAKS_FIND is set and a file in the folder holds it, it reports one hit.
	leaks := "#!/bin/sh\nreport=\nwhile [ $# -gt 0 ]; do case $1 in -r) report=$2; shift;; -s) src=$2;; esac; shift; done\n" +
		"ls \"$src\" > \"$HOME/scanned\"\n" +
		"if [ -n \"${LEAKS_FIND:-}\" ] && grep -rqF -- \"$LEAKS_FIND\" \"$src\"; then\n" +
		"  printf '[{\"Fingerprint\":\"found:aws-access-token:1\",\"Secret\":\"%s\"}]' \"$LEAKS_FIND\" > \"$report\"; exit 1\nfi\n" +
		"[ -n \"$report\" ] && printf '%s' \"${LEAKS_JSON:-[]}\" > \"$report\"\nexit \"${LEAKS_EXIT:-0}\"\n"
	if err := os.WriteFile(filepath.Join(bin, "gitleaks"), []byte(leaks), 0700); err != nil {
		t.Fatal(err)
	}
	// Only a check on the exact staged commit can succeed. All GitHub calls stay local.
	gh := `#!/bin/sh
set -eu
test "$1" = api
test "$2" = --hostname
test "$3" = github.com
shift 2
test "$2" = "repos/sengirunners/potluck/commits/$CHECK_SHA/check-runs?check_name=go&filter=latest"
test "$3" = --jq
test -n "$4"
case "$CHECK_RESULT" in
  missing) exit 0 ;;
  unavailable) exit 1 ;;
  *) echo "$CHECK_RESULT" ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "gh"), []byte(gh), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CHECK_SHA", "")
	t.Setenv("CHECK_RESULT", "missing")
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	public = filepath.Join(dir, "public.git")
	private = filepath.Join(dir, "private")
	t.Setenv("GIT_CONFIG_GLOBAL", filepath.Join(dir, "gitconfig"))
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	git(t, dir, "config", "--global", "user.name", "Test")
	git(t, dir, "config", "--global", "user.email", "test@example.com")
	git(t, dir, "config", "--global", "init.defaultBranch", "main")
	git(t, dir, "config", "--global", "url."+public+".insteadOf", string(address[1]))
	git(t, dir, "init", "--quiet", "--bare", public)
	git(t, dir, "init", "--quiet", "--bare", filepath.Join(dir, "origin.git"))
	git(t, dir, "init", "--quiet", private)
	git(t, private, "remote", "add", "origin", filepath.Join(dir, "origin.git"))
	commit(t, private, "scripts/public-sync.sh", string(script))
	git(t, private, "push", "--quiet", public, "main")
	privateNames(t, private, "# invented\nbuild-box-7\n")
	return private, public
}

// privateNames puts the list on origin's branch for it, apart from main.
func privateNames(t *testing.T, repo, list string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "list")
	if err := os.WriteFile(path, []byte(list), 0600); err != nil {
		t.Fatal(err)
	}
	blob := git(t, repo, "hash-object", "-w", path)
	mktree := exec.Command("git", "mktree")
	mktree.Dir, mktree.Env = repo, gitEnv()
	mktree.Stdin = strings.NewReader("100644 blob " + blob + "\tprivate-names.txt\n")
	tree, err := mktree.Output()
	if err != nil {
		t.Fatal(err)
	}
	list = git(t, repo, "commit-tree", strings.TrimSpace(string(tree)), "-m", "names")
	git(t, repo, "push", "--quiet", "--force", "origin", list+":refs/heads/public-sync-names")
}

// gitEnv is the environment without the variables git sets for a hook (GIT_DIR and the like), which would point
// these commands at the repository the test was started from. The two this test sets itself stay.
func gitEnv() []string {
	var env []string
	for _, v := range os.Environ() {
		if strings.HasPrefix(v, "GIT_") && !strings.HasPrefix(v, "GIT_CONFIG_GLOBAL=") && !strings.HasPrefix(v, "GIT_CONFIG_NOSYSTEM=") {
			continue
		}
		env = append(env, v)
	}
	return env
}

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir, cmd.Env = dir, gitEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

// commit writes one file (or removes it when body is empty), commits it and pushes it to origin's main.
func commit(t *testing.T, repo, name, body string) string {
	t.Helper()
	path := filepath.Join(repo, name)
	if body == "" {
		git(t, repo, "rm", "--quiet", name)
	} else {
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
		git(t, repo, "add", name)
	}
	git(t, repo, "commit", "--quiet", "-m", name)
	git(t, repo, "push", "--quiet", "origin", "HEAD:main")
	git(t, repo, "fetch", "--quiet", "origin")
	return git(t, repo, "rev-parse", "HEAD")
}

// sync runs the private repository's own copy of the script from dir, a path inside that repository.
func sync(t *testing.T, private, dir string, args ...string) (string, error) {
	t.Helper()
	cmd := exec.Command("bash", append([]string{filepath.Join(private, "scripts", "public-sync.sh")}, args...)...)
	cmd.Dir, cmd.Env = filepath.Join(private, dir), gitEnv()
	// Distinct commit dates prevent regenerating a commit in the same second
	// from looking like promotion of the original object.
	date := "2026-01-01T00:00:00Z"
	if os.Getenv("CHECK_SHA") != "" {
		date = "2026-01-02T00:00:00Z"
	}
	cmd.Env = append(cmd.Env, "GIT_AUTHOR_DATE="+date, "GIT_COMMITTER_DATE="+date)
	public := filepath.Join(os.Getenv("HOME"), "public.git")
	refs := func() string { return git(t, public, "for-each-ref", "--format=%(refname) %(objectname)") }
	before := refs()
	out, err := cmd.CombinedOutput()
	if err != nil || args[len(args)-1] != "--push" {
		if after := refs(); after != before {
			t.Fatalf("a refusal or dry run changed public refs: %s -> %s: %s", before, after, out)
		}
	}
	return string(out), err
}

func samePublicTree(t *testing.T, private, public string) {
	t.Helper()
	if got, want := git(t, public, "rev-parse", "main^{tree}"), git(t, private, "rev-parse", "HEAD^{tree}"); got != want {
		t.Fatalf("public tree %s, want the private tree %s", got, want)
	}
}

func stage(t *testing.T, private, public, dir string) string {
	t.Helper()
	before := git(t, public, "rev-parse", "main")
	t.Setenv("CHECK_SHA", "")
	t.Setenv("CHECK_RESULT", "missing")
	if out, err := sync(t, private, dir, "origin/main", "--push"); err != nil {
		t.Fatalf("stage: %v: %s", err, out)
	}
	if got := git(t, public, "rev-parse", "main"); got != before {
		t.Fatalf("staging moved main from %s to %s", before, got)
	}
	staged := git(t, public, "rev-parse", "release-staging")
	if parent := git(t, public, "show", "-s", "--format=%P", staged); parent != before {
		t.Fatalf("staged parents %q, want only public main %s", parent, before)
	}
	if got, want := git(t, public, "rev-parse", staged+"^{tree}"), git(t, private, "rev-parse", "origin/main^{tree}"); got != want {
		t.Fatalf("staged tree %s, want %s", got, want)
	}
	t.Setenv("CHECK_SHA", staged)
	return staged
}

func promote(t *testing.T, private, public, dir, staged string) {
	t.Helper()
	t.Setenv("CHECK_RESULT", "success")
	if out, err := sync(t, private, dir, "origin/main", "--push"); err != nil {
		t.Fatalf("promote: %v: %s", err, out)
	}
	if got := git(t, public, "rev-parse", "main"); got != staged {
		t.Fatalf("promoted %s, want checked commit %s", got, staged)
	}
	samePublicTree(t, private, public)
}

func TestPublicSyncChecksTheStagedCommit(t *testing.T) {
	private, public := syncRepos(t)
	commit(t, private, "release.txt", "first\n")
	staged := stage(t, private, public, ".")
	for _, result := range []string{"missing", "pending", "failure", "unavailable"} {
		t.Setenv("CHECK_RESULT", result)
		if out, err := sync(t, private, ".", "origin/main", "--push"); err == nil {
			t.Fatalf("%s check accepted: %s", result, out)
		}
	}
	promote(t, private, public, ".", staged)
	commit(t, private, "release.txt", "next\n")
	next := stage(t, private, public, ".")
	promote(t, private, public, ".", next)
}

func TestPublicSyncRechecksHoldBeforePromotion(t *testing.T) {
	private, public := syncRepos(t)
	fix := commit(t, private, "fix.txt", "fix\n")
	stage(t, private, public, ".")
	commit(t, private, "public-hold/fence", "wait for roll-out\n")
	t.Setenv("CHECK_RESULT", "success")
	if out, err := sync(t, private, ".", fix, "--push"); err == nil || !strings.Contains(out, "held by public-hold/fence") {
		t.Fatalf("hold after staging: %v: %s", err, out)
	}
}

func TestPublicSyncRejectsUnexpectedStagingHistory(t *testing.T) {
	private, public := syncRepos(t)
	commit(t, private, "release.txt", "first\n")
	unrelated := git(t, private, "commit-tree", "HEAD^{tree}", "-m", "unrelated")
	git(t, private, "push", "--quiet", public, unrelated+":refs/heads/release-staging")
	t.Setenv("CHECK_SHA", unrelated)
	t.Setenv("CHECK_RESULT", "success")
	if out, err := sync(t, private, ".", "origin/main", "--push"); err == nil || !strings.Contains(out, "diverged") {
		t.Fatalf("unexpected staging parent: %v: %s", err, out)
	}
}

// Started from a folder inside the repository, the script still scans and publishes the whole tree.
func TestPublicSyncPublishesTheTree(t *testing.T) {
	private, public := syncRepos(t)
	commit(t, private, "new.txt", "two\n")
	staged := stage(t, private, public, "scripts")
	promote(t, private, public, "scripts", staged)
	scanned, err := os.ReadFile(filepath.Join(os.Getenv("HOME"), "scanned"))
	if err != nil || !strings.Contains(string(scanned), "new.txt") || !strings.Contains(string(scanned), "scripts") {
		t.Fatalf("the scan did not cover the whole tree: %v: %q", err, scanned)
	}
}

func TestPublicSyncRefusesToPushWhileAHoldIsOn(t *testing.T) {
	private, public := syncRepos(t)
	before := git(t, public, "rev-parse", "main")
	commit(t, private, "fix.txt", "the fix\n")
	commit(t, private, "public-hold/fence", "the fence fix is not on the hosted machines yet\n")
	commit(t, private, "later.txt", "work merged after the fix\n")

	// From the top of the repository and from a folder inside it.
	for _, dir := range []string{".", "scripts"} {
		out, err := sync(t, private, dir, "origin/main", "--push")
		if err == nil {
			t.Fatalf("from %s: a held commit was pushed: %s", dir, out)
		}
		if !strings.Contains(out, "held by public-hold/fence") {
			t.Fatalf("from %s: the refusal does not name the hold: %s", dir, out)
		}
		if got := git(t, public, "rev-parse", "main"); got != before {
			t.Fatalf("from %s: public main moved from %s to %s under a hold", dir, before, got)
		}
	}

	// Without --push the script still shows what would go over, pushes nothing, and its last line names the hold.
	out, err := sync(t, private, ".", "origin/main")
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if last := lines[len(lines)-1]; err != nil || !strings.Contains(last, "--push would refuse: held by public-hold/fence") {
		t.Fatalf("dry run under a hold: %v: last line %q of: %s", err, last, out)
	}
	if got := git(t, public, "rev-parse", "main"); got != before {
		t.Fatalf("a dry run moved public main to %s", got)
	}

	// The hold comes off on the private main; the same sync then publishes everything, and no hold file goes over.
	commit(t, private, "public-hold/fence", "")
	staged := stage(t, private, public, ".")
	promote(t, private, public, ".", staged)
	if files := git(t, public, "ls-tree", "-r", "--name-only", "main"); strings.Contains(files, "public-hold") {
		t.Fatalf("a hold file reached the public repository: %s", files)
	}
}

// A fix and its hold can land as two commits (a merge that is not a squash). The commit with the fix and no hold
// is refused while main carries the hold, and a commit that carries a hold is refused after main took it off.
func TestPublicSyncRefusesACommitBesideItsHold(t *testing.T) {
	private, public := syncRepos(t)
	before := git(t, public, "rev-parse", "main")
	fix := commit(t, private, "fix.txt", "the fix\n")
	held := commit(t, private, "public-hold/agent", "the guest agent fix is not on the hosted machines yet\n")

	out, err := sync(t, private, ".", fix, "--push")
	if err == nil || !strings.Contains(out, "held by public-hold/agent") {
		t.Fatalf("the fix's own commit, which has no hold file, under a hold on main: %v: %s", err, out)
	}
	commit(t, private, "public-hold/agent", "")
	out, err = sync(t, private, ".", held, "--push")
	if err == nil || !strings.Contains(out, "held by public-hold/agent") {
		t.Fatalf("a commit that carries a hold, after main took it off: %v: %s", err, out)
	}
	if got := git(t, public, "rev-parse", "main"); got != before {
		t.Fatalf("public main moved to %s", got)
	}
}

func TestPublicSyncTakesAMisnamedHoldAsAHold(t *testing.T) {
	for _, name := range []string{"Public-Hold/fence", "public-holds/fence", "docs/public-hold/fence", "public-hold",
		"public_hold/fence", "publichold/fence", "public-hold.md", ".public-hold/fence", "public hold/fence",
		`public-hold/a "quoted" name`} {
		private, public := syncRepos(t)
		before := git(t, public, "rev-parse", "main")
		commit(t, private, name, "a hold under the wrong name\n")
		out, err := sync(t, private, ".", "origin/main", "--push")
		if err == nil || !strings.Contains(out, "held by "+name) {
			t.Fatalf("%s: %v: %s", name, err, out)
		}
		if got := git(t, public, "rev-parse", "main"); got != before {
			t.Fatalf("%s: public main moved to %s", name, got)
		}
	}
}

// A checkout that is behind the commit it publishes runs an older script. The script refuses to run unless it is
// the one in that commit, whatever the checkout's own commit says.
func TestPublicSyncRefusesAScriptThatIsNotTheCommits(t *testing.T) {
	private, public := syncRepos(t)
	before := git(t, public, "rev-parse", "main")
	script, err := os.ReadFile(filepath.Join(private, "scripts", "public-sync.sh"))
	if err != nil {
		t.Fatal(err)
	}
	commit(t, private, "scripts/public-sync.sh", string(script)+"# a newer rule\n")
	git(t, private, "switch", "--quiet", "--detach", "HEAD~1")
	out, err := sync(t, private, ".", "origin/main", "--push")
	if err == nil || !strings.Contains(out, "is not the scripts/public-sync.sh of") {
		t.Fatalf("a checkout behind the commit it publishes: %v: %s", err, out)
	}
	if got := git(t, public, "rev-parse", "main"); got != before {
		t.Fatalf("public main moved to %s", got)
	}
}

// Another clone merged the hold after this clone last fetched. The script reads the private main as it is now.
func TestPublicSyncSeesAHoldThisCloneHasNotFetched(t *testing.T) {
	private, public := syncRepos(t)
	before := git(t, public, "rev-parse", "main")
	fix := commit(t, private, "fix.txt", "the fix\n")
	commit(t, private, "public-hold/fence", "the fence fix is not on the hosted machines yet\n")
	git(t, private, "reset", "--quiet", "--hard", fix)
	git(t, private, "update-ref", "refs/remotes/origin/main", fix)

	out, err := sync(t, private, ".", "origin/main", "--push")
	if err == nil || !strings.Contains(out, "held by public-hold/fence") {
		t.Fatalf("a hold merged since this clone's last fetch: %v: %s", err, out)
	}
	if got := git(t, public, "rev-parse", "main"); got != before {
		t.Fatalf("public main moved to %s", got)
	}
}

// A gitleaks hit that is not in .gitleaks-reviewed refuses --push and leaves the public main as it was; without
// --push the script still makes and prints the commit so the hits can be read.
func TestPublicSyncRefusesToPushWithUnreviewedLeaks(t *testing.T) {
	private, public := syncRepos(t)
	before := git(t, public, "rev-parse", "main")
	commit(t, private, "new.txt", "two\n")
	t.Setenv("LEAKS_EXIT", "1")
	t.Setenv("LEAKS_JSON", `[{"Fingerprint":"new.txt:generic-api-key:1","Secret":"two"}]`)
	out, err := sync(t, private, ".", "origin/main", "--push")
	if err == nil || !strings.Contains(out, "refusing --push") {
		t.Fatalf("sync pushed despite unreviewed leaks: %v: %s", err, out)
	}
	if after := git(t, public, "rev-parse", "main"); after != before {
		t.Fatalf("public main moved from %s to %s", before, after)
	}
	if out, err := sync(t, private, ".", "origin/main"); err != nil || !strings.Contains(out, "not in .gitleaks-reviewed") {
		t.Fatalf("dry run: %v: %s", err, out)
	}
}

// gitleaks failing to run (exit 2 and up) stops the script with or without --push.
func TestPublicSyncStopsWhenGitleaksFails(t *testing.T) {
	private, public := syncRepos(t)
	before := git(t, public, "rev-parse", "main")
	commit(t, private, "new.txt", "two\n")
	t.Setenv("LEAKS_EXIT", "2")
	if out, err := sync(t, private, ".", "origin/main", "--push"); err == nil || !strings.Contains(out, "gitleaks failed") {
		t.Fatalf("sync went on after gitleaks failed: %v: %s", err, out)
	}
	if after := git(t, public, "rev-parse", "main"); after != before {
		t.Fatalf("public main moved from %s to %s", before, after)
	}
}

// A hit listed in .gitleaks-reviewed with its value's hash publishes; the same place with another value does not.
func TestPublicSyncPinsReviewedHitsToTheirValue(t *testing.T) {
	private, public := syncRepos(t)
	// sha256("two")
	commit(t, private, ".gitleaks-reviewed", "# reviewed\nnew.txt:generic-api-key:1 3fc4ccfe745870e2c0d99f71f30ff0656c8dedd41cc1d7d3d376b0dbe685e2f3\n")
	commit(t, private, "new.txt", "two\n")
	t.Setenv("LEAKS_EXIT", "1")
	t.Setenv("LEAKS_JSON", `[{"Fingerprint":"new.txt:generic-api-key:1","Secret":"two"}]`)
	staged := stage(t, private, public, ".")
	promote(t, private, public, ".", staged)
	before := git(t, public, "rev-parse", "main")
	commit(t, private, "new.txt", "three\n")
	t.Setenv("LEAKS_JSON", `[{"Fingerprint":"new.txt:generic-api-key:1","Secret":"three"}]`)
	if out, err := sync(t, private, ".", "origin/main", "--push"); err == nil || !strings.Contains(out, "refusing --push") {
		t.Fatalf("a new value on a reviewed line was pushed: %v: %s", err, out)
	}
	if after := git(t, public, "rev-parse", "main"); after != before {
		t.Fatalf("public main moved from %s to %s", before, after)
	}
}

func TestPublicSyncLeavesLocalTagsBehind(t *testing.T) {
	private, public := syncRepos(t)
	commit(t, private, "candidate", "test")
	git(t, private, "config", "push.followTags", "true")
	git(t, private, "tag", "-a", "local", "-m", "local", "HEAD^")
	staged := stage(t, private, public, ".")
	promote(t, private, public, ".", staged)
	if tags := git(t, public, "tag"); tags != "" {
		t.Fatalf("unexpected public tags: %s", tags)
	}
}

func TestPublicSyncRejectsNonSnapshotMetadata(t *testing.T) {
	private, public := syncRepos(t)
	commit(t, private, "candidate", "test")
	git(t, private, "push", "--quiet", public, "HEAD:release-staging")
	if out, err := sync(t, private, ".", "origin/main", "--push"); err == nil || !strings.Contains(out, "unexpected staging history") {
		t.Fatalf("non-snapshot staging: %v: %s", err, out)
	}
}

func TestPublicSyncSupersedesCandidateWithoutMovingMain(t *testing.T) {
	private, public := syncRepos(t)
	base := git(t, public, "rev-parse", "main")
	older := commit(t, private, "candidate", "first")
	first := stage(t, private, public, ".")
	commit(t, private, "candidate", "second")
	if out, err := sync(t, private, ".", "origin/main", "--push"); err != nil {
		t.Fatalf("supersede: %v: %s", err, out)
	}
	next := git(t, public, "rev-parse", "release-staging")
	if git(t, public, "rev-parse", next+"^") != first || git(t, public, "rev-parse", "main") != base {
		t.Fatal("supersession must advance only staging from its previous tip")
	}
	t.Setenv("CHECK_RESULT", "success")
	if out, err := sync(t, private, ".", older, "--push"); err == nil {
		t.Fatalf("superseded snapshot accepted: %s", out)
	}
	t.Setenv("CHECK_SHA", next)
	promote(t, private, public, ".", next)
}

// refused runs --push and the dry run over origin/main: the push is refused and leaves the public repository
// alone, the dry run says it would be, and neither prints the fixture name.
func refused(t *testing.T, private, want string) string {
	t.Helper()
	out, err := sync(t, private, ".", "origin/main", "--push")
	if err == nil || !strings.Contains(out, want) {
		t.Fatalf("want a refusal saying %q: %v: %s", want, err, out)
	}
	dry, err := sync(t, private, ".", "origin/main")
	if err != nil || !strings.Contains(dry, want) || !strings.Contains(dry, "--push would refuse") {
		t.Fatalf("dry run: want %q: %v: %s", want, err, dry)
	}
	if all := strings.ToLower(out + dry); strings.Contains(all, "build-box-7") {
		t.Fatalf("the output carries the name: %s", all)
	}
	return out
}

func TestPublicSyncRefusesAPrivateName(t *testing.T) {
	for name, file := range map[string]struct{ path, body, want string }{
		"content": {"docs/notes.md", "first\nssh Build-Box-7.local\n", "private name at docs/notes.md:2 (private-names.txt line 2)"},
		"binary":  {"blob.bin", "\x00\xff build-box-7 \xfe\x00", "private name at blob.bin:1 (private-names.txt line 2)"},
		"path":    {"notes/old-build-box-7-logs/a.txt", "nothing here\n", "private name in a path: notes/***/a.txt (private-names.txt line 2)"},
	} {
		t.Run(name, func(t *testing.T) {
			private, _ := syncRepos(t)
			commit(t, private, file.path, file.body)
			refused(t, private, file.want)
		})
	}
}

// git archive leaves out what .gitattributes marks export-ignore; the sync publishes it, so it is read all the same.
func TestPublicSyncReadsEveryFileThatGoesOver(t *testing.T) {
	private, _ := syncRepos(t)
	commit(t, private, ".gitattributes", "hidden.txt export-ignore\n")
	commit(t, private, "hidden.txt", "build-box-7\n")
	refused(t, private, "private name at hidden.txt:1")
}

// gitleaks scans the files of the commit too, not what git archive would leave of them.
func TestPublicSyncScansExportIgnoredFiles(t *testing.T) {
	private, public := syncRepos(t)
	before := git(t, public, "rev-parse", "main")
	// Built here, so no key-shaped text is in this file.
	key := "AKIA" + strings.Repeat("Z7", 8)
	t.Setenv("LEAKS_FIND", key)
	commit(t, private, ".gitattributes", "hidden.txt export-ignore\n")
	commit(t, private, "hidden.txt", "aws_access_key_id = "+key+"\n")
	if out, err := sync(t, private, ".", "origin/main", "--push"); err == nil || !strings.Contains(out, "refusing --push while gitleaks has unreviewed hits") {
		t.Fatalf("an export-ignore file with a secret: %v: %s", err, out)
	}
	if after := git(t, public, "rev-parse", "main"); after != before {
		t.Fatalf("public main moved from %s to %s", before, after)
	}
}

func TestPublicSyncMatchesNamesAsWholeWords(t *testing.T) {
	private, public := syncRepos(t)
	privateNames(t, private, "# build-box-8 in a comment\n\nbuild-box-7\n  # indented comment\nre:lab-[0-9]{2}\\b\n")
	commit(t, private, "near.txt", "prebuild-box-7 build-box-70 build_box_7 build-box-8 lab-123 comment\n")
	promote(t, private, public, ".", stage(t, private, public, "."))
	commit(t, private, "near.txt", "on LAB-12, then\n")
	out, err := sync(t, private, ".", "origin/main", "--push")
	if err == nil || !strings.Contains(out, "private name at near.txt:1 (private-names.txt line 5)") {
		t.Fatalf("a re: entry: %v: %s", err, out)
	}
}

func TestPublicSyncFindsANameAfterAnEscape(t *testing.T) {
	private, _ := syncRepos(t)
	escaped := []string{`a\nbuild-box-7`, `a\tbuild-box-7`, `a%2Fbuild-box-7`, `\x20build-box-7`, `\u0020build-box-7`,
		`\x1b[31mbuild-box-7`, `\033[1;31mbuild-box-7`, "\x1b[0mbuild-box-7"}
	commit(t, private, "escaped.txt", strings.Join(escaped, "\n")+"\n")
	out := refused(t, private, "private name at escaped.txt:1 ")
	for i := range escaped {
		if want := fmt.Sprintf("private name at escaped.txt:%d ", i+1); !strings.Contains(out, want) {
			t.Errorf("%q not found: %s", escaped[i], out)
		}
	}
}

func TestPublicSyncReadsUTF16(t *testing.T) {
	private, _ := syncRepos(t)
	encode := func(order binary.ByteOrder, text string) string {
		var b bytes.Buffer
		if err := binary.Write(&b, order, utf16.Encode([]rune(text))); err != nil {
			t.Fatal(err)
		}
		return b.String()
	}
	files := map[string]string{
		"le-bom.txt": encode(binary.LittleEndian, "\ufeffone\r\nbuild-box-7\r\n"),
		"be-bom.txt": encode(binary.BigEndian, "\ufeffone\nbuild-box-7\n"),
		"le.txt":     encode(binary.LittleEndian, "one\nbuild-box-7\n"),
		"be.txt":     encode(binary.BigEndian, "one\nbuild-box-7\n"),
	}
	for name, body := range files {
		commit(t, private, name, body)
	}
	out := refused(t, private, "private name at le.txt:2 ")
	for name := range files {
		if !strings.Contains(out, "private name at "+name+":2 ") {
			t.Errorf("%s not found: %s", name, out)
		}
	}
}

func TestPublicSyncRefusesAListThatIsADirectory(t *testing.T) {
	private, _ := syncRepos(t)
	commit(t, private, "new.txt", "two\n")
	// main's tree has a scripts directory; renamed, it is a directory where the list's file should be.
	entry := strings.Replace(git(t, private, "ls-tree", "HEAD", "scripts"), "\tscripts", "\tprivate-names.txt", 1)
	mktree := exec.Command("git", "mktree")
	mktree.Dir, mktree.Env, mktree.Stdin = private, gitEnv(), strings.NewReader(entry+"\n")
	tree, err := mktree.Output()
	if err != nil {
		t.Fatal(err)
	}
	list := git(t, private, "commit-tree", strings.TrimSpace(string(tree)), "-m", "names")
	git(t, private, "push", "--quiet", "--force", "origin", list+":refs/heads/public-sync-names")
	refused(t, private, "cannot read private-names.txt")
}

// The list is read at every run, so a name added between staging and promotion stops the promotion.
func TestPublicSyncRechecksNamesBeforePromotion(t *testing.T) {
	private, public := syncRepos(t)
	before := git(t, public, "rev-parse", "main")
	commit(t, private, "new.txt", "ask build-box-9\n")
	stage(t, private, public, ".")
	privateNames(t, private, "build-box-9\n")
	t.Setenv("CHECK_RESULT", "success")
	if out, err := sync(t, private, ".", "origin/main", "--push"); err == nil || !strings.Contains(out, "private name at new.txt:1") {
		t.Fatalf("a name added after staging: %v: %s", err, out)
	}
	if got := git(t, public, "rev-parse", "main"); got != before {
		t.Fatalf("public main moved to %s", got)
	}
}

func TestPublicSyncRefusesWithoutAUsableList(t *testing.T) {
	for name, c := range map[string]struct{ list, want string }{
		"no branch":     {"", "If there is no such branch"},
		"no entries":    {"# only a comment\n\n", "private-names.txt lists nothing"},
		"bad regex":     {"ok-name\nre:build-box-7(\n", "private-names.txt line 2 is not a valid regular expression"},
		"matches empty": {"re:x*\n", "private-names.txt line 1 matches the empty string"},
		"not UTF-8":     {"\xff\xfe\n", "private-names.txt is not UTF-8"},
		"Re:":           {"ok-name\nRe:lab-[0-9]+\n", "private-names.txt line 2: write re: in lower case"},
		"comment after": {"re:build-box-[0-9] #[a-z]+\n", "private-names.txt line 1 has ' #'"},
	} {
		t.Run(name, func(t *testing.T) {
			private, _ := syncRepos(t)
			commit(t, private, "new.txt", "two\n")
			if c.list == "" {
				git(t, private, "push", "--quiet", "origin", ":refs/heads/public-sync-names")
			} else {
				privateNames(t, private, c.list)
			}
			refused(t, private, c.want)
		})
	}
}

// The refusal prints the .names-reviewed line that allows a mention; it pins the whole line, not the place.
func TestPublicSyncAllowsAReviewedMentionUntilItsLineChanges(t *testing.T) {
	private, public := syncRepos(t)
	commit(t, private, "a doc.md", "the example is build-box-7\n")
	out := refused(t, private, "private name at a doc.md:1")
	entry := regexp.MustCompile(`\.names-reviewed line is: (a doc\.md [0-9a-f]{64})`).FindStringSubmatch(out)
	if entry == nil {
		t.Fatalf("no line to add: %s", out)
	}
	commit(t, private, ".names-reviewed", "# reviewed\n"+entry[1]+"\n")
	commit(t, private, "a doc.md", "moved down\nthe example is build-box-7\n")
	promote(t, private, public, ".", stage(t, private, public, "."))
	commit(t, private, "a doc.md", "the example is still build-box-7\n")
	refused(t, private, "private name at a doc.md:1")
}

func TestPublicSyncScansTheReviewedFile(t *testing.T) {
	private, _ := syncRepos(t)
	// The entry is the hash of the comment above it, which would allow that line in any other file.
	line := "# build-box-7"
	commit(t, private, ".names-reviewed", fmt.Sprintf("%s\n.names-reviewed %x\n", line, sha256.Sum256([]byte(line))))
	refused(t, private, "private name at .names-reviewed:1")
}
