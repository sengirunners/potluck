package cli

import (
	"crypto/rand"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// Packing happens after acquire so the box can supply its base. A packing
// refusal must still release the acquired box for both one-shot commands.
func TestJobReleasesBoxWhenBundleTooLarge(t *testing.T) {
	m := onePoolMachine(t, refPin)
	repo := t.TempDir()
	data := make([]byte, 2<<20)
	if _, err := rand.Read(data); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, "blob"), data, 0600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"commit", "-qm", "fixture"}} {
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %s: %v", out, err)
		}
	}
	t.Chdir(repo)
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "fixture-token")
	for _, command := range []string{"run", "agent-task"} {
		t.Run(command, func(t *testing.T) {
			args := []string{"--json", command, "--image", "ref-image", "--max-mib", "1", "--timeout", "2m"}
			if command == "run" {
				args = append(args, "--", "true")
			} else {
				args = append(args, "--prompt-file", "-")
			}
			out, stderr, code := m.runIn(t, "do nothing", args...)
			var result struct {
				State, Error, Handle string
				Released             bool
			}
			if err := json.Unmarshal([]byte(out), &result); err != nil || code == 0 || result.Handle == "" || result.State != "failed" || !result.Released || !strings.Contains(result.Error, "over 1.0 MiB") {
				t.Fatalf("exit %d, result %+v, parse %v\n%s\n%s", code, result, err, out, stderr)
			}
		})
	}
}

// run --against sends the branch the command compares with. An agent task,
// whose commits come back on top of the box's HEAD, has no such flag.
func TestRunAgainstARemoteBranch(t *testing.T) {
	m := onePoolMachine(t, refPin)
	repo := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %s: %v", out, err)
		}
	}
	file := func(name string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(repo, name), []byte(name), 0600); err != nil {
			t.Fatal(err)
		}
	}
	git("init", "-q")
	file("both")
	git("add", ".")
	git("commit", "-qm", "both")
	git("update-ref", "refs/remotes/origin/main", "HEAD")
	file("mine")
	git("add", ".")
	git("commit", "-qm", "mine")
	file("both.new")
	t.Chdir(repo)
	out, stderr, code := m.runIn(t, "", "run", "--image", "ref-image", "--timeout", "2m", "--dirty", "--include-untracked", "--against", "origin/main", "--", "git", "diff", "--name-only", "origin/main...")
	if code != 0 || out != "both.new\nmine\n" {
		t.Fatalf("exit %d, %q\n%s", code, out, stderr)
	}
	if _, stderr, code := m.runIn(t, "x", "agent-task", "--prompt-file", "-", "--against", "origin/main"); code == 0 || !strings.Contains(stderr, "unknown flag: --against") {
		t.Fatalf("agent-task --against: exit %d\n%s", code, stderr)
	}
}
