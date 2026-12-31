package cli

// potluck agent-task: run a coding agent CLI once, non-interactively, in a
// fresh sandbox on this checkout's commit (agenttasks), and bring the
// commits it made back as a local ref. It is potluck run's box job (place,
// push, spawn, follow, release) with the agent's credential in the box's
// secrets directory and one more step before the release: the box's bundle of the
// agent's commits is copied back (boxcp) and fetched into
// refs/potluck/agent-task/<sandbox>, never checked out or run.

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sengirunners/potluck/agentrunners"
	"github.com/sengirunners/potluck/agenttasks"
	"github.com/sengirunners/potluck/boxcp"
	"github.com/sengirunners/potluck/boxpush"
	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/taskproxy"
)

// agentTaskPromptMax bounds a prompt; agentTaskLast is how many of the
// agent's last stdout lines --json carries.
const (
	agentTaskPromptMax = 1 << 20
	agentTaskLast      = 20
)

// agentTaskGrace is the time kept after the agent's own for the box to stop
// it and bundle its work.
var agentTaskGrace = time.Minute

// AgentTaskRefs is where a task's commits land in the checkout: one ref per
// sandbox under it.
const AgentTaskRefs = "refs/potluck/agent-task/"

type agentTaskOptions struct {
	jobOptions
	adapter                   agenttasks.Adapter
	secretName                string
	secret                    string // the credential's bytes; sent only through the box secrets door
	lease                     bool   // the pool leases the credential into the box (--lease); nothing is sent
	model, effort, stdoutFile string
	prompt                    []byte
	proxy                     taskproxy.Options
	retry                     retryPolicy
	// credential, when set, reads the credential again each time it is
	// needed, and secret is empty: with --within a task can hold for longer
	// than one lasts.
	credential func() (string, error)
	src        *boxpush.Source // the commit, once resolved: every attempt starts from it
}

// agentTaskResult is --json's answer: run's, with the agent, the ref its
// commits were fetched into ("" when it made none or they did not come
// back), how many there are, and the agent's last lines of stdout.
type agentTaskResult struct {
	jobResult
	Agent      string   `json:"agent"`
	Ref        string   `json:"ref,omitempty"`
	Commits    int      `json:"commits"`
	Diagnostic string   `json:"diagnostic,omitempty"`
	Last       []string `json:"last,omitempty"`
	// Attempts are the task's runs, with --retry-lost or --grow-on-oom; the
	// fields beside it are the last one's.
	Attempts []taskAttempt `json:"attempts,omitempty"`
	// Proxy records requested cooperative settings, not enforced network policy.
	Proxy *taskproxy.Options `json:"cooperative_proxy,omitempty"`
	// Missing is what of the agent's work did not come back from a sandbox
	// that is kept and was not seen to end (missing).
	Missing []string `json:"missing,omitempty"`

	// For a rerun's decision: the agent's own result was read from the box,
	// the ref its commits are in although collecting them failed, and the file
	// its stdout went to.
	gotResult            bool
	savedRef, stdoutPath string
}

