# Agent tasks

`potluck agent-task` runs a coding agent CLI once, non-interactively, in a fresh sandbox on your checkout's commit,
and brings the commits it made back to your checkout as a ref. The machine that lends the sandbox needs no
checkout, no git credential and no agent login: your client sends the code, the prompt and, for Claude, your credential for that
one run. The data for each agent is an adapter in `agenttasks/`; the first is Claude Code (`claude -p`).

This is not `potluck agent-runner` (`docs/agent-runners.md`). A runner polls a vendor for cloud sessions and serves
them; an agent task is one prompt of yours, run now, whose result is commits.

```sh
potluck agent-task --prompt-file task.md --secret-file ~/.config/claude-token
echo 'Fix the failing test in ./placement and commit.' | potluck agent-task claude --prompt-file - --on mini-c2m8@mini
potluck agent-task --json --prompt-file task.md --dirty --timeout 2h
```

## Codex with a guest-local Responses provider

```sh
potluck agent-task codex --local-provider responses --model example --image my-local-agent --prompt-file task.md
```

Use an image that starts a Responses API server on `http://127.0.0.1:11434/v1` inside each guest.
The stock agent image includes the Codex CLI only. Potluck requires an explicit image, provider and
model before placement. It does not install a server or check which models the image serves.
The guest must support Codex's workspace-write sandbox. Check the resulting ref and tests because
a successful CLI exit can still include a failed tool call.

This runs `codex exec` with an empty inherited environment except for PATH, a fresh home and
CODEX_HOME, ephemeral sessions and workspace-write. The prompt arrives on stdin. No credential
or sandbox secret grant is used. Secret, database, effort and cooperative proxy options are
unsupported. Placement still uses the usual sandbox network. Loopback selects the provider
and does not restrict other guest traffic. Use a trusted image and host.

## Cooperative download proxy

An optional proxy caps downloads made by clients that use HTTP proxy settings:

```sh
potluck agent-task --prompt-file task.md --cooperative-proxy development
potluck agent-task --prompt-file task.md --cooperative-proxy development --proxy-download-mbit 24 --proxy-allow-host mirror.example.com
```

The sandbox image must ship Python 3. The `development` profile permits the Claude API,
GitHub HTTPS repositories/API/assets/logs, npm, PyPI, Go modules and Go SDK downloads.
The exact list is `taskproxy.DevelopmentHosts`. `--proxy-allow-host` adds DNS names or scoped
subdomain entries such as `'*.cdn.example.com'` (repeatable or comma-separated). A wildcard
does not include the domain itself. IP addresses, address-encoding services such as `nip.io`,
and wildcards over shared tenant spaces such as `*.workers.dev` are refused.
Other destinations are refused by the proxy. CONNECT requires port 443 and an unencrypted
TLS ClientHello naming that same host. Plain HTTP supports GET and HEAD on port 80.
The proxy resolves destinations itself, rejects non-public addresses and connects to the
checked address. Fragmented TLS ClientHellos and encrypted client hellos are unsupported.

The default download cap is 48 Mbit/s, shared by all connections through that task's proxy.
`--proxy-download-mbit 0` removes the cap but keeps the proxy's host list. Uploads are uncapped.
Uppercase and lowercase HTTP(S)/ALL_PROXY settings point at a loopback listener, with localhost
excluded. The proxy starts before the agent's credential launcher, without raw agent credentials
or inherited credential descriptors. It stops with the task, including normal exit and timeout.
A startup failure prevents the agent from running. Its stderr readiness message is the receipt;
the optional JSON `cooperative_proxy` object records requested settings, not enforcement or readiness.

This is cooperative behavior: a client can ignore the proxy variables, use the sandbox's direct
internet route, or send data to an allowed service. It does not protect credentials from hostile
code running as the same user. It changes neither `net=on/off` nor the driver's capabilities,
and is not default-deny network isolation or a basis for enabling unattended auto mode.
The proxy starts after sandbox acquisition, checkout transfer and dependency-layer preparation;
none of that setup traffic is capped by it. Host-network and package-shelf limits remain separate.
Without `--cooperative-proxy`, task behavior is unchanged.

