package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/sengirunners/potluck/agenttasks"
	"github.com/sengirunners/potluck/boxcp"
	"github.com/sengirunners/potluck/boxpush"
)

type taskChanges struct {
	ref     string
	commits int
	state   string
}

// bringBack copies the task's out directory from the box and fetches its
// bundle into AgentTaskRefs+<box id> in b's checkout, with hooks off and
// objects checked: answers the ref and how many commits it holds past the
// pushed commit ("" and 0 when the agent made none). With an error it answers
// what it had read: the state, once the task's status came, and the ref, once
// the commits are in it.
func bringBack(ctx context.Context, boxExec boxpush.ExecFunc, bx acquiredBox, b *boxpush.Source) (taskChanges, error) {
	tmp, err := os.MkdirTemp("", "potluck-agent-task-*")
	if err != nil {
		return taskChanges{}, err
	}
	defer os.RemoveAll(tmp)
	local := filepath.Join(tmp, agenttasks.OutDir)
	if _, err := boxcp.Download(ctx, boxExec, agentTaskDir(bx.key)+"/"+agenttasks.OutDir, local, boxcp.Options{}); err != nil {
		return taskChanges{}, fmt.Errorf("copy the agent's commits back: %w", err)
	}
	statusPath := filepath.Join(local, agenttasks.Status)
	fi, err := os.Lstat(statusPath)
	if err != nil {
		return taskChanges{}, fmt.Errorf("read the task's completion status: %w", err)
	}
	if !fi.Mode().IsRegular() {
		return taskChanges{}, errors.New("the task's completion status is not a regular file")
	}
	f, err := os.Open(statusPath)
	if err != nil {
		return taskChanges{}, fmt.Errorf("read the task's completion status: %w", err)
	}
	status, err := io.ReadAll(io.LimitReader(f, 32))
	_ = f.Close()
	if err != nil {
		return taskChanges{}, fmt.Errorf("read the task's completion status: %w", err)
	}
	state := strings.TrimSpace(string(status))
	if state != "exited" && state != "timeout" {
		return taskChanges{}, fmt.Errorf("the task returned invalid completion status %q", state)
	}
	got := taskChanges{state: state}
	if _, err := os.Stat(filepath.Join(local, agenttasks.NoChanges)); err == nil {
		return got, nil
	}
	// The bundle is the box's data: a regular file git checks as a bundle
	// before fetching it. A directory there would be fetched as a repository
	// the box built (its config read), so it is refused.
	bundle := filepath.Join(local, agenttasks.Bundle)
	if fi, err := os.Lstat(bundle); err != nil {
		return got, errors.New("the sandbox sent back no bundle of the agent's commits (its lines above say why)")
	} else if !fi.Mode().IsRegular() {
		return got, fmt.Errorf("the sandbox sent back a %s as the bundle of the agent's commits, not a file: refused", fi.Mode().Type())
	}
	ref := AgentTaskRefs + bx.id
	git := func(args ...string) (string, error) {
		cmd := exec.CommandContext(ctx, "git", append([]string{"-C", b.Repo, "-c", "core.hooksPath=/dev/null", "-c", "fetch.fsckObjects=true"}, args...)...)
		cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("git %s: %v: %s", args[0], err, strings.TrimSpace(stderr.String()))
		}
		return strings.TrimSpace(string(out)), nil
	}
	if _, err := git("bundle", "verify", "--quiet", bundle); err != nil {
		return got, fmt.Errorf("the sandbox's bundle of the agent's commits is not one git takes: %w", err)
	}
	if _, err := git("fetch", "--quiet", "--no-tags", "--no-write-fetch-head", bundle, agenttasks.BundleRef+":"+ref); err != nil {
		return got, fmt.Errorf("fetch the agent's commits: %w", err)
	}
	got.ref = ref
	n, err := git("rev-list", "--count", b.Head+".."+ref)
	if err != nil {
		return got, err
	}
	count, err := strconv.Atoi(n)
	if err != nil {
		return got, fmt.Errorf("count the commits at %s: git rev-list answered %q", ref, n)
	}
	got.commits = count
	return got, nil
}

// missing is what of the agent's work did not come back from a sandbox that
// is kept, was not seen to end, and in which the agent may have started (the
// spawn was sent; back: its out directory came back): "exit", how it ended and
// the rest of its output, and "commits". Both are still in the sandbox until
// its lease ends, unless the agent is at work yet.
func (r agentTaskResult) missing(started, back bool) []string {
	if !r.Kept || r.boxLost || !started || r.Exit != nil && *r.Exit == agenttasks.ExitNotStarted {
		return nil
	}
	var m []string
	if r.Exit == nil {
		m = append(m, "exit")
	}
	if !back {
		m = append(m, "commits")
	}
	return m
}
