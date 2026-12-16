# Box networking

How a Potluck box gets a network: so a sandbox can reach the internet (trusted machines open egress; public
machines, later, an allowlist) and never the lending machine or its LAN. The driver's side of the contract (the
`net` argument and capability `net-off`) is in `docs/protocol.md`, "Network". This file covers what the daemon
sends, how `potluck-driver-tart` builds the filtered network on each layer, and how `potluck doctor` and
`potluck host` check it.

## What the daemon sends

- A driver that honours `net` lists capability `net-off` (`potluck-driver-tart` on `vm=oci`).
- The daemon sends it `net` on every box acquire (`runtarget/boxnet.go`): `on` when the binding's machine is
  `trusted` (this machine's own bindings are) and the renter did not ask for `off`; else `off`.
- With `on`, the box is made on the binding's filtered network and nothing wider. On oci that is its `oci_network`:
  Potluck's `potluck-box` (below), or an owner-named one that passed `potluck host`'s net checks. `NET_RAW` is dropped and
  the box has its own resolvers, on a runner binding as on any other. A binding with network `none` stays `none`.
- So a trusted machine's sandbox or job reaches the internet (Claude's API, npm, GitHub) from the lender's IP, and
  never the lender's machine or LAN.
- With `off`, the box is made with network `none` whatever the binding's network, its checkout fetched by the host.

### The answer

- `acquire`'s answer says which the box got, `net`: `on` or `off`. It comes from the driver, which knows the
  binding's network; `potluck-driver-tart` answers it for every box (Tart and Incus boxes are `on`).
- The daemon passes it on in its acquire answer only and never stores it. `potluck sandbox create` prints it
  (`net=on`).
- Fail closed: when the daemon sent `off` and the answer's `net` is not exactly `off` (missing, or `on`: say a host
  put back an older driver while its last advert still lists `net-off`), the daemon releases the box and answers
  `internal`, as for an image off the pin.

### Public machines

A public machine's box gets `off`. No egress allowlist exists yet, so until one does a public machine's oci box has
no network. An allowlist would be a binding key the lender sets.

### Rules on requests and classes

- `net` is part of the request: `on` and unset are the same request, and a `request_id` reused with the other is
  `conflict` at the daemon (the driver answers `bad_request`).
- The class is read at `acquire` only. A machine demoted from `trusted` keeps its existing boxes' network until they
  end (`renew` does not check again), and a `request_id` retried after the class changed is refused as a different
  net.

### Drivers without net-off

A driver without `net-off` (Tart, whose Softnet gives every box egress; Incus; any older driver) is sent no `net`
and keeps its own rule. `net` `off` to it is `bad_request` before it is called, and placement (`potluck sandbox
create --net off`, `potluck run --net off`) skips it with the
reason.

### How code gets in

Unchanged by the network: the binding's checkout comes through the host on a runner binding (a box fetches for
itself only on a binding without `runner_dir` set to `fetch=guest`), and the renter's own commit comes as a bundle
through `exec` (`docs/daemon.md`, "Code from the renter"). So no host ever fetches a URL a renter chose.

## The potluck-box network (oci, docker)

Potluck's filtered network is a docker network named `potluck-box` on the bridge `br-potluckbox`, subnet
`10.199.0.0/24`, whose filter is installed by a systemd unit, `potluck-box-net.service` (`hostprobe/boxnet.go`).

A machine set up when Potluck was still zm has the same network under zm's names: `zm-box`, `br-zmbox` and
`zm-box-net.service`. Doctor reads those names where that is what the machine has (the new ones absent), checks them
the same way, and prints its steps under them, so a lender keeps working with live boxes on it. The two use one
subnet and one filter, so doctor never makes the new network beside the old. Rolling a machine to the new names is
the owner's, at a time with no box running on it:

1. note the cap if there is one (`potluck host doctor` prints it; it lives in the old unit file);
2. `sudo systemctl disable --now zm-box-net.service` and `sudo rm /etc/systemd/system/zm-box-net.service`;
3. `docker network rm zm-box` (docker refuses while a box is on it); the old iptables rules name a bridge that is
   gone, harm nothing, and end at the next reboot;
4. `potluck host doctor`, whose root line now makes `potluck-box`; run it, then share again (with `--net-mbit` for
   the cap), which rebinds `oci_network` to the new name.

Until step 4, a binding that names `oci_network` `zm-box` keeps starting boxes while the old unit is `active`.