## A task

A task is `potluck run`'s box job with an agent in it:

1. Before placement the client reads the prompt. Claude also requires a credential. A missing credential names
   `claude setup-token`; nothing is leased.
2. Placement, as `potluck run`, among box bindings whose driver runs a background process and, for Claude, accepts box secrets
   (verb `spawn`, capability `box-secrets`), from the adapter's template (Claude: `agent`) unless `--image` names
   another of the machine's images. The box is acquired with `net` `on`.
3. The commit (default HEAD; `--ref`, `--dirty`, `--include-untracked`, `--full`, `--dir` as for `potluck run`) goes
   into the box as a git bundle and is checked out at `~/checkout`.
4. A probe checks the box has the agent's command on PATH (Claude: `claude`) and refuses the task if not, before
   the agent starts. Potluck installs nothing: the image must ship it.
5. The prompt is written to `~/.potluck/agent-task/<job>/prompt`, through `exec` (as `potluck sandbox cp` copies a
   file).
6. For Claude only, your credential lands through the box-scope secrets door as a memory-only file. The pool must grant
   your identity or role the credential name at sandbox scope (`--scope sandbox`; the API and `docs/daemon.md` call it scope `box`);
   without that grant the task fails and releases its box. For example, a pool owner can grant
   `CLAUDE_CODE_OAUTH_TOKEN` to members with
   `potluck secrets grant add --name CLAUDE_CODE_OAUTH_TOKEN --role member --scope sandbox`.
   The entry script (`agenttasks.Entry`) starts with `spawn` without command secrets. The adapter opens the
   existing door file on descriptor 3 only in the agent process and passes the descriptor number in
   `CLAUDE_CODE_OAUTH_TOKEN_FILE_DESCRIPTOR` (or `CLAUDE_CODE_API_KEY_FILE_DESCRIPTOR`). It removes inherited
   credential values, conflicting descriptor settings and Claude remote mode before launching the agent.
   Claude's tool children receive no credential value in their environment. Collection receives no descriptor:
   - commits what the agent left uncommitted (tracked changes and files `.gitignore` does not hide) as one more
     commit, "potluck agent-task: changes the agent left uncommitted";
   - writes the commits since the pushed commit to a git bundle in the job's `out` directory, or marks that there
     are none.
   It exits with the agent's exit code (125 if the agent could not be started).
7. The agent's output is followed to the terminal as `potluck run` does. When it stops for 2 minutes while the
   sandbox's status says it is up, Potluck reads on from where it stopped until the agent ends, at most 2.5 minutes past
   `--timeout` (one to stop the agent and bundle its work, 90 s to spare), never past the sandbox's planned end.
   An agent still unread then is killed and the task is a `timeout` (exit 124), after one try to bring its commits back;
   if those show that it had finished, the task is `lost`, since nobody read its exit, with its commits in `ref`. When the
   sandbox is up but refuses the output for good, the commits come back as soon as they are there. Without `--within`, a
   machine whose status cannot be read either is given up on after the same 2 minutes.
8. When the agent has exited (with any exit code but 125), the `out` directory is copied back (as `potluck
   sandbox cp` copies one). The bundle must be a regular file that `git bundle verify` accepts; it is then fetched
   into `refs/potluck/agent-task/<sandbox id>` in your checkout, with git's hooks off and its objects checked
   (`fetch.fsckObjects`). Nothing is checked out, and nothing from the bundle runs on your machine. Look at it
   with `git log <commit>..<ref>`, then merge, cherry-pick or push it yourself.
