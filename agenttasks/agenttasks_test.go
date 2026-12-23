package agenttasks_test

import (
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sengirunners/potluck/agenttasks"
)

// Every adapter offered is well formed, and the default is one of them.
func TestAdapters(t *testing.T) {
	for _, n := range agenttasks.Names() {
		a, ok := agenttasks.Lookup(n)
		if !ok {
			t.Fatalf("%s listed but not found", n)
		}
		if err := a.Check(); err != nil {
			t.Error(err)
		}
	}
	if _, ok := agenttasks.Lookup(agenttasks.Default().Name); !ok {
		t.Fatal("the default adapter is not offered")
	}
	if _, ok := agenttasks.Lookup("nope"); ok {
		t.Fatal("found an adapter that is not offered")
	}
}

// A credential is one of the adapter's names, not empty, within 64 KiB;
// the refusal never shows the value.
func TestCheckSecret(t *testing.T) {
	a := agenttasks.Default()
	if err := a.CheckSecret(a.Secrets[0], "tok"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, value string }{
		{"OTHER_KEY", "tok-value"},
		{a.Secrets[0], ""},
		{a.Secrets[0], strings.Repeat("v", 64<<10)},
	} {
		err := a.CheckSecret(c.name, c.value)
		if err == nil {
			t.Fatalf("%s: accepted", c.name)
		}
		if c.value != "" && strings.Contains(err.Error(), c.value[:3]) {
			t.Fatalf("the refusal shows the value: %v", err)
		}
	}
}

// Entry exits ExitNotStarted, with the agent never run, when the credential
// did not arrive or the checkout is not there.
func TestEntryNotStarted(t *testing.T) {
	home := t.TempDir()
	secrets := t.TempDir()
	if err := os.WriteFile(filepath.Join(secrets, "TOKEN"), []byte("v"), 0o600); err != nil {
		t.Fatal(err)
	}
	ran := filepath.Join(home, "ran")
	for _, c := range []struct {
		what    string
		secrets string
	}{{"no secrets directory", ""}, {"no checkout", secrets}} {
		cmd := exec.Command("sh", "-c", agenttasks.Entry, "potluck-agent-task", "task", "missing-checkout", "0000", "TOKEN", "60", "touch", ran)
		cmd.Env = []string{"HOME=" + home, "PATH=" + os.Getenv("PATH"), "POTLUCK_SECRETS=" + c.secrets}
		err := cmd.Run()
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != agenttasks.ExitNotStarted {
			t.Errorf("%s: %v, want exit %d", c.what, err, agenttasks.ExitNotStarted)
		}
		if _, err := os.Stat(ran); err == nil {
			t.Fatalf("%s: the agent ran", c.what)
		}
	}
}

// Check refuses an adapter whose argv does not start with its binary, or
// whose credential name breaks the secrets door's rule.
func TestCheckRefuses(t *testing.T) {
	a := agenttasks.Default()
	b := a
	b.Argv = append([]string{"sh"}, a.Argv...)
	c := a
	c.Secrets = []string{"lower"}
	d := a
	d.Template = "nope"
	for _, x := range []agenttasks.Adapter{b, c, d} {
		if err := x.Check(); err == nil {
			t.Errorf("accepted %+v", x)
		}
	}
}

func TestCommandOptions(t *testing.T) {
	a := agenttasks.Default()
	model := "x; $(touch never) ' --help"
	argv, err := a.Command(model, "high")
	if err != nil {
		t.Fatal(err)
	}
	for _, arg := range []string{"--model=" + model, "--effort=high", "CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1", "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1"} {
		if !slices.Contains(argv, arg) {
			t.Fatalf("missing %q in %q", arg, argv)
		}
	}
	if argv[0] != "env" || slices.Contains(a.Argv, "--effort=high") {
		t.Fatalf("argv mutated or env missing: %q", argv)
	}
	a.ModelFlag = ""
	if _, err := a.Command("chosen", ""); err == nil || !strings.Contains(err.Error(), "--model is not supported") {
		t.Fatalf("unsupported model: %v", err)
	}
	a.EffortFlag = ""
	if _, err := a.Command("", "high"); err == nil {
		t.Fatal("unsupported effort accepted")
	}
}

func TestCheckOptionsAndEnvironment(t *testing.T) {
	for _, change := range []func(*agenttasks.Adapter){
		func(a *agenttasks.Adapter) { a.ModelFlag = "--model;bad" },
		func(a *agenttasks.Adapter) { a.Env = map[string]string{"BAD=NAME": "1"} },
		func(a *agenttasks.Adapter) { a.Env = map[string]string{a.Secrets[0]: "credential"} },
		func(a *agenttasks.Adapter) { a.Env = map[string]string{"SETTING": "nul\x00"} },
	} {
		a := agenttasks.Default()
		change(&a)
		if err := a.Check(); err == nil {
			t.Fatalf("accepted invalid adapter: %+v", a)
		}
	}
}

// Entry saves work only after stopping the agent and its ordinary descendants.
func TestEntrySalvagesStoppedTask(t *testing.T) {
	if _, err := exec.LookPath("timeout"); err != nil {
		t.Skip("GNU timeout is required by the agent image")
	}
	for _, why := range []string{"deadline", "TERM", "lost-TERM", "own124", "exited-with-child"} {
		t.Run(why, func(t *testing.T) {
			// A deadline that fires before the agent's TERM-ignoring child
			// exists proves nothing about descendants, so that run is repeated
			// with a longer deadline until the child was there.
			for deadline := 0.2; !runEntry(t, why, strconv.FormatFloat(deadline, 'f', -1, 64)); deadline *= 2 {
				if deadline > 3 {
					t.Fatal("the agent's child never started before the deadline")
				}
				t.Logf("the %gs deadline fired before the agent's child started; again with a longer one", deadline)
			}
		})
	}
}

