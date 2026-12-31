package cli

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sengirunners/potluck/issuers"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/secrets"
)

// testLeaseBackend, when set, is registered on every daemon startNode makes,
// as a program that embeds Potluck would.
var testLeaseBackend issuers.LeaseBackend

// leaseFake leases fakeClaude's token and records what it was asked; with
// fail set it leases nothing and answers that.
type leaseFake struct {
	mu       sync.Mutex
	asked    []issuers.LeaseRequest
	released int
	fail     error
}

func (f *leaseFake) Lease(_ context.Context, req issuers.LeaseRequest) (issuers.LeaseCredential, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, req)
	if f.fail != nil {
		return issuers.LeaseCredential{}, f.fail
	}
	return issuers.LeaseCredential{Name: "CLAUDE_CODE_OAUTH_TOKEN", Value: secrets.NewValue("tok-sekrit-123"), LeaseID: "lease-" + strings.Repeat("x", len(f.asked))}, nil
}

func (f *leaseFake) Release(context.Context, string) error {
	f.mu.Lock()
	f.released++
	f.mu.Unlock()
	return nil
}

func (f *leaseFake) count() (asked, released int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.asked), f.released
}

// agent-task --lease asks the pool for the credential and sends none: the
// agent reads the leased value on descriptor 3 as it reads a sent one. A pool
// with no lease backend refuses it before the agent starts and releases the
// sandbox; --lease takes no --secret-file; and without --lease the task
// sends its own credential exactly as before, whatever backend the pool has.
func TestAgentTaskLease(t *testing.T) {
	sysPath := os.Getenv("PATH")
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "")
	t.Setenv("ANTHROPIC_API_KEY", "")
	fake := t.TempDir()
	if err := os.WriteFile(filepath.Join(fake, "claude"), []byte(fakeClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	repo, _ := filepath.EvalSymlinks(t.TempDir())
	if err := os.WriteFile(filepath.Join(repo, "README"), []byte("fixture\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"init", "-q"}, {"add", "."}, {"commit", "-q", "-m", "fixture"}} {
		cmd := exec.Command("git", append([]string{"-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %s %v", args, out, err)
		}
	}
	t.Chdir(repo)
	prompt := filepath.Join(t.TempDir(), "prompt")
	if err := os.WriteFile(prompt, []byte("fail after writing this\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	tok := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(tok, []byte("tok-sekrit-123\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lease := func(t *testing.T, m *machine, args ...string) (agentTaskResultJSON, string, string, int) {
		t.Helper()
		// Each pool here names its first sandbox alike: drop the earlier task's ref.
		if refs, err := exec.Command("git", "for-each-ref", "--format=%(refname)", AgentTaskRefs).Output(); err == nil {
			for _, ref := range strings.Fields(string(refs)) {
				if out, err := exec.Command("git", "update-ref", "-d", ref).CombinedOutput(); err != nil {
					t.Fatalf("%s %v", out, err)
				}
			}
		}
		t.Setenv("PATH", fake+string(os.PathListSeparator)+sysPath)
		o, e, code := m.run(t, append([]string{"--json", "agent-task", "claude", "--image", "ref-image", "--prompt-file", prompt, "--timeout", "2m"}, args...)...)
		var r agentTaskResultJSON
		if err := json.Unmarshal([]byte(o), &r); err != nil {
			t.Fatalf("exit %d: %v\n%s\n%s", code, err, o, e)
		}
		if strings.Contains(o+e, "sekrit") {
			t.Fatalf("the credential shows:\n%s\n%s", o, e)
		}
		return r, o, e, code
	}

	t.Run("no lease backend on the pool", func(t *testing.T) {
		m := onePoolMachine(t, refPin, agentPin)
		m.ok(t, "secrets", "grant", "add", "--name", "CLAUDE_CODE_OAUTH_TOKEN", "--role", "owner", "--scope", "box")
		r, _, _, code := lease(t, m, "--lease")
		if code == 0 || r.State != "failed" || !r.Released || r.Exit != nil || r.Diagnostic != "credential_delivery_failed" || r.ErrorCode != "not_implemented" ||
			!strings.Contains(r.Error, "no provider-lease backend on this pool") {
			t.Fatalf("exit %d %+v", code, r)
		}
	})

	t.Run("a backend leases it", func(t *testing.T) {
		be := &leaseFake{}
		testLeaseBackend = be
		t.Cleanup(func() { testLeaseBackend = nil })
		m := onePoolMachine(t, refPin, agentPin)
		m.ok(t, "secrets", "grant", "add", "--kind", "provider-lease", "--name", "CLAUDE_CODE_OAUTH_TOKEN", "--role", "owner",
			"--scope", "box", "--ceiling", `{"providers":["claude"]}`)

		// Nothing is read or sent from here.
		if _, e, code := m.run(t, "agent-task", "claude", "--lease", "--secret-file", tok, "--prompt-file", prompt); code == 0 || !strings.Contains(e, "--lease asks the pool") {
			t.Fatalf("--lease with --secret-file: exit %d\n%s", code, e)
		}
		if asked, _ := be.count(); asked != 0 {
			t.Fatalf("asked %d", asked)
		}

		r, _, _, code := lease(t, m, "--lease", "--model", "claude-opus-5-5")
		if code != 3 || r.State != "exited" || r.Exit == nil || *r.Exit != 3 || !r.Released || r.Commits != 2 {
			t.Fatalf("exit %d %+v", code, r)
		}
		be.mu.Lock()
		asked := append([]issuers.LeaseRequest(nil), be.asked...)
		be.mu.Unlock()
		if len(asked) != 1 || asked[0].Provider != "claude" || asked[0].Model != "claude-opus-5-5" || asked[0].HostClass != "trusted" {
			t.Fatalf("the backend was asked %+v", asked)
		}
		// The sandbox ended, so its lease was released.
		for end := 0; end < 100; end++ {
			if _, rel := be.count(); rel > 0 {
				break
			}
			time.Sleep(20 * time.Millisecond)
		}
		if _, rel := be.count(); rel != 1 {
			t.Fatalf("released %d leases", rel)
		}
	})

	// A pool whose program supplies leases but has no lease grant: a task
	// that sends its own credential works as it always did, and the backend
	// is never asked.
	t.Run("a backend and no lease grant", func(t *testing.T) {
		be := &leaseFake{}
		testLeaseBackend = be
		t.Cleanup(func() { testLeaseBackend = nil })
		m := onePoolMachine(t, refPin, agentPin)
		m.ok(t, "secrets", "grant", "add", "--name", "CLAUDE_CODE_OAUTH_TOKEN", "--role", "owner", "--scope", "sandbox")
		r, _, _, code := lease(t, m, "--secret-file", tok)
		if code != 3 || r.State != "exited" || r.Commits != 2 {
			t.Fatalf("sent credential: exit %d %+v", code, r)
		}
		if n, _ := be.count(); n != 0 {
			t.Fatalf("a task with no --lease asked the backend (%d)", n)
		}
	})

	// A backend's refusal keeps its code and ends the task at once; a backend
	// that cannot be reached is waited for as the pool is. Either way no agent
	// was started, so the sandbox is released, not kept.
	for _, tc := range []struct {
		name, code string
		fail       error
		waited     bool
	}{
		{"a backend that refuses", "forbidden", api.Errorf(api.CodeForbidden, "no seat for this holder"), false},
		{"a backend that cannot be reached", "unavailable", errors.New("the lease service does not answer"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fakeRoomClock(t)
			be := &leaseFake{fail: tc.fail}
			testLeaseBackend = be
			t.Cleanup(func() { testLeaseBackend = nil })
			m := onePoolMachine(t, refPin, agentPin)
			m.ok(t, "secrets", "grant", "add", "--kind", "provider-lease", "--name", "CLAUDE_CODE_OAUTH_TOKEN", "--role", "owner",
				"--scope", "box", "--ceiling", `{"providers":["claude"]}`)
			r, _, e, code := lease(t, m, "--lease")
			asked, _ := be.count()
			if code == 0 || r.State != "failed" || !r.Released || r.Kept || r.Exit != nil || len(r.Missing) != 0 || r.ErrorCode != tc.code ||
				r.Diagnostic != "credential_delivery_failed" || strings.Contains(e, "the pool does not answer") != tc.waited || (asked > 1) != tc.waited {
				t.Fatalf("exit %d, asked %d times %+v\n%s", code, asked, r, e)
			}
		})
	}
}