### What doctor checks

`potluck doctor` (docker only) looks for the network, readable without root. `docker network inspect` must show
exactly what Potluck makes:

- driver bridge, IPv4 only, not internal, ingress or config-only;
- IPAM subnet `10.199.0.0/24` alone, gateway unset or `10.199.0.1`;
- driver options exactly `com.docker.network.bridge.name=br-potluckbox` (`br-zmbox` under the old names) and
  `com.docker.network.bridge.enable_icc=false`, plus `enable_ipv4=true` and `enable_ipv6=false` if Docker records
  them.

Any other option (a gateway mode, masquerading off, trusted host interfaces) is not Potluck's network and is named.

Its filter unit `potluck-box-net.service` must be `active` (`systemctl is-active`):

- When the unit is missing or inactive, doctor says so (the layer stays ready: boxes then serve jobs only, and
  sandboxes have no internet), and adds to its one root line the steps that write that systemd oneshot unit, enable
  it and restart it.
- When it is `failed`, doctor names the last line of its journal (`journalctl -u`, when readable; for example a
  subnet already in use) and `sudo systemctl restart potluck-box-net.service`, not the root line again.

### The filter unit

- The unit runs only `sh`, `iptables`, `ip6tables`, `sysctl` and `docker`, never Potluck.
- Every `iptables` and `ip6tables` call waits for the xtables lock (`-w`). Each rule, one address apiece, is checked
  (`-C`) and inserted only when missing, so a re-run, as on each Docker restart, never opens a gap or doubles one.
- The rules go in the raw table's `PREROUTING`, the first hook a packet from the bridge meets, where no other
  daemon's ACCEPT precedes it. (tailscaled inserts its `ts-forward`, ending `-o tailscale0 -j ACCEPT`, and
  `ts-input` at position 1 of the filter table's `FORWARD` and `INPUT` whenever it starts, which would outrun rules
  there.)
- It drops, from `br-potluckbox`:
  - tcp 25, 465, 587 and 2525, to anywhere;
  - any address of this machine (`-m addrtype --dst-type LOCAL`) or broadcast address (`--dst-type BROADCAST`);
  - 0/8, 10/8, 100.64/10, 127/8, 168.63.129.16/32, 169.254/16, 172.16/12, 192.0.0/24, 192.168/16, 198.18/15, 224/4
    and 240/4;
  - and, where the host has IPv6 (`/proc/sys/net/ipv6`), every IPv6 packet.
- It then makes the network if it is missing (after the rules, so a unit that failed part way leaves no new network)
  and, with IPv6, sets the bridge's `disable_ipv6`.
- iptables rules end at reboot, so the unit is `WantedBy=` and `PartOf=` `docker.service`, `After=` it (and
  `Requires=` it): it runs whenever Docker starts.

### The public unit

The router in front of the machine also answers at the machine's public address, which none of those rules names
("The public address", below). A second root unit keeps a box on the network from it: `potluck-box-public.service`
(`zm-box-public.service` under the old names; `hostprobe/boxpublic.go`).

- It runs `/usr/local/libexec/potluck-box-public`, a script that runs only `sh`, `nft`, `awk`, `setpriv` and
  coreutils, never Potluck. The script keeps an nftables table of its own (`ip potluck_box_public`, or `zm_box_public`) whose chain,
  at `prerouting` priority -300 (before Docker's and every other daemon's rules), drops what `br-potluckbox` sends to
  an address in its set `public`. An accept elsewhere does not undo a drop there.
- The set's addresses are the ones `potluck-driver-tart` keeps in `public-addresses.json` under the cache directory
  of the user who ran doctor: `$HOME/.cache/potluck/`, whatever `XDG_CACHE_HOME` says, since the daemon runs the
  driver with `HOME` alone. The unit names that file and that user's uid and gid, so doctor must run as the daemon's
  user with its `HOME` (run as root, it gives no unit). That user can put anything at the path, a link included, at
  any moment, so root never opens it: the script reads it each second as that uid and gid with no other groups
  (`setpriv`), and so gets only what that user could read anyway. It checks what it read whole: a plain file under 4 KiB, an `"addrs"` list of at most 8 IPv4
  addresses as the driver writes them, none in the ranges of "The filter unit". A file that is not that changes
  nothing: the set keeps what it held. Once the kernel holds them, it writes them to
  `/run/potluck-box-public/potluck-box`, one a line, which anyone can read.
