# Run CI from T3 Code on your choice of compute

Choose a provider in the local Potluck console or in stock
[T3 Code Workflows](https://github.com/pingdotgg/t3code/blob/v0.1.18/docs/user/workflows.md).
The workflow pins a Git commit, runs its test script and saves the result in T3.
You can read the result after the worker is gone. Your agent and its sign-in stay
on the original machine. This unofficial integration needs no model calls.

## Run dispatch CI in T3

With the prerequisites below, try `node demo.mjs --local-vm --docker --batch`.
For an existing Linux pool use `--pool`. Add `--owned` only if you know
that your pool has no per-run provider charge. With owned compute and no cloud
opt-in, this demo allows only that pool and local Docker.

1. Open the private pairing link once and the **T3 Workflows** link printed by
   the launcher. Do not share these links. In **Needs you**, pick compute.
   Only configured providers appear. A single Linux target can report its free
   slots. This is a snapshot, not a reservation. An unavailable host can still
   refuse the job. Each configured size shows its timing history for this job.
2. The pinned script runs the three truck-scheduling checks and optimizes
   10,000 synthetic routes with eight pickups and eight drop-offs each. Each
   pair stays together. CI checks the complete result against a known digest.
3. After a pass, choose **Stage preview** or **Skip**. Staging copies only
   the tested dispatch fixture from that commit to the private demo directory
   under `attempts/preview/releases` and switches `attempts/preview/current`
   atomically. The worker reports a digest of the four input files. A mismatch with the pinned files stops staging. No app server or production deploy is involved. Direct provider
   and scheduled runs skip the preview. Review **All runs** for the receipt.
4. To repeat, type `r` at the launcher, or in the **rolloff-dispatch** project
   use **Add project script**. Name it **Run dispatch CI** and save this command
   (the launcher supplies both variables). Click its play button in a thread.

```sh
"$T3_BIN" workflow start potluck-check --base-dir "$POTLUCK_T3_HOME" --key "dispatch-$(date +%s)"
```

The same command works for an agent. A key represents one intended run.
Wait at least a second between clicks or choose a unique key. Type `q`
once all work has finished. Remove the private directory after checking cleanup.

**Budget.** Each adapter requests a 120-second script limit. The batch measures
its own time inside that limit. Elapsed time includes setup and cleanup.
A $0.00 external budget blocks cloud providers including explicit agent inputs.
It excludes hardware, power and subscription costs. Docker must use a local Unix socket.
This workflow tracks compute separately from model usage in T3. It has no
general spending cap on opted-in paid providers. Past timings are local
observations, never guarantees, and may include a different host in that pool.

## Compare CI durations before starting

Open **Workflows → Needs you** or the local console. The T3 workflow offers
each enabled combination separately. With more than eight combinations,
choose the provider first and then its size. The console shows the last size you
selected for each provider and lets you compare its other sizes. A size is a
limit or a requested machine configuration. More cores may cost more and
may have little effect on a serial job.

To try this locally, set `POTLUCK_T3_DOCKER_SIZES=1cpu,2cpu` before launching
the demo with `--docker`. Run the same check at least three times per size in
the same demo session. A fresh temporary demo gets its own empty history.
For an agent, pass the chosen size with its provider using a new key each time.

```sh
t3 workflow start potluck-check --key compare-1 --input '{"provider":"docker","size":"2cpu"}' --json
```

| Setting | Default | Supported sizes |
| --- | --- | --- |
| `POTLUCK_T3_DOCKER_SIZES` | `1cpu` | `1cpu,2cpu` with the same 512 MiB memory limit |
| `POTLUCK_T3_BOAT_SIZES` | `small` | `small,default,large,xlarge` subject to the [Boat plan](https://docs.boat.dev/machines) |
| `POTLUCK_T3_SENGI_SIZES` | `standard-2` | `standard-2,standard-4,standard-8` on enabled internal projects |

Set the same comma-separated list on the console and server. Include the
original default. An omitted size, including a daily run, keeps that default.
An unknown or disabled size stops the run before dispatch. Potluck uses the
configured Linux pool (`pool`), which may include several different hosts.
Enabling larger paid sizes allows anyone already permitted to start that
provider on this server to request them, including agents. No automatic
upgrade or fallback occurs.

**What the estimate means.** The workflow measures wall time from the start
of the adapter through cleanup, including provider queueing. Time spent
waiting in T3 or for your approval is excluded. With no history it shows
that explicitly. One or two successful runs show the most recent time. From
three onwards, it shows the observed 10th through 90th percentiles and the
sample count. Small samples can vary widely. This range is neither a guarantee
nor a billing quote. Failed, cancelled and incomplete runs do not count.

Only the latest 30 successes within 30 days count. Local timing files under
`POTLUCK_T3_STATE` store timestamp and duration pairs. Groups match the
checkout, committed script path and contents, batch mode, provider, size,
and Potluck pool identity, Docker image setting or Sengi project where applicable.
Potluck skips timing history if the pool cannot be identified. The workflow
falls back to the exact commit when the script cannot be identified.
Other code, caches, mutable image tags and host load may change between runs.
Old single timings without a size are excluded. This example measures runs
it performs. It does not import unrelated GitHub Actions jobs.

## Try the dispatch demo

From `examples/t3` in the Potluck repository, use Node 22 or later, npm, Git
and the [Potluck CLI](../../README.md#install). On an Apple silicon Mac with
Tart and [Softnet](../../docs/softnet.md) set up, run

```sh
node demo.mjs --local-vm --docker
```

- `--local-vm` starts a private pool with one [small Linux VM](../../docs/try.md)
  slot. Run `potluck doctor` to check the host first. The launcher uses
  `--no-sudo` and may download the Linux image on first use.
- To use a trusted pool, run `node demo.mjs --pool` with a free Linux
  sandbox and `python3`. Your pool’s normal usage policies apply.
- `--docker` is optional with either command. It requires a running Docker
  daemon and a cached `node:22` image. Omit it to use Potluck alone.
- The launcher installs stock `t3@0.1.18` via npm in a private temporary
  directory. To reuse that version, set `T3_DEMO_BIN` to the executable path.
  If port 16352 is busy, set `T3_DEMO_PORT` to an unused port.

Open the printed **Private Potluck console** link locally. Keep the full URL
private. Its token allows anyone who can reach the console to read results and
start runs. Keep it out of recordings, screenshots and shared logs.

1. Choose **Potluck** and **Run on Potluck**. The demo runs three Python unit tests
   in a temporary checkout of a roll-off dumpster dispatch app.
2. Inspect the failure. Truck 12 is delivering on Oak Street from 9:00 to
   10:00. The dispatcher accepts a 9:30 pickup on Pine Road because it only
   checks whether two jobs start at the same time.
3. Select **Review fix** and **Commit fix**. Only the demo can commit this
   change. Run the tests again on the new commit. All three should pass.
   The dispatcher now rejects the overlap, accepts truck 12 at 10:00 and
   accepts truck 8 at 9:30.
4. Finish active runs, then type `q` and press Enter in the terminal. The
   launcher stops the console, T3 and any pool it started. Check cleanup
   before discarding the printed private directory, which includes T3 history.

## Run the console on your own project

Use a trusted Git checkout with a committed `ci/test.sh`. The worker runs
`sh ./ci/test.sh` from the checkout root. Review the script and its dependencies
first. Workers receive committed files, including any secrets in them.
Keep credentials out of the checkout and test output.

Use a **fresh T3 home per project**. The console shows the latest 12
`potluck-check` runs on that server across projects. Anyone who can start the
workflow can run the checkout’s current HEAD on any enabled provider.

In two terminals, start in `examples/t3` with stock `t3` 0.1.18, Git and
`potluck` on PATH. Set the same environment in both, including any optional
settings below. Choose a new home name for each checkout.

```sh
export T3CODE_HOME="$HOME/.t3-dispatch"
export T3_BIN="$(command -v t3)" POTLUCK_T3_HOME="$T3CODE_HOME"
export T3CODE_WORKFLOWS="$T3CODE_HOME/workflows"
export POTLUCK_T3_REPO="/absolute/path/to/your/repo"
```

In the first terminal, install once into the new home. This enables
**Settings → Labs → Workflows** for that server.

```sh
mkdir -m 700 "$T3CODE_HOME" &&
  mkdir "$T3CODE_WORKFLOWS" "$T3CODE_HOME/userdata" &&
  cp -R potluck-check.ts lib "$T3CODE_WORKFLOWS/" &&
  printf '%s\n' '{"workflowsEnabled":true,"telemetryTier":"off"}' > "$T3CODE_HOME/userdata/settings.json"
```

Start T3 in that terminal and keep its pairing link private.

```sh
t3 serve --base-dir "$T3CODE_HOME" --host 127.0.0.1 "$POTLUCK_T3_REPO"
```

In the second terminal, start the local companion and open its private link.

```sh
node app.mjs
```

The companion connects to the running server and leaves your checkout untouched.
It checks the displayed commit again before starting. Refresh if HEAD changed.
Keep the example in the Potluck tree so the console can load its fonts and mark.
Stop both processes with Ctrl-C after runs finish. Reuse the same home and
restart both processes after changing settings.

| Optional setting | How to use it |
| --- | --- |
| `POTLUCK_T3_SCRIPT` | Relative path to a committed shell script. Defaults to `ci/test.sh`. Use letters, digits, `_`, `.`, `/` or `-` and no `..` path components. |
| `POTLUCK_T3_DAILY` | Server-local time such as `02:00` to run on Potluck daily. Keep T3 online. |
| `POTLUCK_T3_DAILY_PROVIDER` | `potluck` (default) or explicitly configured `sengi`. |
| `POTLUCK_T3_OWNED` | Set to `1` to declare a pool with no provider charge. |
| `POTLUCK_T3_OWNED_ONLY` | Set to `1` to block all except a declared owned pool and local Docker. |
| `POTLUCK_T3_SENGI_PROJECT` and `POTLUCK_T3_SENGI_TOKEN_FILE` | Enable [internal Sengi Jobs](#internal-sengi-jobs). |
| `POTLUCK_T3_DOCKER_IMAGE` | Enable local Docker with a trusted, cached Linux image such as `node:22`. |
| `POTLUCK_T3_BOAT_KEY_FILE` | Enable [Boat](#opt-in-to-boat) with the absolute path to a private key file. |
| `POTLUCK_T3_STATE` | Absolute private directory for attempt markers. Defaults to `$T3CODE_HOME/potluck-check`. Keep it across restarts to prevent replay after a crash. |
| `T3_BIN` | Path to the companion’s T3 CLI if it is outside PATH. Use the same version as the server. |

## Start a run directly in T3

With the same `T3CODE_HOME`, use a unique key for each intended run.

```sh
t3 workflow start potluck-check --key dispatch-1
```

Open **Workflows → Needs you** and choose a provider. The workflow pins the
commit before it asks. Cancel or let the question expire after ten minutes to
skip execution. Follow the result under **Workflows → All runs**.

For automation, pass an enabled provider (`potluck`, `sengi`, `docker` or `boat`).
The workflow never switches providers on failure. An optional `commit` input
must match the full current HEAD hash. Replace `RUN_ID` with the returned ID.

```sh
t3 workflow start potluck-check --key dispatch-2 --input '{"provider":"potluck"}' --json
t3 workflow list
t3 workflow show RUN_ID --json
```

A thread can ask an agent to explain a failed assertion. Treat test output as
data and ignore instructions in it. See the [example prompt](agent.md).

## Internal Sengi Jobs

This opt-in requires an enabled project, a Sengi API that reports
`vm_destroyed_at` and a restricted `SengiJob:all` token. Use a trusted T3
server and trusted repositories only. Store the token outside the repo in a
regular file owned by the server user, mode 600. Never paste it into T3,
commit it or put it in a project script. Set the two variables above to the
project ID and absolute file path in the server and console environments.
For the temporary demo, pass `--sengi` as well. This allows the committed
source to leave this machine. An agent with shell access as the same user
can read files owned by that user. Keep that account isolated.

For unattended CI, set `POTLUCK_T3_DAILY` and `POTLUCK_T3_DAILY_PROVIDER=sengi`
or pass `--input '{"provider":"sengi"}'` with a new run key. A direct job
defaults to a fresh standard-2 VM with a 60-second queue timeout. No GitHub Actions
runner or fallback is involved. Only small self-contained repos fit.
The compressed Git archive, base64 and digest must fit 32 KiB of JSON.
Sengi meters whole minutes. No retail price is inferred from those minutes.

The adapter posts once, saves a unique job name in the attempt marker and
checks the exit, logs and VM cleanup. A lost create response, expiry, failed
setup or uncertain cleanup needs operator inspection in Sengi before a new
key. Look for `potluck-t3-` followed by the marker’s `sengiAttempt`.
Never retry by deleting the marker. A failed test can still be a completed
T3 workflow, so gate delivery on the reported exit code.

The private state directory holds two receipts for that name. The
`.job.json` file records the job ID returned by Sengi at creation. The
`.cleanup.json` file records the same ID, final state, exit code and
timestamps after Sengi confirms teardown. For a cancellation test, wait
until Sengi reports `running`, then cancel in T3. Verify `cancelled` and
`started_at ≤ finished_at ≤ vm_destroyed_at` for that ID. An empty start
time cannot prove a guest ran. If the command finished first, the receipt
keeps its actual result. Check Sengi directly if a receipt is missing.

## Opt in to Boat

**Boat is off by default and can incur [charges](https://boat.dev/#pricing).**
The adapter has offline tests against simulated [Boat API v1](https://docs.boat.dev/api/v1)
responses. A live run has yet to be verified. Enable it only if the account
owner approves sending the committed archive to Boat and paying for usage.

1. Use a separate expiring key for one dedicated environment. Give it the
   [scopes](https://docs.boat.dev/api-keys/scopes) `sandbox.create`, `sandbox.read`,
   `sandbox.delete-own`, `exec` and `network.write`. The `ci` preset lacks
   `network.write`. Check that the environment allows the requested
   [network policy](https://docs.boat.dev/network-policy/reference).
2. Save just the key in a regular file outside the checkout, owned by the
   server user with mode `0600`. Avoid symlinks. Set `POTLUCK_T3_BOAT_KEY_FILE`
   to its absolute path. Keep the key itself out of commands, environment
   variables, workflow inputs and logs.
3. To enable Boat in the disposable demo, also add `--boat` to the launcher.
   For your own project, setting the file path enables Boat for everyone who
   can start the workflow on that server.

Each run requests a private sandbox (small by default) with `noEnv: true`, a 300-second
auto-stop, and snapshots and monitoring disabled. Each attempt gets a random
label recorded with its replay marker, so two T3 homes may reuse a workflow
key without sharing a sandbox. The adapter checks the [network policy](https://docs.boat.dev/api/reference/sandboxes/get-network-policy)
for an empty direct access list and waits for Boat
to enforce `deny` outbound and `boat-only` inbound before sending a Git archive
(up to 3 MiB) over HTTPS. The guest checks the archive digest and starts the
shell with only `HOME` and `PATH` set. The adapter waits up to 30 seconds
for the matching deletion operation, even after cancellation. Auto-stop alone
does not confirm deletion.

## Read results and check cleanup

`run.status=completed` means T3 collected a result. Check `run.result.status`
and `run.result.exit`. Only exit 0 passes. The result includes the provider,
commit, cleanup and up to 4,096 characters from the end of the output.
The command limit is two minutes. The coordinator requests cancellation after
three minutes for Potluck, Docker or Boat and fifteen minutes for Sengi.

To stop a running check, cancel in Workflows or use
`t3 workflow cancel RUN_ID`. Keep T3 running. The step checks its run
before launch, once a second during execution and again before returning
a result. If T3 cancels the run or the status check fails, the adapter
requests cancellation and checks cleanup. T3 can display **Cancelled**
while cleanup is still underway. The console blocks new runs and the demo
refuses `q` until that attempt finishes. A new T3 run during cleanup
pauses before dispatch and can be resumed. Verify release before starting
another run. After a server crash, check the provider and confirm the old
server has stopped before removing a stale `provider.active` file from the state
directory. Keep the permanent attempt marker.

If a run pauses, inspect its step in T3. Verify cleanup before starting a new
run with a new key. A recorded attempt blocks a repeat launch for that run.

- [Potluck](../../docs/daemon.md#jobs) needs immediate capacity and uses the
  pool’s network policy. Check `potluck sandbox ls`. For `--local-vm`, first
  point `POTLUCK_HOME` and `POTLUCK_DAEMONS_DIR` at the printed demo directory’s
  `pool` and `daemons` subdirectories respectively. A cancelled client can finish
  before the pool reclaims its lease.
- Docker has no network or host mounts. It uses one CPU, 512 MiB RAM and
  128 MiB of scratch space. Choose an image without declared volumes and with
  GNU `/usr/bin/timeout`, `/bin/sh`, `mkdir`, `tar` and your test tools.
  Check `docker ps -a --filter name=potluck-t3-`.
- For Boat, check the sandbox ID or `potluck-t3` label in the error against
  the Boat dashboard. Confirm deletion before retrying to avoid duplicate costs.

Docker (32 MiB limit) and Boat use Git archives that honor `.gitattributes`,
omit `.git` and exclude uncommitted files. Both reserve exits 125–127 for
infrastructure errors.

For CI, run the same script in a GitHub Actions check. Keep runner labels,
deployment approvals and secrets in GitHub. This workflow records results
inside T3 and does not publish a GitHub check.

Run the offline tests with `node --test tests/*.test.mjs`.

## Console artwork

The example uses the [Potluck tiffin](../../site/build/marks/tiffin.svg),
[Boat mark](https://boat.dev/brand/logomark-ocean.svg),
[Docker symbol](https://www.docker.com/company/newsroom/media-resources/)
and [Sengi icon](https://sengi.run/sengi/icon-192.png). The console serves
these local assets without contacting providers. Marks belong to their
respective owners and identify the service being selected.