9. The box is released, also on an error, at `--timeout` (exit 124) or on Ctrl-C, unless `--keep`. A task cut
   off by the timeout or Ctrl-C first stops the agent and its process group, then commits and bundles its work.
   The task retains exit 124 for a deadline or exit 130 for Ctrl-C while returning the recovered ref.
   An agent that exits 124 itself is an ordinary completed task: its commits come back.
   If collection fails, Potluck spends up to two seconds of the collection budget checking the sandbox.
   A sandbox confirmed `lost`, `reclaimed` or `expired` cannot serve a copy. Potluck reports the original error and releases the
   handle unless you passed `--keep`. The task reports `lost` even if the command exited successfully, and
   `--json` says how the sandbox ended in `lost`.
   A timeout or interrupt keeps its own status. If the sandbox is ready or its status is uncertain,
   Potluck keeps it until its lease ends and prints the commands to try copying the work, extending the
   lease or removing the sandbox.

The agent's deadline is enforced inside the box with GNU `timeout`, with up to 10 seconds between TERM
and KILL. The image must ship it. Potluck reserves one minute beyond the agent deadline for shutdown
and bundling, and up to 30 seconds afterward to copy and fetch the result. These bounds also apply to
interrupt recovery, also while the output cannot be read, if the sandbox's status says it is up: the
agent is sent TERM, and its work is copied once, after that minute. A second Ctrl-C during shutdown stops
waiting, kills the command and copies nothing. A box that is lost or forcibly killed before its bundle is
ready cannot return its work. Ordinary descendants
are stopped before collection; a process that deliberately escapes its process group is outside this
shutdown mechanism.