- Each second it checks that its set is there. When it is gone (an `nft flush ruleset`, as Debian's `nftables` unit
  runs on restart), it removes the stamp, loads the table again at once, and writes the stamp again once the kept
  file's addresses are back in the set. So the driver starts no box while the set is empty. It also loads the table
  again every 15 s. The unit restarts whenever the script ends, and its table stays in the kernel while it is stopped.
- Before a box starts on the network, `potluck-driver-tart` learns the address (as for Tart and cloudhv) and waits up
  to 5 s for the unit to list it as loaded. Not known, not loaded, or the unit installed and not `active`: the box
  does not start (it fails closed). An empty set blocks nothing more than the filter unit, never less.
- A machine whose network was set up before this unit existed has no file for it: the driver starts boxes there as
  before, kept from what the filter unit names and not from this address. `potluck doctor` warns of it, and of an
  installed unit that is not this Potluck's (an older unit, an unknown script, or another user's file), stopped or
  failed, and prints the root line that installs or rolls it, under whichever names the machine has. `potluck host`, sharing
  runner boxes on that network, adds the same steps to its root line. A network made now gets the unit in the same
  root line that makes it. A unit running an earlier release's script (`boxPublicOlder` in `hostprobe/boxpublic.go`)
  blocks while its table is in place, so doctor counts it, but after a firewall reset it can leave boxes unprotected
  for a while: doctor warns it is an older version with the root line that updates it, and `potluck host` adds the
  same steps.

### Fail closed, and what goes unseen

- `potluck-driver-tart` makes no box on `potluck-box` (or `zm-box`) unless that network's unit is `active`, and, where
  its public unit is installed, that unit has loaded this machine's public address. The acquire is then
  `unavailable` and names `--net off` (or the public address).
- Potluck cannot read the rules without root, so what removes them while the unit stays active goes unseen: a
  firewalld reload on firewalld's iptables backend, an `nft flush ruleset` (iptables-nft keeps its tables in
  nftables), an `iptables -t raw -F`. Restart the unit after one.
- The same resets remove Docker's own forwarding and NAT rules for the network, and then no box on it reaches the
  internet. `potluck doctor`, and `potluck host` after its pulls, run one short box on the network: the default
  image, the binding's runtime, and the default resolvers a box gets (1.1.1.1 and 8.8.8.8; the check does not read
  `oci_dns`). A box that fails is tried once more. If it still cannot open `github.com:443`, this machine opens it
  itself and asks those resolvers for it (an NS query, which `/etc/hosts` cannot answer). If both work, they say so,
  with the fix: as root, `systemctl restart docker`. That ends every running container, boxes included, puts back
  Docker's rules and, through `PartOf=`, re-runs the network's unit. If this machine cannot open the address, they say
  to fix its own connection; if it can but those resolvers do not answer, they say its network most likely blocks
  them, and name no restart. The check only reports: it pauses and stops nothing, and
  conformance still decides what `potluck host` binds (`hostprobe/boxreach.go`).
- A machine shared without the network binds network `none`, so its sandboxes have no internet, and `doctor` says
  so.

## What potluck host binds

### Runner boxes

On oci a runner must reach GitHub, which a box on network `none` cannot; the driver refuses `runner_dir` with
`oci_network` `none`.

- `potluck host` binds a runner box with `oci_network` `potluck-box` (`zm-box` where the machine has only that) when no `--oci-network` is given, with `--net-mail`
  defaulting to `smtp.gmail.com` (a submission server most networks reach, so the mail check proves something).
- On an oci binding with `runner_dir`, a box whose acquire brought a `jit_config` is made on the binding's
  `oci_network`. That holds for any `jit_config`, with or without `jit_guard`: the guard is the caller's own, its
  shape all the daemon checks, so requiring it would stop no renter and would cut off a renter's own runner, which
  the protocol allows. What bounds a renter's networked box is the network's filter, and that a `jit_config` is
  taken only on a `trusted` machine.
- So is every other box (a sandbox, a job) acquired with `net` `on`, which the daemon sends only for a `trusted`
  machine's box. A box acquired with `net` `off`, or with no `net` (an older daemon), is made with network `none`.
- Either way a runner binding's checkouts are fetched by the host (`fetch=guest` refused), and describe's network
  says so (`potluck-box (filtered by its owner) for GitHub runners and boxes acquired with net on (a trusted host's);
  none for the rest`).
