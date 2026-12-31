# The pool view

One read answers a pool's machines, its sandboxes and its GitHub jobs, already joined: `GET /v0/pool/view`
(`potluck view`, and the MCP tool `pool_view`). A monitor, a dashboard or a harness reads it instead of joining
`target ls --describe`, `sandbox ls` and `runners jobs` itself. The code is `poolview/`.

## The contract

- The view only grows. A field is never renamed, removed or given another meaning; new fields may appear, so a
  reader ignores keys it does not know. `version` is `1` and changes only if that promise is broken.
- A part that cannot be read is left out and named in `unknown` (one line each, `"<part>: <why>"`: `machines`,
  `hosts`, `sandboxes`, `jobs`), never shown as empty or zero: its key (`machines`, `sandboxes`, `jobs`) is absent
  from the JSON and it writes no Prometheus series. A part known to be empty is `[]`. A failure inside the pool's
  machine (a query, a file) is `"<part>: internal error"` to everyone but that machine's owner on its socket, as
  the run-target routes answer it. A field that is not known is absent (`available`,
  `slots`, `class`, `state`, `ran_here`, a size), never a guessed value. Older machines and daemons therefore read as
  unknown: a host whose advert has no host switch or slots has none in its boxes; a job row from before the broker
  kept names and results has phase `unknown` until GitHub says more.
- Every list is sorted: machines by name, a machine's boxes by target, sandboxes newest first, jobs open first then
  ended, each by last change.