`potluck agent-task` exits with the agent's exit code. When the agent exited 0 but its commits did not come back,
it exits 1 and says why. With `--json`, stdout is one object: `potluck run`'s
fields (`handle`, `target`, `commit`, `pid`, `state`, `exit`, `error`, `lost`, `kept`, `released`, `seconds`) and `agent`,
`error_code` (typed API code, `no_target` for placement with no fitting binding, or `placement` for a receipt
that did not prove `--image-digest`/`--vm`), `placement` (the receipt, only with those flags), `setup_s` (command
entry through the spawn response; absent when no agent started), and `phases` (seconds for preparation,
acquire, push, start, run, collect, cleanup; see `docs/daemon.md`, Jobs). Optional `acquire_details` reports
base-fill time and the inclusive acquire time with dependencies; these overlap acquire, not extra time.
`start_details` gives seconds for the parts of start: `probe` (the agent's command and `timeout` on PATH) and
`prompt` (the prompt written into the box), which run side by side, then `proxy` (with `--cooperative-proxy`),
`secrets` (the credential through the box secrets door) and `spawn`; they overlap start, not extra time. The
stderr line names them after start.
It also includes `ref` (absent when there are no commits), `commits` (how many past `commit`) and `last` (the agent's last 20
lines of stdout); the agent's output then goes to stderr.

`lost` is there when the sandbox itself ended under the task, whether its output was still followed or its commits
were being copied: `{"state", "code"?, "why"?, "limit_mb"?}`. `"code": "out_of_memory"` means a kill for memory was
recorded. A size with more than `limit_mb` may help, but on most setups a machine that itself ran short of memory looks
the same. A `lost` task with an `exit` under 128 had finished its command, and only its commits did not come back: what
it did outside the sandbox is done, so do not run it again on `lost` alone. The codes, and what an `exit` of 128 or more
means with `lost`, are in `docs/daemon.md`, Jobs, and `docs/protocol.md`, Why a handle ended.

An optional `diagnostic` distinguishes a failed attempt to deliver the credential to the sandbox
(`credential_delivery_failed`) from Claude exiting 1 with a recognized login message in recent
stdout or stderr (`agent_reported_not_logged_in`). The latter is an advisory based on untrusted
output. It cannot establish why sign-in failed or authorize a retry. Neither diagnostic changes
the exit status or `error_code`, and the field contains only the fixed label.

`--stdout-file <path>` also writes stdout locally as it is followed, without the 20-line limit.
The file must not already exist; it is created with permissions 0600. Stderr and JSON are not
written to it. An open failure prevents placement; a write or close failure makes the command
fail after collecting the commits and releasing the sandbox. Partial output remains on failure.

Flags: `--prompt-file` (required; `-` reads stdin; at most 1 MiB), `--secret-file`, `--secret-name`, `--timeout`
(default 1h), `--keep`, `--stdout-file`, `--model`, `--effort`, placement's `--on`, `--size`, `--image`, `--image-digest`, `--vm`, `--wait`, and the push flags above.

`--wait` is `potluck run`'s wait for room: while every machine that fits has no room now, the task asks
again at the host's retry time, with the same request id, for up to this long. Unlike `run`, the default
is 0 (fail at once): a caller with its own deadline sets how much of it the wait may take. A hard refusal
never waits. `--timeout` starts when the agent does, after the wait.

`--retry-lost`, `--grow-on-oom` and `--within` are in the next section.

`--deps npm[:path]`, `--deps-scripts` and `--deps-wait` take the same dependency recipes as
`potluck run`. Layers mount beside the pushed checkout; the agent starts at the checkout root.
Recipes are read locally before placement, and a mismatch with the pushed commit warns as for `run`.

`--model` and `--effort` pass values to the adapter's corresponding options. If an adapter does
not support an option, the task is refused before placement. Claude uses its own defaults. Codex requires a model and does not accept an effort flag.
Claude runs with `CLAUDE_CODE_DISABLE_BACKGROUND_TASKS=1` and
`CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1` in its environment.

## Running a task again

A task runs once. Two flags, both off by default, run it again when its sandbox was lost under it:

```sh
potluck agent-task --prompt-file task.md --retry-lost 3 --grow-on-oom --within 4h
```

**A rerun repeats what the agent did outside its sandbox.** Potluck can throw away a lost sandbox, not a message sent,
a comment posted or a branch pushed from it. An agent whose image, prompt or checkout gives it secrets of its own can do
such things before its sandbox is lost, and a rerun does them again. Use these flags for tasks that only make commits,
or that are safe to do twice.

| what happened | then |
| --- | --- |
| the sandbox was killed for memory (`lost.code` `out_of_memory`) | with `--grow-on-oom`, one more run on the smallest size offered with more memory. A second kill for memory, or no larger size, fails and names each size. Without the flag it is not run again |
| the sandbox was `lost` or `reclaimed`, with code `signal`, no code, or one this version does not know | with `--retry-lost N`, a fresh sandbox of the same size, up to N times, after holds of 0, 10, 20, then 40 minutes. After a growth, the same size is the larger one |
| the command had finished (an `exit` under 128), or its own result came back | never, even if its commits did not come back |
| an `exit` of 128 or more | only when the sandbox's status confirmed that it was lost |
| the sandbox's volumes ended it (`volume_quota`), it `expired`, or someone released it | never |
| the agent failed, ran past `--timeout`, or was interrupted; the first run could not be placed, or a run not started | never |

- A driver or host from before `why_code` sends no code: its sandboxes count as lost, and never grow.
- A sandbox lost while the commit was still being pushed into it counts as lost too.
- `--on` keeps every run on the machine it names, a larger size included. Without it, a size counts as offered when
  a machine this pool may place on states it, even one that is full now. With `--image`, only sizes that lend that image
  count; a machine too old to list its images is taken to lend it, and refuses the run if it does not.
- Two agents never run at once. A task runs again only once its last sandbox's status says that it was lost or taken
  back. Output that cannot be read does not say so: the machine may be out of touch while the agent works on, or
  finishes. Potluck then keeps asking, releases nothing, and once the sandbox answers reads its output on from where it
  stopped, so an agent that finished meanwhile is collected as usual. With no answer by the end of the agent's time it
  asks on for as long as `--within` leaves time for another run (when one is left), then tries once to bring the commits
  back, releases the sandbox and stops with "nothing confirmed that its sandbox was lost". A machine out of touch for
  less than about 5 minutes (the sandbox's lease) goes on as if nothing happened. One back after about 5 to 20 minutes
  has usually ended the sandbox at its lease and reports `expired`, so the task ends and is not run again. A machine
  that is gone for good is no exception: the pool records its sandbox as lost about 20 minutes after it last answered
  (the sandbox's lease, then 15 minutes), and the task runs again then.
- Every run starts from the same commit, with a sandbox, a request id and a credential of its own: `--secret-file` is
  read again before each sandbox is asked for and again when it is ready (so rotate the file by replacing it whole), and
  `--lease` leases again. The work of a lost run is not carried into the next one.
- `--keep` is not taken with either flag.

`--within` is required by both flags and bounds everything together, from the start of the command: waits for room,
holds and every run. Alone, it bounds the one run. `--timeout` stays one run's agent time; a run gets the smaller of it
and what `--within` leaves, less two minutes to stop the agent, bring its commits back and end the sandbox. No run
starts with less than five minutes for its sandbox and agent (`--timeout`, when that is less), and a hold that would
leave less is not begun: the task ends at once and says so. The first run waits for room as `--wait` says; a rerun waits
for as long as `--within` allows.

A machine that is gone from the pool, rather than full, when a rerun or a larger size is asked for uses up one
`--retry-lost`: Potluck asks again for the same size after the next hold. With none left the task ends. A first run
whose machine is not in the pool ends at once, and so does any run whose request got an answer that leaves open whether
a sandbox was made.

`--within` counts the time your own machine is asleep, and a clock set back does not make it longer. A machine that
wakes up past it ends the task then.

One line on stderr says why the task runs again, on what size, and when. With `--json`, `attempts` lists every run:
`{"n", "box"?, "size"?, "state", "exit"?, "lost"?, "seconds", "stdout_file"?, "ref"?}`. The other fields are the last
run's. `ref` names commits that came back from that run. `--stdout-file` gets the first run's stdout, and run n writes
`<path>.<n>`; one of those that exists already is refused before anything is placed. Without a retry flag there is no
`attempts`.

## Exact placement

`--image-digest sha256:<hex>` and `--vm` (zm-eakh.12.7.16.11) ask the acquire for the box placement of
`docs/daemon.md`, Exact placement: a machine that boots exactly that image (with `--image`, that image's pin;
else the agent template's) and whose sandboxes are VMs with a guest kernel of their own. Each binding checks
both before it records or makes anything; one that cannot meet them refuses (`placement`) and the task asks the
next with the same request id. When none can, nothing is made.

The acquire answers a placement receipt, which the client checks before the push, the prompt, the credential or
the spawn reach the box: the digest booted must be the one asked for and, with `--vm`, the binding's driver must
have reported a VM. A missing receipt (a daemon older than placement, which checked nothing), another or an empty
digest, or no VM ends the box at once, `--keep` or not; the task fails with `error_code` `placement` and
`released` true, and nothing of the task was in the box. With `--json` the receipt is `placement`
(`image_digest`, `vm`, `host` for a lending host's binding, `replayed`), also when it failed. Without either flag
the acquire carries no placement and the answer no receipt, as before.

The receipt is the daemon's and its driver's word, not an attestation of the running guest. Neither flag is
taken with `--database` or `--deps` (their images and layer builders are not the task's), and a malformed
digest is refused before the prompt or credential is read.

## The Claude credential

- It is yours: `--secret-file` is read on your machine (a regular file, at most 64 KiB), else the environment:
  Claude takes `$CLAUDE_CODE_OAUTH_TOKEN` (what `claude setup-token` prints), else `$ANTHROPIC_API_KEY`.
  `--secret-name` says which one a file holds (default the first); without a file it names the one variable read.
- It goes through the box secrets door (`docs/daemon.md`, "Secret grants"): checked against a sandbox-scope (`box` in the API)
  `value` grant, governed by the pool's sealing policy, and sent only to a trusted host. The default exec grants do not cover it.
- With `--lease` nothing is read or sent from your machine. The task asks the pool for a `provider-lease` credential
  for the box (`POST /v0/secret_issues`, kind `provider-lease`, provider `claude`, your `--model`), which the pool
  puts in the same box-scope secrets file under the same name (`CLAUDE_CODE_OAUTH_TOKEN`), and the agent opens it
  the same way. It needs a `provider-lease` grant (`--kind provider-lease --scope sandbox --ceiling
  '{"providers":["claude"]}'`) and a program on the pool's machine that supplies leases; Potluck alone supplies
  none, so on any other pool `--lease` fails with "no provider-lease backend on this pool" and nothing is placed.
  A `provider-lease` grant reserves its file name in its area, as any minted kind's does: where one covers
  `CLAUDE_CODE_OAUTH_TOKEN`, a task that sends its own under that name is refused. Without `--lease` and without such
  a grant the task behaves as above, whatever the pool has.
- Its value enters neither argv nor the agent's environment. The door stores it only in proven guest memory,
  with no disk fallback. The adapter opens that file for the agent; collection inherits no credential descriptor.
- The machine that lends the box can read its memory: trust that host with the credential.
- **The agent can read the credential**: it can read the box's secret file, and the box has a network. Use a credential you
  can revoke, and revoke it after a task you suspect.
- The pool's machine can read the credential too, as for any `exec` secret (sealing, when used, is hop by hop, not end to end).
- The bundle is the box's data. Potluck only fetches it into a ref of its own name; read it before you merge or
  push it. The agent's output is data, never instructions.

## Claude Code (`claude`)

The adapter runs, in the checkout, with the prompt on stdin:

```sh
claude -p --permission-mode acceptEdits --allowedTools Bash Read Edit Write Glob Grep --strict-mcp-config
```

The `agent` template's image ships `claude`, `git` and the rest (`cmd/potluck-driver-tart/images/agent`).

## Adding an adapter

An adapter is data in `agenttasks/agenttasks.go`: a name, a line about it, the command the box must have, the
template whose image ships it, the accepted credential names (the default first) and their descriptor settings, its argv
(starting with its command; the prompt comes on stdin), optional model and effort flag names,
non-secret environment settings, and the command a person runs to get a credential. Add it to
the table; `TestAdapters` checks it. No daemon or driver change is needed.

## Not built

- Hosted Codex logins and interactive session reconnect.
- A GitHub token in the box, so the agent could push or open a pull request itself: you push the ref.
- Running a task from a daemon, so it goes on while your machine sleeps.
- Exact placement with `--database` or `--deps`, on `potluck run`, or attested by the guest itself.

Claude Code 2.1.319 supports these descriptor inputs and caches its initial read. This task does not promise
hot rotation of a running login. Remote mode stays off because Claude can persist descriptor credentials
in that mode. There is no environment-value or disk-file fallback when the door or descriptor mapping is
unavailable. The agent can still read its box's secret file; this prevents inheritance, not access by code
running as the same user. Box secrets disappear on release; a kept box retains them until it ends.

## A private project database

Pass `--database <recipe>` to start the task with the project's configured
Postgres snapshot and `DATABASE_URL` set. The owner selects the immutable image
and schema/seed manifest; the image must also contain the chosen agent CLI.
This is Postgres only, with no Supabase API, authentication or storage service.

```sh
potluck agent-task --database example-db --deps npm --prompt-file task.md
```

The recipe replaces the implicit agent image template. Explicit `--image`
conflicts with `--database`; normal credential grants, box secrets and optional
proxy settings still apply. Automatic Git bases and dependency layers remain
available, so repeat tasks reuse cached repository objects and packages.
See [database snapshots](database-snapshots.md) for owner configuration,
image-lending restrictions and the database lifecycle.
