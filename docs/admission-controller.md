# The admission controller

For a Linux host that lends sandboxes and also does other work: a CI pool, a database, its owner's builds.

`potluck admission serve` is a small service on that host. Before a sandbox (a *box*) starts, Potluck asks it for a
**lease**: room for so many processors and so much memory. It answers yes or no from three things:

- how busy the host really is (its **guards**: memory, processors, disk, network);
- how much of the host the boxes may have (their **share**), and what they hold already;
- what the host's other work says it needs (each such program is a **tenant**, and tenants come first).

It can also take a lease back. The box then ends as `reclaimed`, which is never billed, and its caller may run it
again. A host that does nothing but lend needs none of this.

What it does not do: it does not watch or limit the other work, start or stop boxes itself, or speak for more than
one host.

It supports one kind of host for now: **Linux, with boxes run by the root Docker service** (`docker.service` under
systemd). Rootless Docker, Podman, virtual machines and macOS are not supported.

The calls Potluck makes, and what each answer means, are in [hosts.md](hosts.md#admission-controllers). Any program
that answers them can take this one's place.

## Set it up

Run these as root on the host.

1. Make the two directories and the tokens. A token is any line of random text, each its own:

   ```sh
   install -d -m 0700 /etc/admission /var/lib/admission
   umask 077
   openssl rand -hex 32 > /etc/admission/lease-token
   openssl rand -hex 32 > /etc/admission/ci-token
   ```

2. Write `/etc/admission/admission.toml` ([below](#the-config)).
3. Check it. This changes nothing, and prints one line for each problem:

   ```sh
   potluck admission check --config /etc/admission/admission.toml
   ```

4. [Run it as a service](#run-it-as-a-service).
5. Make every tenant [say what it needs](#tell-it-what-a-tenant-needs). Until all of them have, no lease is given.
6. Look at it: `potluck admission status --config /etc/admission/admission.toml`.
7. As the user who lends, point Potluck at it. That user needs a copy of the lease token that only it can read
   (mode `0600`):

   ```sh
   potluck host --admission-url http://127.0.0.1:9000 --admission-token-file ~/.config/admission-token --admission-ttl-s 600
   ```

   Add these flags to the `potluck host` command you lend with. From then on no box starts without a lease: when the
   controller is down, nothing new starts.

## The config

A whole example, for a host of 128 GiB and 32 processors. There are no defaults for limits: a required key left out,
a key it does not know and a value that cannot work are all errors. What is marked optional is off when left out.

```toml
[listen]
addr = "127.0.0.1:9000"                    # an IP address and a port
token_file = "/etc/admission/lease-token"  # what Potluck sends; the file's mode is 0600. Optional on a loopback
                                           # address, where leaving it out lets every program of the host in, by an
                                           # IP address or `localhost` only: any other host name gets a 403

[leases]
file = "/var/lib/admission/leases.json"    # the leases, kept over a restart; its directory must exist

[docker]
list_wait_s = 3          # the longest one listing of the boxes may take. Leases renew meanwhile

[readings]
look_every_s = 3         # the pause between two looks at the host
max_age_s = 10           # no new lease on readings older than this; over look_every_s + list_wait_s
window_s = 20            # what the cpu, iowait and net readings are averaged over; required with any of them

# The guards. Each is optional. One closes at `close` or above and opens again below `reopen`. While any is closed,
# or cannot be read, no new lease is given.
[[guard]]
name = "mem"             # memory in use, percent. The file cache counts as free
close = 70
reopen = 65
[[guard]]
name = "cpu"             # processors busy, percent
close = 85
reopen = 70
[[guard]]
name = "cpu_pressure"    # percent of the last minute in which some task waited for a processor
close = 40
reopen = 25
busy_close = 60          # optional, both or neither: pressure counts only once processors are this busy (percent),
busy_reopen = 50         # and until they are below this
[[guard]]
name = "iowait"          # processor time idle while waiting for the disk, percent
close = 30
reopen = 15
[[guard]]
name = "net"             # what one interface receives, Mbit/s
interface = "eth0"
close = 200
reopen = 150

# The other work, one table for each program. Optional.
[[tenant]]
name = "the CI pool"                       # shown when it is why a box was refused
token_file = "/etc/admission/ci-token"     # its own token, mode 0600
max_age_s = 15                             # no new lease once its last statement is older than this

[boxes]
share_mem_pct = 40       # the most all boxes together may hold, in percent of the host's memory
share_vcpu_pct = 40      # and of its processors
reserve_mem_mib = 8192   # optional, both or neither, and needs the mem guard: a part of the share the tenants do
reserve_vcpu = 4         # not plan on. Boxes get it even while a tenant waits, if the real memory is there
gap_mem_mib = 1024       # required with a [[tenant]]: memory a new lease leaves free beyond what the tenants need.
                         # Too small, and a box that just fits is taken back at the next small change
protected = 1            # optional: this many of the oldest leases are not taken back for a tenant's need
spared_by = ["net"]      # optional: nor for these guards
usage_max_age_s = 20     # no new lease on a listing of the boxes older than this; over look_every_s + list_wait_s
ttl_max_s = 1800         # the longest lease; at least the --admission-ttl-s Potluck lends with
retry_s = 20             # how long a refused box is told to wait before it asks again, at least

# Take leases back while a guard is closed. Optional: without it a closed guard only refuses.
[reclaim]
every_s = 10             # at most one lease in this time, the newest first
cooldown_s = 300         # optional: every guard must then stay open this long before the next new lease

# Give new boxes out no faster than the network can take their downloads. Optional; needs the net guard.
[pacing]
admit_pct = 60           # new leases may plan on this much of the net guard's `close`
per_box_mbit = 30        # what one new box is expected to add
ramp_s = 60              # how long a box counts as new
hold_box_mbit = 90       # optional: during the cooldown one box at a time may still start with this much room free
```

Set the guards from what the host shows when it is healthy and busy, not from this example. `status` prints every
reading beside its limits.

### Changing it

- A changed config or token file is noticed within a few looks. `SIGHUP` (`systemctl reload`) takes it at once.
- One that does not load changes nothing: the last good config stays, and leases go on renewing. No new lease is
  given until the file is right again; `status` says why.
- `listen.addr`, `leases.file` and `docker.list_wait_s` need a restart. Until then a file with a new value for one of
  them counts as one that does not load.
- **A new lease token ends the boxes that run.** Each box keeps the token it started with, so its lease stops
  renewing and lapses. Change that token while no box runs, then run `potluck host` again with the new one.
- Try a change on another machine first with `check --file-only`, which looks at the config file alone, or with
  [`simulate`](#try-a-config-without-a-host).

## Run it as a service

`/etc/systemd/system/admission.service`:

```ini
[Unit]
Description=Potluck admission controller
After=network-online.target docker.service
Wants=network-online.target

[Service]
ExecStart=/usr/local/sbin/potluck admission serve --config /etc/admission/admission.toml
ExecReload=/bin/kill -HUP $MAINPID
Restart=always
RestartSec=2

[Install]
WantedBy=multi-user.target
```

```sh
install -o root -g root -m 0755 ~lender/.local/bin/potluck /usr/local/sbin/potluck
systemctl daemon-reload && systemctl enable --now admission
```

- It runs as root, so give it a copy of `potluck` that only root can change, not the one in a user's directory.
  Copy again after an update.
- `sudo` must be installed: even as root it is how Potluck checks that the Docker socket is this host's own.
- Leave out unit options that give the service its own view of the files or forbid `sudo`, such as `PrivateTmp`,
  `ProtectSystem`, `ProtectHome` and `NoNewPrivileges`. The Docker check then fails, and no lease is given.
- A restart ends no lease: they are in the lease file, and boxes try their renewals again. A box renews
  only once a third of its lease TTL (`--admission-ttl-s`) has passed, so when the service stops a lease may have as
  little as two thirds left. Keep the service down for well under that, or leases lapse and their boxes end.
- After a start no lease is given until it has looked at the host and every tenant has made a statement. The net,
  cpu and iowait guards also need a second look.
- After a restart the cooldown holds, from the lease file. With a net, cpu or iowait guard it starts from its
  beginning: they cannot be read at the first look, so nobody knows that they stayed open.
- A lease file that is torn (not whole JSON) stops the service from starting, and the journal names the file. What it
  held is lost: every lease, the cooldown and which guards were closed. Move the file away and start the service
  again; it then knows no lease. Every box that still runs ends once it next tries to renew. Until then a listed box
  counts against the share, like any box without a lease.
- Only one controller can hold a lease file. A second one says so and exits.
- What it does goes to stderr, so `journalctl -u admission` has every lease given, refused and taken back. No token is
  ever in it.

## Tell it what a tenant needs

Each tenant sends its whole state, often: every few seconds, well inside its `max_age_s`. Its token says which tenant
it is. All ten numbers are required; `pause` is optional.

Any user of the host can read a command's arguments, so keep the token out of them. Write the header to a file once,
and again whenever the token changes (`printf` is part of the shell, not a command of its own):

```sh
(umask 077; { printf 'Authorization: Bearer '; cat /etc/admission/ci-token; } > /etc/admission/ci-header)
```

```sh
curl -sS -X PUT http://127.0.0.1:9000/statement \
  -H @/etc/admission/ci-header \
  -d '{"held":  {"memory_mib": 32768, "vcpu": 8},
       "need":  {"memory_mib": 8192,  "vcpu": 4},
       "spare": {"memory_mib": 0,     "vcpu": 0},
       "room":  {"memory_mib": 118784, "vcpu": 30},
       "grow_mib": 12000}'
```

| Field | What the tenant says |
|---|---|
| `held` | what its running work holds now |
| `need` | what it waits for beyond that: its queue, with any room it always wants free. **Leases are taken back for this**, the newest first |
| `spare` | what it may start before its next statement, also in place of work that ends. No lease is given from it, and none is taken back for it |
| `room` | the most its work and all boxes may hold together: the host, less what the system needs |
| `grow_mib` | the real memory its running work has not used yet but still may |
| `pause` | left out, or why no new box may start now, on one line: `"pause": "40 machines are starting"`. It holds inside the reserve too. No lease is taken back for it and renewals go on. It ends with the next statement without it. Whoever asks for a box is told this text, so put nothing private in it. An empty one is an error |

These are totals, not changes, so a statement that is lost or sent twice does no harm. A tenant with nothing to run
still sends zeros for `held`, `need`, `spare` and `grow_mib`. A new statement counts against new leases at once,
beside the host's memory as read when it comes in, so send it as soon as its numbers are taken.
Leases are taken back for it, and room it gives up is given out, at the next look. One that goes silent costs no box its lease; it only
stops new ones.

The answer is what the boxes take, for the tenant to leave free:

```json
{"held": {"memory_mib": 16384, "vcpu": 4}, "reserve": {"memory_mib": 8192, "vcpu": 4}, "grow_mib": 9100, "listed_at": "2030-01-02T03:04:05Z"}
```

In memory and in processors, count the larger of `held` and `reserve` as taken. `grow_mib` is the real memory the boxes
may still take. `listed_at` is when they were last listed; it is left out before the first listing.

`400` says what is wrong with a statement and `401` that the token is no tenant's. `503` means the controller is
stopping: send the next one as usual.

If a tenant runs in a container or on another machine, set `listen.addr` to an address it can reach. The calls are
plain HTTP, so use only a network you trust.

## See why a box was refused

The caller is told the reason with the refusal. On the host:

```sh
potluck admission status --config /etc/admission/admission.toml   # add --json for a program
journalctl -u admission | grep refused                            # the ones before
```

`status` shows the config in effect and its sha256, the last refusal, every guard with its reading, every tenant with
its last statement, and every lease. If the config file no longer parses, name the controller instead:
`status --url http://127.0.0.1:9000 --token-file /etc/admission/lease-token`.

| The reason says | What to look at |
|---|---|
| `this host is closed to new boxes: ...` | that guard's row: its reading and its limits, or why it cannot be read |
| `... is not measured yet` | nothing: a rate needs two looks. It passes in seconds |
| `<tenant> has not said lately what it needs of this host` | the tenant's sender: `STATED` is too old |
| `<tenant> needs this host's room now` | the tenant's `need` |
| `<tenant> wants no new box started now: ...` | the tenant's `pause`: the reason is its own |
| `no room for boxes is left on this host after <tenant>` | the tenant's `held`, `need`, `spare` and `room`, and `gap_mem_mib` |
| `this host's memory cannot be read` | `/proc/meminfo` on the host: the reading taken with the last statement failed. The next statement or look reads it again |
| `this host's memory has no room left for the box` | the `mem` reading: memory could pass its limit once everything has grown |
| `the boxes' share of this host's memory is full`, or `processors` | the leases, and `share_mem_pct` or `share_vcpu_pct` |
| `the box is larger than the boxes' share of this host` | the size asked for: it can never fit |
| `this host is settling after it took a box's room back` | `cooldown`, and `cooldown_s` |
| `this host is letting its uplink settle between new boxes` | `[pacing]` |
| `this host cannot list its boxes now` | the journal's `the boxes cannot be listed`, then `check` |
| `this host has not been measured in the last few seconds` | the journal, and whether the host is badly overloaded |
| `this host's controller is starting` | nothing: it passes with the first look |
| a config that does not load, or `this host cannot save its leases` | `status` and `check` name the file |

## Try a config without a host

`simulate` plays a scenario against a config, on a clock of its own. It reads nothing of the machine it runs on, so it
works anywhere, in CI too.

```sh
potluck admission simulate --config admission.toml --scenario busy-evening.jsonl
```

A scenario is JSON objects, one after another, each a step. One that decides nothing is an error. This one gives a lease and takes it back when the CI pool
needs the room, with the config above:

```json
{"host": {"memory_mib": 131072, "vcpu": 32}, "readings": {"mem": 20, "cpu": 10, "cpu_pressure": 5, "iowait": 1, "net": 10}, "boxes": []}
{"statements": {"the CI pool": {"held": {"memory_mib": 0, "vcpu": 0}, "need": {"memory_mib": 0, "vcpu": 0}, "spare": {"memory_mib": 0, "vcpu": 0}, "room": {"memory_mib": 118784, "vcpu": 30}, "grow_mib": 0}}, "look": true}
{"ask": {"holder": "zm:small/1", "vcpu": 2, "memory_mib": 8192, "ttl_s": 600}, "expect": {"status": 201}}
{"ask": {"holder": "zm:small/2", "vcpu": 4, "memory_mib": 8192, "ttl_s": 600}, "expect": {"status": 201}}
{"wait_s": 5, "statements": {"the CI pool": {"held": {"memory_mib": 65536, "vcpu": 16}, "need": {"memory_mib": 0, "vcpu": 10}, "spare": {"memory_mib": 0, "vcpu": 0}, "room": {"memory_mib": 118784, "vcpu": 30}, "grow_mib": 0}}, "look": true, "expect": {"wanted_back": {"zm:small/2": "the CI pool needs this host's room"}}}
{"renew": {"holder": "zm:small/2"}, "expect": {"status": 410}}
```

Within a step things happen in this order. Every key is optional but `host`, which the first step has and no other.

| Key | What it does |
|---|---|
| `note` | nothing: words for the reader |
| `host` | the host's size: `memory_mib`, `vcpu` |
| `wait_s` | moves the clock by this many seconds; below 0 it is set back. Nothing else moves it |
| `config` | puts another config in effect: a whole config file as one string |
| `restart` | `true`: the controller starts again with its lease file, and has seen nothing yet |
| `readings` | what the guards read from now on, by name; `null` cannot be read. One not named stays as it was; at the start none can be read |
| `statements` | by tenant name, a statement made now, as in the call above. It counts with the `mem` reading of this step |
| `boxes` | a new listing of all boxes, which stays until the next: `run` (the part of the holder after the last `/`), `memory_mib` and `vcpu` (0: not known), `used_mib` (`null`: cannot be read) |
| `listed_s_ago` | how old that listing is |

Then a step may do one of these, and prints one line of JSON with `step` (the first is 1), `at_s` (the clock) and
`did`:

| Key | What it does | What its line adds |
|---|---|---|
| `look` | `true`: the controller looks at the host | `not_open` (guards, and what they are), `held`, `leases` (holders, oldest first), `wanted_back` (holders, and why), `cooldown_s` |
| `ask` | asks for a lease: `holder`, `vcpu`, `memory_mib`, `ttl_s` | `holder`, `status` (as over HTTP), `reason`, `retry_s`, `expires_in_s`; one that is empty is left out |
| `renew` | renews the holder's last lease: `holder`, `ttl_s` (0 or left out: as before) | the same |
| `release` | gives the holder's last lease back: `holder` | the same |

`expect` holds any of the line's keys with the values they must have. When some differ, the line gets an `expected`
with those, and the command exits 1. To compare another controller with this one, play the same file through both and
compare `status`, `retry_s` and `wanted_back`.

A longer scenario and its config are beside the source: `admitd/testdata/uplink.jsonl` and `uplink.toml`.
The other `.jsonl` files there show one rule each, all on `host.toml`.

## Go back

Take Potluck off the controller first. If you stop it first, boxes that run lose their leases, and end.

1. As the user who lends, run your `potluck host` command again with `--admission-url none` and without
   `--admission-token-file` and `--admission-ttl-s`, which it refuses beside `none`. New boxes ask nobody from now
   on, and only `potluck host`'s own `--share` limits them.
2. Boxes that already run keep their leases. Wait until `potluck admission status` lists none.
3. As root: `systemctl disable --now admission`.
4. Stop the tenants' senders, and delete `/etc/admission` and `/var/lib/admission` if you will not come back.

To go back to an older config instead, put the old file in place: it is a change like any other.

To go back to an older `potluck` that does not know `pause`, first make the tenants stop sending it. That controller
refuses a whole statement that has it, and gives no lease once the last good one is too old.