func (a *app) agentTaskCmd() *cobra.Command {
	var (
		o                                                 agentTaskOptions
		secretFile, secretName, promptFile, localProvider string
		lease                                             bool
		place                                             computeapi.BoxPlacement
	)
	def := agenttasks.Default()
	cmd := &cobra.Command{
		Use:   "agent-task [" + strings.Join(agenttasks.Names(), "|") + "] --prompt-file <file|-> [--secret-file <file>] [--on <machine-size>] [--image-digest sha256:<hex>] [--vm] [--database <recipe>] [--ref HEAD] [--dirty] [--timeout 1h] [--wait 0] [--keep] [--retry-lost N] [--grow-on-oom] [--within D]",
		Short: "Run a coding agent once in a fresh sandbox on this checkout's commit; its commits come back as a local ref",
		Long: `Places a sandbox from the agent template (network on; with --database, the
project's database recipe image instead) as ` + a.cmd("run") + ` does,
sends the commit (default HEAD; with --dirty your uncommitted changes too),
and runs the agent there non-interactively with the prompt on its stdin.
When it ends, what it left uncommitted becomes one more commit, and the
commits it made come back as a git bundle, fetched into
` + AgentTaskRefs + `<sandbox> in this checkout. Nothing is checked out
and nothing from the bundle runs here: look at it with git log, then merge,
cherry-pick or push it yourself. Exits with the agent's exit code; the
sandbox ends at the end, also on Ctrl-C, an error or the timeout (exit
124), unless --keep.

Once the sandbox is taken, a pool that does not answer (unavailable) is
asked again for up to ` + jobAwayFor.String() + ` while the agent works on; a task that
gives up on it keeps the sandbox, with its work, until its lease ends.

With --wait, while every machine that fits has no room now, it waits for
one as ` + a.cmd("run") + ` does, for up to that long (default 0: it fails at
once); --timeout starts when the agent does, after the wait.

With --retry-lost N the task runs again, up to N times, in a fresh sandbox
of the same size when its sandbox was lost or taken back before the agent
finished, holding 0, 10, 20, then 40 minutes first; with --grow-on-oom once
more on the next larger size when a kill for memory was recorded. Each run
starts from the same commit. --within, required by both, limits all of it.
An agent with secrets of its own can act outside its sandbox: a rerun does
that again (docs/agent-tasks.md, Running a task again).

Codex requires --local-provider responses --model NAME and --image with a server for
the Responses API on 127.0.0.1:11434/v1. It takes no login or secret flags.
For Claude: --secret-file is read here (else $` + strings.Join(def.Secrets, ", else $") + `)
and sent through the sandbox secrets door, only to trusted machines; the sandbox
passes it to the agent through a file descriptor, never its environment.
A sandbox-scope secret grant is required. With --lease nothing is read or sent
from here: the pool leases the credential into the sandbox (a provider-lease
grant, scope sandbox; only where the pool's program provides leases). With no credential, nothing is placed: get one with
` + "`" + def.Login + "`" + ` on your machine. The machine that runs the sandbox
can read everything in it, the credential included (docs/agent-tasks.md).

--image-digest sha256:<hex> takes only a machine that boots exactly that
image (with --image, that image's; else the agent template's), and --vm
only one whose sandboxes are VMs with a kernel of their own. Both are
checked before anything is made, and the sandbox's placement receipt is
checked here before the push, the prompt or any credential goes in: a
receipt that is missing (an older daemon) or names anything else ends
the sandbox, --keep or not, with nothing of the task in it. --json
carries the receipt as placement. Neither is taken with --database or
--deps. --vm is the machine driver's word, not an attestation.

Agents: ` + strings.Join(agenttasks.Names(), ", ") + ` (default ` + def.Name + `). The image must ship the agent's command.`,
		Example: "  " + a.cmd("agent-task --prompt-file task.md --secret-file ~/.config/claude-token") + "\n" +
			"  echo 'Fix the failing test in ./placement and commit.' | " + a.cmd("agent-task claude --prompt-file - --on mini-c2m8@mini") + "\n" +
			"  " + a.cmd("agent-task --json --prompt-file task.md --dirty --timeout 2h"),
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			o.started = time.Now()
			entered := clockNow()
			o.adapter = def
			if len(args) == 1 {
				ad, ok := agenttasks.Lookup(args[0])
				if !ok {
					return fmt.Errorf("no agent %q (agents: %s)", args[0], strings.Join(agenttasks.Names(), ", "))
				}
				o.adapter = ad
			}
			var err error
			if err = o.checkPlacement(cmd, place); err != nil {
				return err
			}
			if err = o.checkProvider(cmd, localProvider); err != nil {
				return err
			}
			if err = o.checkRetry(cmd, entered); err != nil {
				return err
			}
			if err = o.checkProxy(cmd); err != nil {
				return err
			}
			if _, err = o.adapter.Command(o.model, o.effort); err != nil {
				return err
			}
			if o.prompt, err = readPrompt(promptFile, a.host.Stdin); err != nil {
				return err
			}
			if lease {
				if o.secretName, err = leaseCredentialName(o.adapter, secretFile, secretName); err != nil {
					return err
				}
				o.lease = true
			} else if o.secretName, o.secret, err = taskCredential(o.adapter, secretFile, secretName, envOf); err != nil {
				return err
			}
			if o.budget != nil && o.secret != "" {
				o.secret, o.credential = "", func() (string, error) {
					_, v, err := taskCredential(o.adapter, secretFile, o.secretName, envOf)
					return v, err
				}
			}
			c, err := a.inPool(cmd.Context())
			if err != nil {
				return err
			}
			o.want.Net, o.want.BoxSecrets = computeapi.NetOn, o.adapter.LocalProvider == ""
			if o.image == "" && o.database == "" {
				o.want.Template = o.adapter.Template
			}
			o.out, o.errw, o.p = a.host.Stdout, a.host.Stderr, prefix(a.host.Prefix)
			if a.asJSON() {
				o.out = a.host.Stderr // stdout carries only the result
			}
			if err := o.requestDeps(cmd); err != nil {
				return err
			}
			run := agentTask
			if o.budget != nil {
				run = agentTaskWithin
			}
			r, err := run(cmd.Context(), c, o)
			code := r.code()
			if err != nil && code == 0 {
				code = 1
			}
			if a.asJSON() {
				if err != nil && r.Error == "" {
					r.Error = err.Error()
				}
				if perr := a.printJSON(r); perr != nil {
					return perr
				}
				if code == 0 {
					return nil
				}
				return exitSilently(code)
			}
			switch {
			case r.Ref != "":
				fmt.Fprintf(a.host.Stderr, "%s: the agent's %d commit(s) are at %s (git log %s..%s; nothing was checked out)\n",
					a.name(), r.Commits, r.Ref, shortSHA(r.Commit), r.Ref)
			case err == nil && r.State == "exited" && code != agenttasks.ExitNotStarted:
				fmt.Fprintf(a.host.Stderr, "%s: the agent made no changes\n", a.name())
			}
			if err != nil {
				return exitWith{code: code, err: err}
			}
			if code != 0 {
				return exitSilently(code)
			}
			return nil
		}}
	f := cmd.Flags()
	f.StringVar(&localProvider, "local-provider", "", "Codex only: responses for a server inside the guest")
	f.StringVar(&promptFile, "prompt-file", "", "the prompt, a file of yours (- for stdin); it reaches the agent on its stdin")
	f.StringVar(&secretFile, "secret-file", "", "Claude's credential, a file of yours read here (default: from the environment); never a value on the command line")
	f.BoolVar(&lease, "lease", false, "Claude only: ask the pool for a leased credential instead of sending one (needs a provider-lease grant; a pool whose program supplies no leases refuses it, and the sandbox is released before the agent starts)")
	f.StringVar(&secretName, "secret-name", "", "what the credential is, one of "+strings.Join(def.Secrets, ", ")+" (default: the first; with no --secret-file, the only variable read)")
	f.StringVar(&o.want.On, "on", "", "a shared machine size, as "+a.cmd("status")+" lists it (default: the smallest that fits)")
	f.StringVar(&o.want.Size, "size", "", "a size the machine states")
	f.StringVar(&o.image, "image", "", "one of the machine's images, by name, that ships the agent's command (default: the agent's template's, "+def.Name+": "+def.Template+"; with --database, the recipe's image)")
	f.StringVar(&place.ImageDigest, "image-digest", "", "sha256:<hex>: only a machine that boots exactly this image; its receipt is checked before the task goes in")
	f.BoolVar(&place.VM, "vm", false, "only a machine whose sandboxes are VMs with a kernel of their own (receipt checked)")
	f.StringVar(&o.ref, "ref", "", "the commit the agent starts from, in this checkout (default HEAD)")
	f.DurationVar(&o.timeout, "timeout", time.Hour, "kill the agent after this long (exit 124)")
	f.BoolVar(&o.keep, "keep", false, "leave the sandbox up afterwards, for "+a.cmd("sandbox exec")+" (it ends at its lease)")
	f.StringVar(&o.model, "model", "", "model name (required for Codex, optional for Claude)")
	f.StringVar(&o.effort, "effort", "", "the agent's reasoning effort (default: the agent's own)")
	f.StringVar(&o.stdoutFile, "stdout-file", "", "write the full stdout locally to a new file with mode 0600")
	o.addProxyFlags(cmd)
	o.retry.addFlags(f)
	o.df.Add(f)
	o.push.add(f)
	databaseFlags(cmd, &o.database)
	// room.go: run's wait for room, off unless asked for. A caller that has a
	// deadline for the agent (a farm) sets how much of it the wait may take.
	roomFlag(f, &o.room, 0, noRoomWhile)
	return cmd
}