- A box on any network other than `none` drops `NET_RAW` (`--cap-drop`: no forged ARP or addresses on the shared
  bridge, which a Kata guest's own kernel would allow).

### The package shelf changes no network

`potluck host --shelf-gb` adds no rule, network or port: the shelf is files on a read-only volume mounted in every box
(`/opt/potluck-cache`), which a box reads like any file and cannot write. A box's own downloads, filtered as
above, are unchanged and still run (a package not on the shelf is fetched from the registry as before). The host
fetches shelf packages itself, from `registry.npmjs.org` only and without credentials, outside the filtered
network and so outside `--net-mbit`; it paces them to `shelf_fill_mbit` ([shelf.md](shelf.md)).

### Net checks for a runner box

- For a runner box on any network, `potluck host` also passes `--net-allow github.com:443` (a runner must reach
  GitHub; with a name, the box must also resolve it).
- It passes a `--net-forbid` for the forward path past this machine, each only when it opens from here: the default
  gateway on 53, 80 or 443 (`/proc/net/route`) and Tailscale's `100.100.100.100:53`. When none opens, the result says
  the forward path is unchecked.
- The router also answers at this machine's public address ("The public address", below). Where the network's public
  unit runs, each address that opens from here is one more `--net-forbid`. Where it does not (a network set up before
  it), no check forbids it and the result says a box is not kept from it there, unless that address is this
  machine's own; the root line adds the unit.
- Conformance runs the binding's config without `runner_dir`, so its boxes (which bring no `jit_config`) are made on
  exactly the network a runner box gets; the binding carries `runner_dir`.
- A size binds only when its net checks passed, as for any named network. On a mail SKIP the error also names
  `--runner-dir none`.
- Without the network, or with `--oci-network none`, it binds the box for jobs only (no `runner_dir`) and prints why,
  with the root line.
- An owner-named `--oci-network` is used as before: the owner's word, `--net-mail` required.

## Layers other than potluck-box

### OCI with an owner-named network

With `vm=oci` there is no network unless the owner names a filtered one, whose filter, mail included, is the owner's
word. On a named network its resolvers are `oci_dns`:

- comma-separated public unicast IPs, at most 3, IPv6 only in 2000::/3;
- a private, CGNAT, loopback, link-local, multicast, documentation, Teredo, 6to4 or NAT64 one is refused, since the
  filter drops it, it can tunnel to a private address, or it is the host;
- default `1.1.1.1,8.8.8.8`;
- refused with network `none`, or one joining another namespace (`container:`, `ns:`), which keeps that namespace's
  DNS.

They are passed as `--dns` and, but for nerdctl, as a read-only bind of the box's own resolv.conf (under
`state_dir`, removed with the box) onto `/etc/resolv.conf`. That is because on a user-defined network Docker keeps
its embedded resolver `127.0.0.11`, and Podman aardvark-dns on the gateway, which a boundary runtime or the filter
cannot reach. nerdctl writes `--dns` into a resolv.conf of its own, gets `--dns-search .` so no host search domain is
copied, still copies the host's resolver options, puts slirp4netns's resolver first when rootless, and binds the
file writable.

### Tart

Tart boxes run on Softnet: Softnet's gateway blocked but DNS, outbound mail blocked (tcp 25, 465, 587 to anywhere),
multicast blocked (`224.0.0.0/4`), and every IPv4 address the Mac holds on any interface blocked, with that
interface's network and broadcast addresses (`vmhost/softnetrules.go`). Softnet on its own lets a box reach any
global address, so without that last rule a Mac with a public address on one of its interfaces (a rented or hosted
Mac, or one plugged straight into a modem) would be reached at it on every port. Softnet lets no IPv6 out of a box,
so the Mac's IPv6 addresses need no rule.

The addresses are read when each box boots; a box does not boot when they cannot be read. While a box runs, its
supervisor reads them again every second, and blocks any address the Mac has gained since (a new DHCP lease on a Mac
with a public address, an alias added by hand) for that box, in place: tart hands Softnet a control channel
(`--net-softnet-control-fd`), and Softnet replaces the running box's rules whole (`vmhost/softnetwatch.go`). When
the Mac's addresses change, the address the internet sees it at is asked for again and blocked too; when no one can
say it, it is asked again a minute later. A box's rules only grow: an address the Mac drops stays blocked for that
box until it ends. A daemon restart does not touch this, since the supervisor, not the daemon, holds the channel.
When the addresses cannot be read or Softnet does not take the rules, the box keeps the rules it has, the read is
tried again a second later, and the box's `status` says why under `isolation` until it is fixed. If Softnet has
closed the channel, the box's rules can no longer change: `status` says so until the box ends. A box is never
stopped for any of these. A box booted by an older Potluck keeps its boot-time rules until it ends.

