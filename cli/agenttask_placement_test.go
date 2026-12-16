package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/protocol"
)

// placementPool is a fake pool of two box bindings for agent-task's exact
// placement (zm-eakh.12.7.16.11). acquire answers each acquire; every call
// is recorded by route so a test can say what reached a box.
type placementPool struct {
	acquire func(target string, req computeapi.AcquireRunTargetRequest) (computeapi.RunTargetHandle, *api.Error)

	refuseRelease bool
	mu            sync.Mutex
	asks          []databaseCLIAsk
	released      []string
	inBox         []string // exec, spawn and secrets calls: anything of the task in a box
}

func (p *placementPool) handler(t *testing.T) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set(api.HeaderProtocol, api.Protocol)
		view := func(name string) computeapi.RunTargetView {
			caps := []string{protocol.CapBoxSecrets, protocol.CapVM, computeapi.EncodingBase64}
			return computeapi.RunTargetView{RunTarget: computeapi.RunTarget{Name: name, Kind: "box", Images: []string{refPin, agentPin}, TTLMaxS: 7200},
				HostClass: api.MachineTrusted,
				Describe: &computeapi.RunTargetDescribe{Kind: "box", Available: true, Verbs: []string{"spawn", "exec"}, Capabilities: caps, TTLMaxS: 7200,
					Size: &computeapi.RunTargetSize{Name: name, OS: "linux", CPU: 2, MemoryMB: 2048}}}
		}
		path := strings.TrimPrefix(r.URL.Path, "/v0/run_targets")
		p.mu.Lock()
		defer p.mu.Unlock()
		switch {
		case path == "":
			api.WriteJSON(w, 200, computeapi.RunTargetList{Targets: []computeapi.RunTargetView{view("vm-a"), view("vm-b")}})
		case strings.HasSuffix(path, "/acquire"):
			var req computeapi.AcquireRunTargetRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
				t.Error(err)
			}
			target := strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/acquire")
			p.asks = append(p.asks, databaseCLIAsk{target, req})
			h, err := p.acquire(target, req)
			if err != nil {
				api.WriteError(w, err)
				return
			}
			api.WriteJSON(w, 200, h)
		case strings.HasSuffix(path, "/release"):
			p.released = append(p.released, path)
			if p.refuseRelease {
				api.WriteError(w, api.Errorf(api.CodeForbidden, "test release refused"))
				return
			}
			api.WriteJSON(w, 200, computeapi.RunTargetHandle{State: "released"})
		case strings.HasSuffix(path, "/exec"), strings.HasSuffix(path, "/spawn"), strings.Contains(path, "/secrets"):
			p.inBox = append(p.inBox, path)
			api.WriteError(w, api.Errorf(api.CodeForbidden, "test box boundary"))
		case strings.HasSuffix(path, "/describe"), strings.Count(path, "/") == 1:
			api.WriteJSON(w, 200, view(strings.TrimSuffix(strings.TrimPrefix(path, "/"), "/describe")))
		default:
			api.WriteError(w, api.Errorf(api.CodeForbidden, "test boundary %s", r.URL.Path))
		}
	})
}

// run runs agent-task --json against the pool from a fresh checkout.
func (p *placementPool) run(t *testing.T, args ...string) (agentTaskResultJSON, string, error) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("CLAUDE_CODE_OAUTH_TOKEN", "tok-sekrit-123")
	t.Setenv("ANTHROPIC_API_KEY", "")
	repo := t.TempDir()
	if err := os.WriteFile(repo+"/README", []byte("fixture\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, a := range [][]string{{"init", "-q"}, {"add", "."}, {"-c", "user.name=test", "-c", "user.email=test@example.com", "commit", "-qm", "fixture"}} {
		cmd := exec.Command("git", a...)
		cmd.Dir = repo
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git: %v %s", err, out)
		}
	}
	t.Chdir(repo)
	c := client.WithHandler(p.handler(t))
	c.Project, c.ProjectFrom = "pool", "flag"
	cfg, err := config.LoadFrom(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var stdout, stderr bytes.Buffer
	asJSON := true
	root := &cobra.Command{Use: "example", SilenceErrors: true, SilenceUsage: true}
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.AddCommand(Commands(Host{Prefix: "example", JSON: func() bool { return asJSON },
		Client: func() (*client.Client, *config.Config, error) { return c, cfg, nil },
		Stdin:  strings.NewReader("test task"), Stdout: &stdout, Stderr: &stderr})...)
	root.SetArgs(append([]string{"agent-task", "--prompt-file", "-", "--timeout", "2m"}, args...))
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	err = root.ExecuteContext(ctx)
	var res agentTaskResultJSON
	if stdout.Len() > 0 {
		if jerr := json.Unmarshal(stdout.Bytes(), &res); jerr != nil {
			t.Fatalf("--json: %v\n%s", jerr, stdout.String())
		}
	}
	out := stdout.String() + stderr.String()
	if strings.Contains(out, "sekrit") || err != nil && strings.Contains(err.Error(), "sekrit") {
		t.Fatalf("the credential shows:\n%s", out)
	}
	return res, out, err
}