// readPrompt reads the prompt from path ("-": stdin): at most
// agentTaskPromptMax bytes, not blank.
func readPrompt(path string, stdin io.Reader) ([]byte, error) {
	var r io.Reader
	switch path {
	case "":
		return nil, errors.New("--prompt-file is required: a file holding the prompt, or - to read it from stdin")
	case "-":
		r = stdin
	default:
		f, err := os.Open(path)
		if err != nil {
			return nil, fmt.Errorf("--prompt-file: %v", err)
		}
		defer f.Close()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, agentTaskPromptMax+1))
	switch {
	case err != nil:
		return nil, fmt.Errorf("--prompt-file: %v", err)
	case len(b) > agentTaskPromptMax:
		return nil, fmt.Errorf("--prompt-file: over %d KiB", agentTaskPromptMax>>10)
	case len(bytes.TrimSpace(b)) == 0:
		return nil, errors.New("--prompt-file: the prompt is empty")
	}
	return b, nil
}

// taskCredential is the credential a task sends, by name: file's bytes
// exactly when given (named name, default the adapter's first), else the
// first of the adapter's names (or name alone) set in the environment.
// Errors never show a value.
func taskCredential(ad agenttasks.Adapter, file, name string, getenv func(string) string) (string, string, error) {
	if ad.LocalProvider != "" {
		if name != "" || file != "" {
			return "", "", fmt.Errorf("%s takes no secrets", ad.Name)
		}
		return "", "", nil
	}
	if name != "" && !ad.Accepts(name) {
		return "", "", fmt.Errorf("--secret-name %s: %s takes one of %s", name, ad.Name, strings.Join(ad.Secrets, ", "))
	}
	if file != "" {
		if name == "" {
			name = ad.Secrets[0]
		}
		b, err := readBoxSecretFile(file)
		if err != nil {
			return "", "", fmt.Errorf("--secret-file: %v", err)
		}
		if len(bytes.TrimSpace(b)) == 0 {
			return "", "", errors.New("--secret-file: the file is empty")
		}
		if err := ad.CheckSecret(name, string(b)); err != nil {
			return "", "", fmt.Errorf("--secret-file: %v", err)
		}
		return name, string(b), nil
	}
	names := ad.Secrets
	if name != "" {
		names = []string{name}
	}
	for _, n := range names {
		if v := getenv(n); strings.TrimSpace(v) != "" {
			if err := ad.CheckSecret(n, v); err != nil {
				return "", "", fmt.Errorf("$%s: %v", n, err)
			}
			return n, v, nil
		}
	}
	return "", "", fmt.Errorf("no credential for %s: give --secret-file <file> holding one (`%s` on your machine prints a token; sent as %s), or set $%s; nothing was placed",
		ad.Name, ad.Login, ad.Secrets[0], strings.Join(names, " or $"))
}