// runEntry runs the entry once for TestEntrySalvagesStoppedTask's case why,
// with deadline as the limit for case deadline, and checks what it saved. It
// reports whether the agent's TERM-ignoring child had started, always true
// for the other cases.
func runEntry(t *testing.T, why, deadline string) bool {
	t.Helper()
	home, secrets := t.TempDir(), t.TempDir()
	repo, task := filepath.Join(home, "repo"), filepath.Join(home, "task")
	for _, dir := range []string{repo, task} {
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
	}
	git := func(args ...string) string {
		t.Helper()
		c := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %s: %v", args, out, err)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("commit", "--allow-empty", "-qm", "base")
	base := git("rev-parse", "HEAD")
	for path, data := range map[string]string{filepath.Join(secrets, "TOKEN"): "secret", filepath.Join(task, "prompt"): "task"} {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// The child ignores TERM and says ready once it does; the agent
	// waits for that, so TERM and exited-with-child always find such
	// a descendant; a deadline run reports whether it did.
	ready := filepath.Join(home, "ready")
	script := `echo saved > changed
sh -c 'trap "" TERM; echo ready > "$1"; exec sleep 30' child "$1" >/dev/null 2>&1 &
until [ -e "$1" ]; do sleep 0.01; done
sleep 30`
	wantCode, wantState, limit := 124, "timeout", deadline
	if why == "deadline" || why == "lost-TERM" {
		// The deadline can fire before the agent's shell runs a line
		// (a loaded runner), and then a change the agent writes is
		// absent or truncated, which the entry rightly saves as is. So
		// the change to salvage is in the worktree before the clock
		// starts, and the agent does not write it again. A lost-TERM
		// run stops before the agent starts, so it writes nothing either.
		script = strings.Replace(script, "echo saved > changed\n", "", 1)
		if err := os.WriteFile(filepath.Join(repo, "changed"), []byte("saved\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if why == "TERM" || why == "lost-TERM" {
		limit = "30"
	}
	if why == "own124" {
		script = "echo saved > changed; exit 124"
		wantState = "exited"
		limit = "30"
	}
	if why == "exited-with-child" {
		script = strings.Replace(script, "\nsleep 30", "\nexit 0", 1)
		wantState = "exited"
		wantCode = 0
		limit = "30"
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "sh", "-c", agenttasks.Entry, "task", task, repo, base, "TOKEN", limit, "sh", "-c", script, "agent", ready)
	cmd.Env = append(os.Environ(), "HOME="+home, "POTLUCK_SECRETS="+secrets)
	// A TERM the entry sends as timeout starts can be lost: the shell
	// it forked to exec timeout still holds the entry's trap. This
	// timeout loses any TERM in its first 0.3s, then runs the real one.
	starting := filepath.Join(home, "starting")
	if why == "lost-TERM" {
		real, err := exec.LookPath("timeout")
		if err != nil {
			t.Fatal(err)
		}
		bin := filepath.Join(home, "bin")
		fake := "#!/bin/sh\ntrap '' TERM\n: > '" + starting + "'\nsleep 0.3\ntrap - TERM\nexec '" + real + "' \"$@\"\n"
		if err := os.Mkdir(bin, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(bin, "timeout"), []byte(fake), 0700); err != nil {
			t.Fatal(err)
		}
		cmd.Env = append(cmd.Env, "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	}
	var out strings.Builder
	cmd.Stdout = &out
	cmd.Stderr = &out
	cmd.WaitDelay = time.Second
	// Every process the entry starts holds this pipe's write end, so
	// its read end sees EOF only once all of them are gone.
	alive, held, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer alive.Close()
	cmd.ExtraFiles = []*os.File{held}
	err = cmd.Start()
	held.Close()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	if why == "TERM" || why == "lost-TERM" {
		await := ready
		if why == "lost-TERM" {
			await = starting
		}
		until := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(await); err == nil {
				break
			}
			if time.Now().After(until) {
				t.Fatalf("%s never appeared", await)
			}
			time.Sleep(10 * time.Millisecond)
		}
		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
	}
	err = <-done
	got := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			t.Fatal(err)
		}
		got = ee.ExitCode()
	}
	if got != wantCode {
		t.Fatalf("exit %d want %d: %v\n%s", got, wantCode, err, out.String())
	}
	status, err := os.ReadFile(filepath.Join(task, agenttasks.OutDir, agenttasks.Status))
	if err != nil || strings.TrimSpace(string(status)) != wantState {
		t.Fatalf("status %q: %v", status, err)
	}
	bundle := filepath.Join(task, agenttasks.OutDir, agenttasks.Bundle)
	git("bundle", "verify", bundle)
	git("fetch", "--quiet", bundle, "HEAD:refs/test/result")
	if got := git("show", "refs/test/result:changed"); got != "saved" {
		t.Fatalf("saved change %q", got)
	}
	// The entry ended its descendants before it collected, so none
	// still holds the pipe. One that escaped holds it for 30s.
	if err := alive.SetReadDeadline(time.Now().Add(10 * time.Second)); err != nil {
		t.Fatal(err)
	}
	if n, err := alive.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("a descendant outlived collection: %v", err)
	}
	_, err = os.Stat(ready)
	return why != "deadline" || err == nil
}