var (
	placeDigest = "sha256:" + strings.Repeat("0", 63) + "2" // agentPin's
	otherDigest = "sha256:" + strings.Repeat("f", 64)
)

// placementResult reads agent-task --json's placement receipt.
func placementResult(t *testing.T, out string) *computeapi.BoxPlacementReceipt {
	t.Helper()
	i := strings.Index(out, "{")
	if i < 0 {
		return nil
	}
	var r struct {
		Placement *computeapi.BoxPlacementReceipt `json:"placement"`
	}
	if err := json.NewDecoder(strings.NewReader(out[i:])).Decode(&r); err != nil {
		t.Fatal(err)
	}
	return r.Placement
}

// agent-task --image-digest and --vm ask the acquire for exactly that
// placement and check its receipt before anything of the task enters the
// box: a missing receipt (an older daemon), another digest or no VM ends
// the box, --keep or not, with no push, prompt, credential or spawn; a
// receipt that proves the placement lets the task go on, and --json
// carries it. Without the flags the acquire is as before: no placement,
// no receipt asked for.
func TestAgentTaskPlacementReceipt(t *testing.T) {
	good := func(_ string, req computeapi.AcquireRunTargetRequest) *computeapi.BoxPlacementReceipt {
		return &computeapi.BoxPlacementReceipt{ImageDigest: placeDigest, VM: true}
	}
	for _, tc := range []struct {
		name    string
		args    []string
		receipt func(string, computeapi.AcquireRunTargetRequest) *computeapi.BoxPlacementReceipt
		want    *computeapi.BoxPlacement
		refused string // in the error when the receipt fails
	}{
		{name: "ordinary caller", receipt: func(string, computeapi.AcquireRunTargetRequest) *computeapi.BoxPlacementReceipt { return nil }},
		{name: "checked", args: []string{"--image-digest", placeDigest, "--vm"}, receipt: good,
			want: &computeapi.BoxPlacement{ImageDigest: placeDigest, VM: true}},
		{name: "vm only", args: []string{"--vm"}, receipt: good, want: &computeapi.BoxPlacement{VM: true}},
		{name: "older daemon", args: []string{"--image-digest", placeDigest, "--vm"},
			receipt: func(string, computeapi.AcquireRunTargetRequest) *computeapi.BoxPlacementReceipt { return nil },
			want:    &computeapi.BoxPlacement{ImageDigest: placeDigest, VM: true}, refused: "no placement receipt"},
		{name: "older daemon keep", args: []string{"--image-digest", placeDigest, "--keep"},
			receipt: func(string, computeapi.AcquireRunTargetRequest) *computeapi.BoxPlacementReceipt { return nil },
			want:    &computeapi.BoxPlacement{ImageDigest: placeDigest}, refused: "no placement receipt"},
		{name: "digest drift", args: []string{"--image-digest", placeDigest, "--vm"},
			receipt: func(string, computeapi.AcquireRunTargetRequest) *computeapi.BoxPlacementReceipt {
				return &computeapi.BoxPlacementReceipt{ImageDigest: otherDigest, VM: true}
			},
			want: &computeapi.BoxPlacement{ImageDigest: placeDigest, VM: true}, refused: "not the required image"},
		{name: "no digest booted", args: []string{"--image-digest", placeDigest},
			receipt: func(string, computeapi.AcquireRunTargetRequest) *computeapi.BoxPlacementReceipt {
				return &computeapi.BoxPlacementReceipt{VM: true}
			},
			want: &computeapi.BoxPlacement{ImageDigest: placeDigest}, refused: "booted no digest"},
		{name: "not a vm", args: []string{"--vm", "--keep"},
			receipt: func(string, computeapi.AcquireRunTargetRequest) *computeapi.BoxPlacementReceipt {
				return &computeapi.BoxPlacementReceipt{ImageDigest: placeDigest}
			},
			want: &computeapi.BoxPlacement{VM: true}, refused: "does not report a VM"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &placementPool{acquire: func(target string, req computeapi.AcquireRunTargetRequest) (computeapi.RunTargetHandle, *api.Error) {
				return computeapi.RunTargetHandle{Handle: "box:" + target + "/sb1", Target: target, State: "ready", Placement: tc.receipt(target, req)}, nil
			}}
			res, out, err := p.run(t, tc.args...)
			if len(p.asks) != 1 {
				t.Fatalf("acquires %+v\n%s", p.asks, out)
			}
			got := p.asks[0].request.Placement
			if (got == nil) != (tc.want == nil) || got != nil && *got != *tc.want {
				t.Fatalf("acquire placement %+v, want %+v", got, tc.want)
			}
			if len(p.released) != 1 {
				t.Fatalf("released %v (every box ends: --keep only keeps one that passed)\n%s", p.released, out)
			}
			if tc.refused != "" {
				if err == nil || !strings.Contains(out, tc.refused) || res.ErrorCode != "placement" || !res.Released || res.Kept {
					t.Fatalf("err %v code %q released %v kept %v\n%s", err, res.ErrorCode, res.Released, res.Kept, out)
				}
				if len(p.inBox) != 0 {
					t.Fatalf("the task reached an unplaced box: %v", p.inBox)
				}
				if rc := tc.receipt("", computeapi.AcquireRunTargetRequest{}); rc != nil && placementResult(t, out) == nil {
					t.Fatalf("--json lost the failed receipt\n%s", out)
				}
				return
			}
			// Passed: the task went on to the box (the fake refuses there).
			if len(p.inBox) == 0 || !strings.Contains(out, "test box boundary") {
				t.Fatalf("the task never reached the box: %v %v\n%s", err, p.inBox, out)
			}
			rc := placementResult(t, out)
			if tc.want == nil {
				if rc != nil {
					t.Fatalf("an ordinary task's --json carries a placement: %+v", rc)
				}
				return
			}
			if rc == nil || rc.ImageDigest != placeDigest || !rc.VM {
				t.Fatalf("--json placement %+v\n%s", rc, out)
			}
		})
	}
}