Tart takes `--net-softnet-control-fd` from 2.34.0. A Mac with an older Tart still lends: each boot reads `tart run
--help`, and a box on a Tart without the option boots with its boot-time rules alone, so an address the Mac gains
while it runs is open to it until it ends. Its `status` says so under `isolation`, and preflight warns, naming how
to update Tart.

Each address the internet sees the Mac at is blocked too, as a /32: the router in front of the Mac answers there
("The public address", below). A box does not boot when no such address is known.

Softnet gives every box egress, so Tart lists no `net-off`, and `potluck host` forbids the forward path (the default
gateway, read with `route -n get default`, and Tailscale's resolver) in every Tart size's net checks, as for a runner
box above. For a Tart size it forbids the router at the Mac's public address too, where that address is known and
opens from the Mac ("The public address", below). `potluck isolation test` runs the same checks on a bound size again
(`docs/isolation.md`).

### Incus

Each VM's NICs must have port isolation and an ACL, and the ACLs must drop or reject outbound mail (tcp 25, 465, 587
to anywhere); the driver checks the expanded config before boot. An ACL it cannot read as safe counts as unsafe. The
ACL is its owner's: whether it names the machine's public address ("The public address", below) is not checked.

### cloudhv

Each VM has a link of its own behind one nftables table, which drops the ranges of "The filter unit" above, this
machine's addresses, the public address and outbound mail ([cloudhv.md](cloudhv.md), "Network").

### network=nat

`network=nat`, on any layer, turns the isolated network off and so describes `isolation: "none"`: refused as a box.

## The public address

A machine behind a router (a home, an office) is seen by the internet at the router's public address, and at that
address the router itself answers a machine of its LAN as it answers at its LAN address: often with its admin page,
its resolver and its port-forwarding service. A box's packet to that address leaves through this machine like any
packet to the internet. The address is a global one, so no list of private ranges covers it, and it is not this
machine's, so the rule for this machine's own addresses does not either. A machine that holds its public address
itself (a rented server) has it among its own addresses, which a box is kept from by that rule: the address is
asked for and blocked there all the same. On a cloud host whose public address is its provider's translation of a
private one, the address leads back to the host itself, and what answers there is the host's own programs.

- **How it is learned.** Nothing on the machine says what the address is, so Potluck asks for it: an HTTPS request to
  each of `https://1.1.1.1/cdn-cgi/trace` and `https://checkip.amazonaws.com/`, over IPv4, through no proxy, both at
  once, with 4 seconds to answer. Each answers the address the request came from, and every answer that is an IPv4
  address outside the ranges of "The filter unit" counts. The requests carry nothing of this machine's.
  `potluck-driver-tart` asks when an isolated Tart box or a cloudhv VM boots, or a box starts on `potluck-box`
  (`zm-box`) with its public unit installed, and `potluck host` and `potluck isolation test` for their checks. `potluck doctor` and the Mac preflight ask nobody: the rules they try a Softnet
  on carry a documentation address in its place.
- **What is kept.** The answers are kept in `potluck/public-addresses.json` under the user's cache directory (`~/.cache`
  on Linux, `~/Library/Caches` on a Mac), with the network they were given on: the address this machine's packets to the
  internet leave from. On that network an answer is used for 5 minutes before the sources are asked again, and when no
  source answers, the last answer is used and the sources are left alone for a minute. On another network nothing kept
  is an answer, and the sources are asked at once. The last 8 addresses are kept, whatever network they were learned on,
  and every one is blocked, so the address a network had before stays blocked. A boot that asked the sources holds a
  lock file beside it (`public-addresses.json.lock`) while it reads the file again and writes it, so of two boots that
  ask at once neither loses what the other was told. Where the file cannot be written (a user whose home does not
  exist), the sources are asked at every boot and no earlier address is kept there. The daemon hands a driver `HOME` and
  no `XDG_CACHE_HOME`, so a boot's file is under `HOME`: a daemon run without `HOME` boots no such box, and on
  Linux `potluck host` or `potluck isolation test` run from a shell that sets `XDG_CACHE_HOME` keeps a file of its own
  there.
