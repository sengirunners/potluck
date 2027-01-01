package cli

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// The reference driver runs this executable in the pushed checkout. No provider
// runs, and the machine has no sandbox credential grant.
const fakeTaskCodex = `#!/bin/sh
set -eu
test "$1" = exec
test -z "${OPENAI_API_KEY+x}${CODEX_API_KEY+x}"
test -d "$CODEX_HOME"
test ! -e "$CODEX_HOME/auth.json"
case "$CODEX_HOME/" in "$PWD/"*|*/inherited-codex/) exit 11 ;; esac
case " $* " in *" --sandbox workspace-write "*|*" --sandbox=workspace-write "*) ;; *) exit 12 ;; esac
case "$*" in *'approval_policy="never"'*) ;; *) exit 18 ;; esac
case " $* " in *" --ephemeral "*) ;; *) exit 13 ;; esac
case " $* " in *" --ignore-user-config "*) ;; *) exit 14 ;; esac
case " $* " in *" --model fixture "*|*" --model=fixture "*) ;; *) exit 15 ;; esac
case "$*" in *"http://127.0.0.1:11434/v1"*) ;; *) exit 16 ;; esac
case "$*" in *fixture-input*) exit 17 ;; esac
cat > from-codex.txt
if grep -q fail from-codex.txt; then exit 3; fi
if grep -q wait from-codex.txt; then sleep 30; fi
`

func TestAgentTaskCodex(t *testing.T) {
	m := onePoolMachine(t, refPin)
	t.Chdir(t.TempDir())
	git := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s: %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	if err := os.WriteFile("README", []byte("fixture\n"), 0644); err != nil {
		t.Fatal(err)
	}
	git("add", "README")
	git("commit", "-q", "-m", "fixture")
	base := git("rev-parse", "HEAD")
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "codex"), []byte(fakeTaskCodex), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CODEX_HOME", filepath.Join(t.TempDir(), "inherited-codex"))
	t.Setenv("OPENAI_API_KEY", "unused-fixture-key")
	t.Setenv("CODEX_API_KEY", "unused-fixture-key")

	args := []string{"agent-task", "codex", "--image", "ref-image", "--prompt-file", "-"}
	local := []string{"--local-provider", "responses", "--model", "fixture"}
	for _, tc := range []struct {
		name, reason string
		flags        []string
	}{
		{"missing provider", "local-provider", []string{"--model", "fixture"}},
		{"unknown provider", "local-provider", []string{"--local-provider", "remote", "--model", "fixture"}},
		{"missing model", "model", []string{"--local-provider", "responses"}},
		{"secret name", "secret", append(local, "--secret-name", "OPENAI_API_KEY")},
		{"secret file", "secret", append(local, "--secret-file", "unused")},
		{"effort", "effort", append(local, "--effort", "high")},
		{"proxy", "proxy", append(local, "--cooperative-proxy", "development")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, e, code := m.runIn(t, "fixture-input", append(args, tc.flags...)...)
			if code == 0 || !strings.Contains(e, tc.reason) || !strings.Contains(e, "nothing was placed") {
				t.Fatalf("exit %d: %s", code, e)
			}
		})
	}
	for _, tc := range []struct {
		reason string
		flags  []string
	}{
		{"image", []string{"codex", "--local-provider", "responses", "--model", "fixture"}},
		{"database", []string{"codex", "--local-provider", "responses", "--model", "fixture", "--database", "sample"}},
		{"local-provider", []string{"claude", "--local-provider", "responses"}},
	} {
		_, e, code := m.run(t, append([]string{"agent-task"}, tc.flags...)...)
		if code == 0 || !strings.Contains(e, tc.reason) {
			t.Fatalf("%v: exit %d: %s", tc.flags, code, e)
		}
	}
	if out := m.ok(t, "--json", "sandbox", "ls"); strings.Contains(out, "solo-") {
		t.Fatalf("invalid options placed a sandbox: %s", out)
	}

	for _, tc := range []struct {
		state, timeout, prompt string
		code                   int
	}{
		{"exited", "2m", "fixture-input", 0},
		{"timeout", "1s", "fixture-input wait", 124},
	} {
		t.Run(tc.state, func(t *testing.T) {
			flags := append(append(args, local...), "--json", "--timeout", tc.timeout)
			out, e, code := m.runIn(t, tc.prompt+"\n", flags...)
			var r agentTaskResultJSON
			if err := json.Unmarshal([]byte(out), &r); err != nil || code != tc.code || r.State != tc.state ||
				!r.Released || r.Kept || r.Commits != 1 || r.Commit != base || !strings.HasPrefix(r.Ref, AgentTaskRefs) {
				t.Fatalf("exit %d: %+v %v\n%s\n%s", code, r, err, out, e)
			}
			if _, sent := r.StartDetails["secrets"]; sent || strings.Contains(out+e, "unused-fixture-key") {
				t.Fatal("local provider used or exposed a credential")
			}
			if got := git("show", r.Ref+":from-codex.txt"); got != tc.prompt {
				t.Fatalf("recovered %q, want %q", got, tc.prompt)
			}
			if git("rev-parse", "HEAD") != base || git("status", "--porcelain") != "" {
				t.Fatal("agent task changed the caller's checkout")
			}
		})
	}

	t.Run("collection", func(t *testing.T) {
		testAgentCollectionFailure(t, m, append(args, local...))
	})
}