// A binding that cannot meet the placement refuses it before recording
// anything (RefusedPlacement): agent-task passes to the next binding with
// the same request id and takes the one that can; when none can, it fails
// with nothing made, released or sent into a box.
func TestAgentTaskPlacementRefusedBinding(t *testing.T) {
	refuse := api.Errorf(api.CodeBadRequest, "run target cannot boot image").WithData(computeapi.AcquireRefused{Reason: computeapi.RefusedPlacement})
	t.Run("next binding", func(t *testing.T) {
		p := &placementPool{acquire: func(target string, req computeapi.AcquireRunTargetRequest) (computeapi.RunTargetHandle, *api.Error) {
			if target == "vm-a" {
				return computeapi.RunTargetHandle{}, refuse
			}
			return computeapi.RunTargetHandle{Handle: "box:" + target + "/sb1", Target: target, State: "ready",
				Placement: &computeapi.BoxPlacementReceipt{ImageDigest: req.Placement.ImageDigest, VM: true}}, nil
		}}
		_, out, _ := p.run(t, "--image-digest", placeDigest, "--vm")
		if len(p.asks) != 2 || p.asks[0].request.RequestID != p.asks[1].request.RequestID || p.asks[1].target != "vm-b" {
			t.Fatalf("asks %+v", p.asks)
		}
		if len(p.inBox) == 0 || len(p.released) != 1 || !strings.Contains(p.released[0], "vm-b") {
			t.Fatalf("in box %v released %v\n%s", p.inBox, p.released, out)
		}
	})
	for _, tc := range []struct {
		name  string
		args  []string
		count int
	}{
		{"none", []string{"--no-base"}, 2},
		// The default push-base path retries the final binding without its hint.
		{"none with base retry", nil, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &placementPool{acquire: func(string, computeapi.AcquireRunTargetRequest) (computeapi.RunTargetHandle, *api.Error) {
				return computeapi.RunTargetHandle{}, refuse
			}}
			res, out, err := p.run(t, append([]string{"--image-digest", placeDigest}, tc.args...)...)
			if err == nil || len(p.asks) != tc.count || len(p.released) != 0 || len(p.inBox) != 0 || res.Released || res.Handle != "" {
				t.Fatalf("err %v asks %d released %v in box %v res %+v\n%s", err, len(p.asks), p.released, p.inBox, res, out)
			}
			for _, a := range p.asks {
				if a.request.Placement == nil || a.request.Placement.ImageDigest != placeDigest || a.request.RequestID != p.asks[0].request.RequestID {
					t.Fatalf("placement or request id changed: %+v", p.asks)
				}
			}
		})
	}
}

