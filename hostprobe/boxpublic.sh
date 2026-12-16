#!/bin/sh
# potluck-box-public NETWORK BRIDGE TABLE FILE STAMP UID:GID [--once]: keeps every box
# on Potluck's filtered network from the router in front of this machine at
# the address the internet sees the machine at (hostprobe/boxpublic.go). Root
# runs it from the network's public unit: with --once (ExecStartPre) it loads
# the table and the addresses and exits, so the unit is active only once the
# table is in place; without, it keeps them. It runs only sh, nft, awk and
# coreutils (setpriv from util-linux), never Potluck or zm.
#
# FILE is the list the driver keeps of the addresses the internet has seen
# this machine at (vmhost/publicaddr.go), owned by the driver's user, who
# learns the address when a box boots. That user can put anything at that
# path, a link included, at any moment, so root never opens it: the file is
# read as UID:GID (the unit's, never the file's) with no other groups, and so
# yields only what that user could read anyway. Its "addrs" go in the nft set the drop
# names, and once the kernel holds them they are written to STAMP, one a
# line: the driver starts no box on the network until STAMP lists the address
# it learned. FILE is checked whole: a file that is not one the driver writes
# (one its owner cannot read or no plain file, 4 KiB or more, more than 8 addresses, one that
# is not a global IPv4 address, anything else) changes nothing, and the set
# keeps what it held. An empty set blocks nothing the network's own filter
# does not.
set -eu
export LC_ALL=C
net=${1:?network} br=${2:?bridge} tbl=${3:?nft table} file=${4:?kept file} stamp=${5:?stamp file} owner=${6-} mode=${7:-}
case $owner in
'' | *[!0-9:]* | :* | *: | *:*:* | 0* | *:0*) owner= ;;
*:*) ;;
*) owner= ;;
esac
[ -n "$owner" ] || { echo "potluck-box-public: the kept file's owner must be a uid:gid other than root's" >&2; exit 1; }
uid=${owner%%:*} gid=${owner#*:}
for b in nft awk timeout head paste mktemp setpriv; do
	command -v "$b" >/dev/null || { echo "potluck-box-public: $b not found" >&2; exit 1; }
done

# load (re)applies the table in one transaction: the chain is rewritten, the
# set kept. The drop is at prerouting before Docker's and every other
# daemon's rules (raw priority), in a table of its own: a later accept
# elsewhere does not undo it.
load() {
	nft -f - <<EOF
add table ip $tbl
add set ip $tbl public { type ipv4_addr; }
add chain ip $tbl from_box { type filter hook prerouting priority -300; policy accept; }
flush chain ip $tbl from_box
add rule ip $tbl from_box iifname "$br" ip daddr @public counter drop
EOF
}

# addrs prints FILE's addresses, one a line, each once, or fails when FILE is
# not one the driver writes. The ranges are docs/network.md's (vmhost
# BoxForbidden): no box reaches them anyway, and the router's public address
# is in none.
addrs() {
	# shellcheck disable=SC2016 # $1 is the inner shell's
	timeout 5 setpriv --reuid="$uid" --regid="$gid" --clear-groups -- sh -c '[ -f "$1" ] && exec head -c 4097 -- "$1"' sh "$file" 2>/dev/null | awk '
	function num(s,   o, i, v) {
		if (split(s, o, ".") != 4) return -1
		v = 0
		for (i = 1; i <= 4; i++) {
			if (o[i] !~ /^(0|[1-9][0-9]?[0-9]?)$/ || o[i] + 0 > 255) return -1
			v = v * 256 + o[i]
		}
		return v
	}
	function inside(v, p,   q, base, bits, span) {
		split(p, q, "/")
		base = num(q[1]); bits = q[2] + 0
		span = 2 ^ (32 - bits)
		return v >= base && v < base + span
	}
	{ s = s $0 "\n" }
	END {
		if (length(s) > 4096) exit 1
		if (split(s, part, "\"addrs\":") != 2) exit 1
		rest = part[2]
		if (substr(rest, 1, 1) != "[") exit 1
		e = index(rest, "]")
		if (e < 3) exit 1
		k = split(substr(rest, 2, e - 2), a, ",")
		if (k > 8) exit 1
		nf = split("0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 168.63.129.16/32 169.254.0.0/16 172.16.0.0/12 192.0.0.0/24 192.168.0.0/16 198.18.0.0/15 224.0.0.0/4 240.0.0.0/4", forbid, " ")
		n = 0
		for (i = 1; i <= k; i++) {
			x = a[i]
			if (x !~ /^"[0-9.]+"$/) exit 1
			gsub(/"/, "", x)
			v = num(x)
			if (v < 0) exit 1
			for (j = 1; j <= nf; j++) if (inside(v, forbid[j])) exit 1
			if (!(x in seen)) { seen[x] = 1; out[++n] = x }
		}
		for (i = 1; i <= n; i++) print out[i]
	}'
}

# apply puts FILE's addresses in the set and STAMP, when they are not what
# was last put there (or always, after load): a FILE that does not check
# leaves both as they are.
last=
apply() {
	list=$(addrs) && [ -n "$list" ] || return 0
	[ "$list" = "$last" ] && [ "${1:-}" != again ] && return 0
	printf 'flush set ip %s public\nadd element ip %s public { %s }\n' "$tbl" "$tbl" "$(printf '%s\n' "$list" | paste -sd, -)" | nft -f - || return 0
	mkdir -p "$(dirname "$stamp")"
	t=$(mktemp "$stamp.XXXXXX")
	printf '%s\n' "$list" >"$t"
	chmod 644 "$t"
	mv -f "$t" "$stamp"
	last=$list
}

trap 'exit 143' INT TERM
load
apply again
[ "$mode" = --once ] && exit 0
i=0
while :; do
	sleep 1
	i=$((i + 1))
	# The table at once when its set is gone: an "nft flush ruleset" (as
	# Debian's nftables unit does on restart) takes the table and the
	# addresses with it, so STAMP goes first, and the driver starts no box
	# until the addresses are back, even when FILE does not check now. Again
	# every 15 s (a chain's rule removed); the addresses each second they
	# change.
	if ! nft list set ip "$tbl" public >/dev/null 2>&1; then
		last=
		rm -f "$stamp"
		load && apply again
	elif [ $((i % 15)) = 0 ]; then
		load && apply again
	else
		apply
	fi
done