- Names from outside (GitHub's job, workflow and repository names, a host's refusal) are one line, without control
  characters, and bounded (200 characters for GitHub's names, 400 bytes for a refusal).

### Who sees what

The view is read on the pool's machine with the caller's own rights; nothing in it is wider than what the parts'
own routes answer that caller:

- `machines`: every machine lending a box binding to the pool now (as `GET /v0/run_targets` lists them), every
  machine a listed sandbox or job ran on, and, for a reader of the whole pool, each machine enrolled to lend whose
  class the owner chose (on its invite, or since) and each enrolled machine whose last beat to the pool's machine
  advertised a binding (`up: false` while it is not heard from; one that beats and lends nothing is `up` with no
  boxes when the owner chose its class, and not listed otherwise). Nothing else records that a
  member's machine with no class chosen lent: after a restart of the pool's machine it is listed again once it
  beats. An area member learns of a machine only from what it lends now.
- `sandboxes`: live boxes in areas the caller reads; another holder's only for the machine's owner and an owner or
  admin of the whole pool (as `sandbox ls --all`). At most 500, cut after that filter: a member is listed their own
  however many others hold, and told nothing of those.
- A job names the sandbox it runs in (`jobs[].sandbox`), and that sandbox the job (`sandboxes[].job_id`), only when
  the caller sees both.
- `jobs`: the jobs of GitHub accounts linked to areas the caller reads (as `runners jobs`). A caller who reads no
  such area gets `unknown: ["jobs: no GitHub account is linked to an area you read"]`, not an empty list.
- The Prometheus text is written from the same view, so its counts are the caller's too.
- The phase event goes to readers of the job's area only (`GET /v0/events` filters by project and area).

### Fields

`machines[]`: `name`; `up` (heard from in the last minute; the pool's own machine always); `class` (`trusted` or
`public`); `boxes[]` (`target`, the binding's name as sandboxes and jobs name it; `size`, `os`, `cpu`,
`memory_mb`; `available` and `why`; `slots` `{os, total, free}`); `state` (its host switch: `accepting`,
`holding`, `draining`, `closed`); `refusing` while its admission controller has no room: `reason`, `until` (ask
again then), `since` (this run of refusals began), `pushed` (times `until` came and a later one was named: a
growing number means "not while that work lasts"). A refusal whose `until` has passed is not shown.

`sandboxes[]`: `handle` (absent while the box is being made), `request_id` (the acquire's, as the target's handle
list shows it: two sandboxes starting on one target are told apart by it), `target`, `machine`, `size`, `state`
(`starting`, `running`, `stopped`) and `detail` (the run target's own state), `persist` (stopping keeps its disk),
`area`, `holder`, `created`, `started_at` (when its box last started: made, or started again after a stop; absent
while starting), `expires_at` (a stopped sandbox's disk is deleted then), `job_id` (the GitHub job the box runs or
boots for: a runner's box, which a reader counts once, as the job's). One past `expires_at` is not live.

`jobs[]`: `id`, `phase` (below), `state` (the broker's own: `waiting`, `serving`, `running`, `done`, `failed`,
`ignored`, `taken`, `lost`; detail, which may grow), `why`, `repo`, `run_id`, `name`, `workflow`, `run_attempt`,
`url`, `area`, `machine` and `target` (the box that runs or ran it: absent while it waits), `size` and `os` (that
box's; before it has one, what its labels ask for), `sandbox` (the handle of the box that runs it or boots for it),
`queued_at`, `started_at`, `ended_at`, `failed_at` (a failed job's: when the pool last gave up on it or lost its
box), `conclusion` (GitHub's), `ran_here`. Listed: every job queued or running, every one `failed` in the last day,
then up to 100 ended in the last hour and each machine's newest 5 ended in the last day (at most 320 of those), so a
quiet machine still shows what it ran; at most 2000 open ones (`job_counts.truncated` says there were more).

Job phases, one small set:

| phase | means |
| --- | --- |
| `queued` | GitHub has it waiting for a runner: the pool serves it, or a box boots for it |
| `running` | a box of the pool runs it |
| `failed` | the pool gave up serving it, or its box was taken back or lost, and GitHub has not ended it |
| `ended` | GitHub ended it: `conclusion` says how |
| `unknown` | the broker does not know (a job it does not serve, one GitHub runs elsewhere, an old row) |

`job_counts`: `queued`, `running`, `failed`, `ended` (those of the last hour), `unknown`, and `oldest_queued_at`
(when the job queued longest was heard of).

## Example

A pool of two lenders and the pool's own machine: `studio` refuses work while its owner builds, `old-laptop` has
not been heard from. Job 41 runs in a runner's box on `pool-mac`, which names it; alice's second sandbox is still
being made.

```json
{
  "version": 1,
  "pool": "bakery",
  "at": "2026-12-31T20:15:00Z",
  "job_counts": {
    "queued": 1,
    "running": 1,
    "failed": 1,
    "ended": 1,
    "unknown": 0,
    "oldest_queued_at": "2026-12-31T20:01:00Z"
  },
  "machines": [
    {
      "name": "old-laptop",
      "up": false,
      "boxes": []
    },
    {
      "name": "pool-mac",
      "up": true,
      "class": "trusted",
      "boxes": [
        {
          "target": "linux-c4m8",
          "size": "c4m8",
          "os": "linux",
          "cpu": 4,
          "memory_mb": 8192,
          "available": true,
          "slots": {
            "os": "linux",
            "total": 2,
            "free": 1
          }
        }
      ]
    },
    {
      "name": "studio",
      "up": true,
      "class": "trusted",
      "boxes": [
        {
          "target": "mac-c4m8@studio",
          "size": "c4m8-mac",
          "os": "macos",
          "cpu": 4,
          "memory_mb": 8192,
          "available": false,
          "why": "no room on this host now: the owner's build runs",
          "slots": {
            "os": "macos",
            "total": 2,
            "free": 2
          }
        }
      ],
      "state": "accepting",
      "refusing": {
        "reason": "no room on this host now: the owner's build runs",
        "until": "2026-12-31T20:20:00Z",
        "since": "2026-12-31T19:40:00Z",
        "pushed": 3
      }
    }
  ],
  "sandboxes": [
    {
      "request_id": "8b51e0a7c2-cli-7",
      "target": "linux-c4m8",
      "machine": "pool-mac",
      "size": "c4m8",
      "state": "starting",
      "detail": "acquiring",
      "area": "team",
      "holder": "human:alice",
      "created": "2026-12-31T20:14:50Z",
      "expires_at": "2026-12-31T20:24:50Z"
    },
    {
      "handle": "box:linux-c4m8/01JH0000000000000000000003",
      "request_id": "3f2a9c01de-job-41",
      "target": "linux-c4m8",
      "machine": "pool-mac",
      "size": "c4m8",
      "state": "running",
      "detail": "ready",
      "area": "team",
      "holder": "human:zm-runners",
      "created": "2026-12-31T20:01:30Z",
      "expires_at": "2026-12-31T22:01:30Z",
      "started_at": "2026-12-31T20:01:30Z",
      "job_id": 41
    },
    {
      "handle": "box:linux-c4m8/01JH0000000000000000000001",
      "target": "linux-c4m8",
      "machine": "pool-mac",
      "size": "c4m8",
      "state": "running",
      "detail": "ready",
      "area": "team",
      "holder": "human:alice",
      "created": "2026-12-31T19:00:00Z",
      "expires_at": "2026-12-31T21:00:00Z",
      "started_at": "2026-12-31T19:00:00Z"
    },
    {
      "handle": "box:mac-c4m8@studio/01JH0000000000000000000002",
      "target": "mac-c4m8@studio",
      "machine": "studio",
      "size": "c4m8-mac",
      "state": "stopped",
      "detail": "stopped",
      "persist": true,
      "area": "team",
      "holder": "human:bob",
      "created": "2026-12-31T18:00:00Z",
      "expires_at": "2027-01-07T18:00:00Z",
      "started_at": "2026-12-31T18:30:00Z"
    }
  ],
  "jobs": [
    {
      "id": 41,
      "phase": "running",
      "state": "serving",
      "repo": "acme/app",
      "run_id": 7,
      "name": "test (linux)",
      "workflow": "CI",
      "run_attempt": 1,
      "url": "https://github.com/acme/app/actions/runs/7/job/41",
      "area": "team",
      "machine": "pool-mac",
      "target": "linux-c4m8",
      "size": "c4m8",
      "os": "linux",
      "sandbox": "box:linux-c4m8/01JH0000000000000000000003",
      "queued_at": "2026-12-31T20:01:00Z",
      "started_at": "2026-12-31T20:02:00Z",
      "ran_here": true
    },
    {
      "id": 42,
      "phase": "queued",
      "state": "waiting",
      "why": "no box took it: studio is full",
      "repo": "acme/app",
      "run_id": 7,
      "name": "test (macos)",
      "workflow": "CI",
      "run_attempt": 1,
      "url": "https://github.com/acme/app/actions/runs/7/job/42",
      "area": "team",
      "size": "c4m8-mac",
      "os": "macos",
      "queued_at": "2026-12-31T20:01:00Z"
    },
    {
      "id": 39,
      "phase": "failed",
      "state": "lost",
      "why": "its box on studio was lost",
      "repo": "acme/app",
      "run_id": 6,
      "name": "build",
      "workflow": "CI",
      "run_attempt": 1,
      "url": "https://github.com/acme/app/actions/runs/6/job/39",
      "area": "team",
      "size": "c4m8-mac",
      "os": "macos",
      "queued_at": "2026-12-31T19:50:00Z",
      "started_at": "2026-12-31T19:51:00Z",
      "failed_at": "2026-12-31T19:55:00Z",
      "ran_here": true
    },
    {
      "id": 40,
      "phase": "ended",
      "state": "done",
      "repo": "acme/app",
      "run_id": 6,
      "name": "lint",
      "workflow": "CI",
      "run_attempt": 1,
      "url": "https://github.com/acme/app/actions/runs/6/job/40",
      "area": "team",
      "machine": "studio",
      "target": "mac-c4m8@studio",
      "size": "c4m8-mac",
      "os": "macos",
      "queued_at": "2026-12-31T19:50:00Z",
      "started_at": "2026-12-31T19:51:00Z",
      "ended_at": "2026-12-31T19:58:00Z",
      "conclusion": "failure",
      "ran_here": true
    },
    {
      "id": 30,
      "phase": "ended",
      "state": "done",
      "repo": "acme/app",
      "run_id": 3,
      "name": "lint",
      "workflow": "CI",
      "run_attempt": 1,
      "url": "https://github.com/acme/app/actions/runs/3/job/30",
      "area": "team",
      "machine": "pool-mac",
      "target": "linux-c4m8",
      "size": "c4m8",
      "os": "linux",
      "queued_at": "2026-12-31T09:00:00Z",
      "started_at": "2026-12-31T09:01:00Z",
      "ended_at": "2026-12-31T09:04:00Z",
      "conclusion": "success",
      "ran_here": true
    }
  ]
}
```

## Formats

`?format=` (or `potluck view --format`) picks how the view is written: `json` (the default) is the view itself,
`prometheus` its numbers as Prometheus text (exposition format 0.0.4). Each format is one pure function from the
view to bytes in `poolview.Formats`; the route and the command read that table. The MCP tool `pool_view` does not:
it answers the view's JSON with its sandboxes and jobs cut to `limit` (default 50, at most 500; newest sandboxes,
open jobs first), a `cut` object saying how many of each were left out, and the whole view's `job_counts`.

The Prometheus text is gauges whose labels are only `pool`, `machine`, `os`, `state`, `phase` and `part`: never a
job, handle, repository or holder. `os` is `linux`, `macos` (a driver's `darwin` too), `windows` or `other`, so a
lender's words never make a series of their own; a label is one line of at most 128 bytes, and two names that clean
to one label are one series. A part the view does not know writes no series (`potluck_pool_unknown{part=...}` is
`1` instead), so an alert on it sees no data, not a zero. A lender's size and OS words are made one line and at most
64 bytes where its advert is taken in, for every reader.

| metric | labels |
| --- | --- |
| `potluck_pool_machine_up` | `machine` |
| `potluck_pool_machine_refusing` | `machine` (up machines only) |
| `potluck_pool_machine_slots`, `potluck_pool_machine_slots_free` | `machine`, `os` |
| `potluck_pool_sandboxes` | `machine`, `state` (a box that runs a listed job is counted as the job's, not here) |
| `potluck_pool_jobs` | `phase` (`ended`: the last hour's) |
| `potluck_pool_machine_jobs_running` | `machine` |
| `potluck_pool_job_queued_oldest_seconds` | |
| `potluck_pool_jobs_truncated` | |
| `potluck_pool_unknown` | `part` |

An alert for jobs that have waited over ten minutes:

```yaml
- alert: PotluckJobsWaiting
  expr: potluck_pool_job_queued_oldest_seconds > 600
  for: 2m
```

## The phase event

When a job's phase changes, `GET /v0/events` carries `dev.zm.pool.job_phase` (data: `pool`, `job_id`, `repo`,
`name`, `from`, `phase`; `from` is `""` for a job first seen), on the pool's project and the job's area. The broker
reads the phases every 5 seconds, from the same rows the view reads: the open jobs through the state index, the rows written since the last read, and the jobs it follows
that left the open states without ending (at most 4000, for a day after their last change), so a read costs in
proportion to the open jobs, not to the 30 days of rows the broker keeps. Each change is sent once: a job first seen
already ended is sent once, if the pool served it and its row is new; a job the broker ignored (not the pool's to
serve) never; a waiting job's row is rewritten on each retry, but its phase is not, so that sends nothing. The event
is live: delivered to streams open now, never stored or replayed. It says "read the view again", and the view is
what is true; stored, three rows a job would fill a team pool's event log and its copies on every member. A reader
therefore reads the view when it connects (and after a reconnect), then again on each event, with a slow poll (a
few minutes) as a fallback. The first read after the broker starts only learns the phases: a change while it was
down sends no event.

## From a member's machine and in another program

The route has a row for teamlink's proxy: on a member's machine, a read that names a pool it joined (`?project=`,
the pool flag, or the checkout) goes to the machine that runs the pool, which answers from its own services.
A program that mounts Potluck's commands (`docs/mounting.md`) gets `view` with the others, and a daemon wired with
`wiring.Compute` serves the route. A daemon from before the view answers "no route"; the command then says the
pool's machine (or this one) is older, and names the commands that show its parts.

## Cost

One view is one `GET /v0/run_targets?describe=1` (other machines' bindings come from their last advert, held in
memory, so a machine that is away costs nothing and holds nothing up; the pool machine's own drivers are asked at
once, each within 5 seconds, and a slower one shows its boxes as not known, never another machine as down), one
query of live boxes, and the broker's job rows: the open ones through the state index, the ended ones through the
end time's. With 100 open jobs, a view and a phase read take the same with 100,000 older rows kept as with none
(measured: the phase read 0.4 ms either way). It is cheap enough to read every 30 seconds.

## A new consumer

A harness that wants "what runs on machine `studio`" reads one view and filters it:

```sh
potluck view --format json | jq '{sandboxes: [.sandboxes[] | select(.machine == "studio" and .state == "running") | .handle],
  jobs: [.jobs[]? | select(.machine == "studio" and .phase == "running") | .url]}'
```

A node exporter's textfile collector serves the Prometheus text with no daemon port opened:

```sh
potluck view --format prometheus > /var/lib/node_exporter/textfile/potluck.prom.tmp &&
  mv /var/lib/node_exporter/textfile/potluck.prom.tmp /var/lib/node_exporter/textfile/potluck.prom
```

A new output format (CSV, say) is a function `func(poolview.View) ([]byte, error)` and one entry in
`poolview.Formats` with its name and media type; nothing else changes.