// A malformed digest, or a placement with a database recipe or dependency
// layers (which the daemon does not take), is refused before a prompt or a
// credential is read and before anything is asked of the pool.
func TestAgentTaskPlacementUnsupported(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"--image-digest="}, "sha256:<64 lowercase hex>"},
		{[]string{"--vm", "--image-digest", ""}, "sha256:<64 lowercase hex>"},
		{[]string{"--image-digest", "sha256:ABC"}, "sha256:<64 lowercase hex>"},
		{[]string{"--image-digest", "md5:" + strings.Repeat("0", 32)}, "sha256:<64 lowercase hex>"},
		{[]string{"--vm", "--database", "example-db"}, "not taken with --database"},
		{[]string{"--image-digest", placeDigest, "--deps", "npm"}, "not taken with --deps"},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			p := &placementPool{acquire: func(string, computeapi.AcquireRunTargetRequest) (computeapi.RunTargetHandle, *api.Error) {
				t.Error("acquired")
				return computeapi.RunTargetHandle{}, api.Errorf(api.CodeForbidden, "no")
			}}
			_, out, err := p.run(t, tc.args...)
			if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "nothing was placed") || len(p.asks) != 0 {
				t.Fatalf("err %v asks %d\n%s", err, len(p.asks), out)
			}
		})
	}
}

func TestAgentTaskPlacementReleaseRefused(t *testing.T) {
	p := &placementPool{refuseRelease: true, acquire: func(target string, req computeapi.AcquireRunTargetRequest) (computeapi.RunTargetHandle, *api.Error) {
		return computeapi.RunTargetHandle{Handle: "box:" + target + "/sb1", Target: target, State: "ready"}, nil
	}}
	res, out, err := p.run(t, "--vm", "--keep")
	if err == nil || res.ErrorCode != "placement" || res.Released || res.Kept || !strings.Contains(out, "it ends at its lease") || len(p.inBox) != 0 || len(p.released) != 1 {
		t.Fatalf("err %v result %+v in box %v releases %v\n%s", err, res, p.inBox, p.released, out)
	}
}

// A task that never started leaves no --stdout-file behind, with or without
// a box, so the same path can be used again.
// A task that waits for room says first that the secret grant is checked
// only after the wait.
func TestAgentTaskNotStartedLeavesNoStdoutFile(t *testing.T) {
	fakeRoomClock(t)
	full := &placementPool{acquire: func(string, computeapi.AcquireRunTargetRequest) (computeapi.RunTargetHandle, *api.Error) {
		return computeapi.RunTargetHandle{}, noRoomOn("vm-a")
	}}
	path := filepath.Join(t.TempDir(), "stdout")
	_, out, err := full.run(t, "--wait", "1m", "--stdout-file", path)
	if err == nil {
		t.Fatalf("a full pool ended well\n%s", out)
	}
	if _, serr := os.Stat(path); !os.IsNotExist(serr) {
		t.Fatalf("--stdout-file after no box: %v\n%s", serr, out)
	}
	note := strings.Index(out, "secret grant is checked only once a sandbox is made")
	if first := strings.Index(out, "has no room"); note < 0 || first < 0 || note > first {
		t.Fatalf("the grant note is not said before the wait's first line:\n%s", out)
	}

	got := &placementPool{acquire: func(target string, _ computeapi.AcquireRunTargetRequest) (computeapi.RunTargetHandle, *api.Error) {
		return computeapi.RunTargetHandle{Handle: "box:" + target + "/sb1", Target: target, State: "ready"}, nil
	}}
	path = filepath.Join(t.TempDir(), "stdout")
	if _, out, _ = got.run(t, "--stdout-file", path); len(got.inBox) == 0 {
		t.Fatalf("the task never reached the box\n%s", out)
	}
	if _, serr := os.Stat(path); !os.IsNotExist(serr) {
		t.Fatalf("--stdout-file of a task its box refused: %v", serr)
	}
	if strings.Contains(out, "secret grant is checked") {
		t.Fatalf("the grant note is said without a wait:\n%s", out)
	}
}

// Giving up removes the empty file this run made, and nothing else: not
// what it wrote, and not a file that took its path during the wait.
func TestTaskOutputDiscard(t *testing.T) {
	open := func() (*taskOutput, string) {
		path := filepath.Join(t.TempDir(), "stdout")
		w, err := openTaskOutput(path)
		if err != nil {
			t.Fatal(err)
		}
		return w, path
	}
	w, path := open()
	w.discard()
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("its own empty file: %v", err)
	}
	w, path = open()
	_, _ = w.Write([]byte("kept"))
	w.discard()
	if b, _ := os.ReadFile(path); string(b) != "kept" {
		t.Fatalf("what it wrote: %q", b)
	}
	w, path = open()
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	w.discard()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("another file at its path: %v", err)
	}
}