- **Fail closed.** When no source answers and none has answered on the network the machine is on, the address is not
  known, and a box with a network does not boot on a layer that blocks it: the acquire fails and says so. A machine
  with no route to the internet is on no network, so nothing kept is an answer there, and no such box boots: a route
  may come a moment after a boot, with a router at an address that was never kept.
- **Tart** blocks each kept address as a /32 in the box's Softnet rules, beside the Mac's own addresses.
- **cloudhv** blocks each in its fence's set `public`. The helper keeps what each user's driver named, the last 8
  apiece, and loads the fence with all of them at every boot, so a boot blocks an address for every VM running on
  the host.
- **`potluck-box`** (and `zm-box`) blocks each in the set `public` of its public unit ("The public unit", above),
  which reads the addresses the driver kept. A box starts there only once the unit has loaded the address the
  driver learned for it. A network set up before that unit does not block it until its owner runs the root line
  doctor prints.
- **An owner-named oci network and Incus do not block it.** An owner's network or ACL names what its owner put
  there, and Potluck adds nothing to it (an Incus ACL that should keep a box from the router must name the address
  itself). A box on one of them is not kept from the public address: it reaches the router there wherever the
  router answers, and on a cloud host whose provider sends such traffic back, the host's own programs.
- **The checks.** For a Tart size and for a box on an oci network, `potluck host` tries each address the
  sources last said, unless it is this machine's own, on 443, 80, 53, 8443, 8080 and 5000, and `potluck isolation
  test` does the same for any size whose boxes have a network. An address kept from before is not tried: it is
  another machine's by then. The first port that opens is a `--net-forbid` for a Tart or a cloudhv box, a box on
  `potluck-box` or `zm-box` (for `potluck host`, while its public unit runs), and a box of a driver that is not
  Potluck's. For a box of a layer that does not block the address they forbid nothing
  there, and the result says that the box is not kept from it, whether or not a router was found to answer there. For
  the others, when the address is not known, or opens on none of those ports from here, the result says the router
  was not checked there. The public address is one more thing forbidden,
  not a check of the path past this machine: with no gateway or tailnet target, `potluck host` says the forward path
  went unchecked, and `potluck isolation test` with nothing else to forbid fails.

What it does not cover:

- The addresses are read when a box boots. A running Tart box's supervisor asks again only when the Mac's own
  addresses change (on a Tart older than 2.34.0, never), so an address the network moves to while the box runs and
  the Mac's own addresses stay the same is not blocked for that box. A cloudhv VM is behind that address's block from the
  next boot on its host that has learned it, and a box on `potluck-box` within a second of the next box's start
  there.
- An answer is used for 5 minutes. A box that boots inside them, after the router moved to another address, is not
  blocked from that address, and `potluck host` and `potluck isolation test` inside them try the address the router
  had before.
- A machine carried to a network where its own address is the one it had on the last is not seen to have moved.
  What the sources said on the last network is then used for up to 5 minutes, and for as long as no source answers.
  An IPv6-only network that carries IPv4 by translation gives a machine the same own address as any other such
  network, so every move between two of them is one of these.
- While no source answers, the last answer on this network is used for as long as that lasts. An address the router
  moves to in that time is not blocked until a source answers.
- Only the address this machine's own requests leave from is learned. A router with more public addresses than that
  one (a block of them, a second line) answers at the others too, and those are not blocked.
- Where this machine's own programs reach the internet another way than a box's packets do (a proxy or a VPN that
  takes the programs' traffic and not what the machine forwards), the sources answer that way's address, not the
  router's. The router is then not blocked, and the checks try the wrong address.
- A kept address that has passed to another machine stays blocked until 8 later ones replace it: a box cannot reach
  whoever holds it.
- Boxes on these layers have no IPv6, so the router's IPv6 addresses need no rule.
- Behind a carrier's shared address the router's own outside address is in 100.64/10, and behind a second router it
  is a private one: the ranges cover both, and the address the sources answer is then another router's.

## Conformance's net group

- With `--kind box`, group `net` acquires its networked box with `net` `on` from a driver listing `net-off`, so the
  net checks (this machine's addresses, `--net-forbid`, outbound mail, peers, multicast, `--net-allow`) cover a
  sandbox on that network.
- It then checks that a box acquired with `net` `off` reaches none of `--net-allow`, while its probe still sees a
  port open inside it. With no `--net-allow` that is a SKIP.
- The flags themselves are in `docs/conformance.md`.