// agentTaskDir is a task's directory in the box, under its HOME.
func agentTaskDir(key string) string { return ".potluck/agent-task/" + key }

// agentTask runs one task. The result is filled as far as it got; err is
// set when potluck itself failed, or the agent's commits did not come back.
func agentTask(ctx context.Context, c *client.Client, o agentTaskOptions) (res agentTaskResult, err error) {
	o.timing = newJobTiming(o.started)
	res.Agent = o.adapter.Name
	defer func() { o.finish(&res.jobResult, err) }()
	r := jobResult{State: "failed"}
	argv, err := o.adapter.CredentialCommand(o.secretName, o.model, o.effort)
	if err != nil {
		res.jobResult = r
		return res, err
	}
	b := o.src
	if b == nil {
		if b, err = o.source(ctx); err != nil {
			res.jobResult, err = r.stopped(ctx, err)
			return res, err
		}
	}
	if o.credential != nil { // one that is gone is found before a box is asked for
		if _, err := o.credential(); err != nil {
			res.jobResult = r
			return res, err
		}
	}
	capture, err := openTaskOutput(o.stdoutFile)
	if err != nil {
		res.jobResult = r
		return res, err
	}
	started := false // the task's command may have started in a box: the file may hold its output
	if capture != nil {
		defer func() {
			if !started {
				capture.discard()
				return
			}
			res.stdoutPath = capture.path
			err = errors.Join(err, capture.close())
		}()
		o.out = io.MultiWriter(capture, o.out)
		o.stdoutDropped = func(n int64) { capture.dropped += n }
	}
	r.Commit = b.Head
	tail := &tailWriter{max: 16 << 10}
	o.out = io.MultiWriter(o.out, tail)
	stderr := &tailWriter{max: 4096}
	o.errw = io.MultiWriter(o.errw, stderr)
	o.finishGrace = agentTaskGrace
	o.drain = o.finishGrace
	// Once it holds a sandbox, the task waits out a pool that does not answer
	// (poolaway.go): its agent works on in the sandbox meanwhile.
	o.away = &awayWait{say: func(line string) { fmt.Fprintf(o.errw, "%s: %s\n", o.p.name(), line) }}
	o.leaseFor = agentTaskLease()
	back := false // the task's out directory came back: its commits are in Ref, or it made none
	if o.want.BoxSecrets {
		o.roomNote = "the sandbox-scope secret grant is checked only once a sandbox is made, after this wait; without one the task fails then"
	}

	o.collect = func(ctx context.Context, bx acquiredBox, r jobResult, ferr error) (jobResult, bool, error) {
		if r.Exit != nil && *r.Exit == agenttasks.ExitNotStarted {
			return r, false, ferr
		}
		// Cancellation stops the agent, not the bounded attempt to save its work.
		collectCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), o.collectFor(ctx))
		defer cancel()
		collectCtx, stop := o.untilAgain(collectCtx)
		defer stop()
		var err error
		var changes taskChanges
		if changes, err = bringBack(collectCtx, o.away.exec(boxpush.Exec(c, bx.target, bx.id)), bx, b); err != nil {
			// Only the handle's status can confirm loss. A failed copy may
			// instead mean a temporary outage or a malformed bundle.
			res.gotResult = res.gotResult || changes.state != "" // an earlier try may have read it
			res.savedRef = cmp.Or(changes.ref, res.savedRef)
			// Asked for once, and the box ends all the same; unless the pool
			// did not answer: the work may still be in the sandbox, which is
			// kept for it.
			if r.Exit == nil && !poolAway(err) {
				return r, false, ferr
			}
			sid := sandboxID(bx.handle)
			if l := lostBoxOf(collectCtx, c, bx, lostBoxWait); l != nil {
				return r.lostTo(l), false, fmt.Errorf("%w; sandbox %s was %s before collection completed, its commits could not be recovered", err, sid, l)
			}
			if ferr != nil {
				err = fmt.Errorf("%w; %w", ferr, err)
			}
			return r, true, fmt.Errorf("%w; keeping the sandbox until its lease ends. If available, try %s to copy its work, %s to end it or %s for more time", err,
				o.p.cmd("sandbox cp "+sid+" :"+agentTaskDir(bx.key)+"/"+agenttasks.OutDir+" ./agent-task-out"), o.p.cmd("sandbox rm "+sid), o.p.cmd("sandbox extend "+sid+" --ttl 1h"))
		}
		back = true
		res.Ref, res.Commits = changes.ref, changes.commits
		if r.Exit == nil { // how the agent ended is not known: never a pass
			res.gotResult, r.collected = true, true
			switch {
			case r.State == "interrupted":
			case changes.state == "timeout":
				r.State = "timeout"
				ferr = fmt.Errorf("the agent ran past %s; its exit was not read, its work was collected", o.timeLimit())
			case r.State == "timeout":
				r.State = "lost"
				ferr = errors.New("the agent finished, but its exit could not be read (lost, never a pass); its work was collected")
			}
			return r, false, ferr
		}
		if r.State == "interrupted" {
			return r, false, ferr
		}
		r.State = changes.state
		if r.State == "timeout" {
			return r, false, fmt.Errorf("the agent ran past %s (exit 124); its work was collected", o.timeLimit())
		}
		return r, false, nil
	}
	res.jobResult, err = boxJob(ctx, c, o.boxJobOptions, r, func(ctx context.Context, bx acquiredBox) (_ string, err error) {
		defer func() {
			if err != nil && !started { // the agent was not sent: its sandbox is not kept for it
				err = unsent{err}
			}
		}()
		pushed, err := o.pushInto(ctx, c, bx, b)
		if err != nil {
			return "", err
		}
		box := daemonBox{c: c, target: bx.target, id: bx.id, away: o.away}
		dir := agentTaskDir(bx.key)
		// The prompt goes in beside the PATH probe: each is a round trip to
		// the box, and the prompt in a box that cannot run the agent is
		// harmless (the box ends). The credential goes only after both.
		var promptErr error
		var promptAt, promptDone time.Time
		pctx, stopPrompt := context.WithCancel(ctx)
		defer stopPrompt()
		wrote := make(chan struct{})
		go func() {
			defer close(wrote)
			promptAt = time.Now()
			_, promptErr = boxcp.WriteFile(pctx, o.away.exec(boxpush.Exec(c, bx.target, bx.id)), dir+"/prompt", o.prompt, boxcp.Options{})
			promptDone = time.Now()
		}()
		step := time.Now()
		missing, err := agentrunners.Missing(ctx, box, o.adapter.Binary, "timeout")
		o.timing.startStep("probe", step)
		if err != nil || len(missing) > 0 { // the probe's answer is the error: the prompt's retries are not waited for
			stopPrompt()
		}
		<-wrote
		o.timing.startTook("prompt", promptDone.Sub(promptAt))
		if err != nil {
			return "", err
		}
		if len(missing) > 0 {
			return "", fmt.Errorf("the sandbox has no %s on PATH: %s needs an image that ships it (the agent template's does)", strings.Join(missing, ", "), o.adapter.About)
		}
		if promptErr != nil {
			return "", fmt.Errorf("write the prompt into the sandbox: %w", promptErr)
		}
		step = time.Now()
		taskArgv, err := o.prepareProxy(ctx, box, dir, argv)
		if o.proxy.Profile != "" {
			o.timing.startStep("proxy", step)
		}
		if err != nil {
			return "", err
		}
		if o.proxy.Profile != "" {
			res.Proxy = &o.proxy
		}
		limit, err := o.commandTime()
		if err != nil {
			return "", err
		}
		fmt.Fprintf(o.errw, "%s: %s: starting %s\n", o.p.name(), sandboxID(bx.handle), o.adapter.About)
		spawnArgv := append([]string{"sh", "-c", agenttasks.Entry, "potluck-agent-task", dir, pushed.Dir, b.Head, o.secretName, strconv.FormatFloat(limit.Seconds(), 'f', -1, 64)}, taskArgv...)
		name, secret := o.secretName, o.secret
		if o.credential != nil { // read now: the wait for room may have been long
			if secret, err = o.credential(); err != nil {
				return "", err
			}
		}
		if o.lease { // the pool puts the credential in the box: nothing is sent from here
			if err := leaseAgentCredential(ctx, box, o.timing, bx.handle, o.adapter, o.model); err != nil {
				return "", err
			}
			name = ""
		}
		return spawnAgentTask(ctx, box, o.timing, spawnArgv, name, secret, int((limit+o.finishGrace+time.Second-1)/time.Second), bx.key, func() { started = true })
	})
	res.Last = tail.lines(agentTaskLast)
	res.Diagnostic = res.diagnostic(err, stderr.lines(agentTaskLast))
	res.Missing = res.missing(started, back)
	return res, err
}

// tailWriter keeps the last max bytes written to it.
type tailWriter struct {
	max int
	buf []byte
}

func (t *tailWriter) Write(p []byte) (int, error) {
	t.buf = append(t.buf, p...)
	if over := len(t.buf) - t.max; over > 0 {
		t.buf = t.buf[over:]
	}
	return len(p), nil
}

// lines are its last n lines that are not blank.
func (t *tailWriter) lines(n int) []string {
	var out []string
	for _, l := range strings.Split(string(t.buf), "\n") {
		if strings.TrimSpace(l) != "" {
			out = append(out, l)
		}
	}
	if len(out) > n {
		out = out[len(out)-n:]
	}
	return out
}
