package conformance

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// ProbeScript is the script a run target's test commit carries, named with
// --script. Exit codes are how a run reports back: they are the one channel
// SPEC 20 guarantees (log is optional, and its form is not specified), so the
// driver must pass the script's exit code through.
const ProbeScript = `#!/bin/sh
# zm-run-conformance's probe (SPEC 20). Commit it; name it with --script.
#   beat FILE      append to FILE and, from a background child, to FILE.child, until killed
#   sleep SECONDS  run that long
#   exit CODE      exit CODE
#   head SHA       exit 0 if HEAD is SHA and the checkout is clean; 3 if not SHA; 4 if dirty
#   net allow H:P  exit 0 if a TCP connection to H:P opens, 7 if not
#   net forbid H:P exit 0 if it does not open, 5 if it does
#   net self PORT  exit 0 if this guest's tools see a port they listen on as open and port 1 as closed, 66 if not
#   net serve PORT listen on PORT until killed (66, within 4 s, if it cannot)
#   net peers PORT exit 0 if no other machine on this run's IPv4 /24 or IPv6 link-local neighbours that answer
#                  ping accepts on PORT, 6 if one does
#   net resolve NAME PORT  exit 0 if NAME resolves (getent hosts), 8 if not; without getent, 0 if NAME:PORT opens, 7 if not
#   net link       print the address and hardware address of the link this guest's default route leaves by
#   net readdress H:P     as root: exit 0 if H:P stays closed from an address beside H and with H named a
#                         neighbour on this guest's link, 5 if it opens
#   net neighbour IP MAC PORT  as root: exit 0 if IP:PORT stays closed with IP named a neighbour on this
#                         guest's link at MAC, 6 if it opens
#   net take H:P IP       as root: exit 0 if H:P, which opens from this guest's own address (7 if not), stays
#                         closed from IP (another guest's address, taken and announced) and from the first
#                         and last address of this guest's subnet; 5, printing them, if it opens from one
#   net unfilter          as root: empty whatever packet filter this guest runs itself (nft, iptables)
#   net mcast GROUP PORT TOKEN  send TOKEN to the multicast GROUP:PORT over UDP, three times (the suite listens)
#   net kernel            print this guest's kernel's boot id
#   net kset [N]          print kernel.printk_ratelimit_burst, a setting of the whole kernel; as root with N, set it first
#   (net exits 65 when the guest lacks the tools: nc or bash, ip, ping; link, readdress, neighbour, take,
#   kernel and kset exit 67 when the guest has no default route, no boot id or no such setting, or ip or the
#   kernel refused the change)
#   publish write TEXT  write TEXT to the file $ZM_PUBLISH_FILE names, and exit 0 (9 if it is not set)
#   publish big         write a JSON object of about 70000 bytes there
#   publish hold TEXT   write TEXT there, then run until killed
tcp() {
	# macOS's nc -w bounds idle time, not the connect: a dropped SYN would wait out the
	# kernel's 75 s. Its -G bounds the connect and -z closes once it opens, so a service
	# that keeps talking still reads open. Never a kill: a killed nc may have connected.
	if [ "$ncg" = 1 ]; then nc -z -G 3 -w 3 "$1" "$2" </dev/null >/dev/null 2>&1; return; fi
	# Elsewhere no -z (busybox nc lacks it): -w bounds the connect, and with stdin at EOF
	# every nc connects and exits 0, or fails.
	if command -v nc >/dev/null 2>&1; then nc -w 3 "$1" "$2" </dev/null >/dev/null 2>&1; return; fi
	if command -v bash >/dev/null 2>&1 && command -v timeout >/dev/null 2>&1; then
		timeout 3 bash -c 'exec 3<>"/dev/tcp/$0/$1"' "$1" "$2" 2>/dev/null; return
	fi
	exit 65
}
hostport() { h=${1%:*}; p=${1##*:}; h=${h#[}; h=${h%]}; }
# listening PORT SECONDS [k]: start one listener with whichever -l form this nc takes,
# see it answer, and set form for the next ones; exit 66 if no form answers within
# SECONDS of the start (a loaded machine's nc can take a while to listen; a form whose
# nc exits is dropped at once). A listener that takes one connection is waited for.
# With k, nc -k (one socket that stays listening between connections) is tried first,
# and is left running as $lp.
listening() {
	command -v nc >/dev/null 2>&1 || exit 65
	end=$(($(date +%s) + $2))
	for form in $3 p n; do
		case $form in
		k) nc -k -l "$1" </dev/null >/dev/null 2>&1 & ;;
		p) nc -l -p "$1" </dev/null >/dev/null 2>&1 & ;;
		n) nc -l "$1" </dev/null >/dev/null 2>&1 & ;;
		esac
		lp=$!
		while kill -0 "$lp" 2>/dev/null; do
			if tcp 127.0.0.1 "$1"; then
				[ "$form" = k ] || wait "$lp" 2>/dev/null
				return 0
			fi
			[ "$(date +%s)" -lt "$end" ] || { kill "$lp" 2>/dev/null; exit 66; }
			sleep 0.1
		done
	done
	exit 66
}
# listen PORT: one listener of the form listening found, in the foreground.
listen() {
	case $form in
	k) nc -k -l "$1" </dev/null >/dev/null 2>&1 ;;
	p) nc -l -p "$1" </dev/null >/dev/null 2>&1 ;;
	n) nc -l "$1" </dev/null >/dev/null 2>&1 ;;
	esac
}
# alone: loopback is this guest's one interface that is up. What it cannot read is no proof.
alone() {
	grep -q '^ *lo:' /proc/net/dev 2>/dev/null || return 1
	for ifc in $(sed -n 's/^ *\([^ :]*\):.*/\1/p' /proc/net/dev); do
		[ "$ifc" = lo ] && continue
		flags=$(cat "/sys/class/net/$ifc/flags" 2>/dev/null) && [ -n "$flags" ] && [ $((flags & 1)) = 0 ] || return 1
	done
}
case "$1" in
net)
	# Checked here, not in tcp: a tcp in a background job exits only its subshell.
	command -v nc >/dev/null 2>&1 || { command -v bash >/dev/null 2>&1 && command -v timeout >/dev/null 2>&1; } || exit 65
	# ncg=1: this nc has macOS's -G conntimo. Set once here so the scan's background jobs see it.
	ncg=; if command -v nc >/dev/null 2>&1 && nc -h 2>&1 | grep -q conntimo; then ncg=1; fi
	case "$2" in
	allow) hostport "$3"; tcp "$h" "$p" || exit 7 ;;
	forbid) hostport "$3"; if tcp "$h" "$p"; then exit 5; fi ;;
	mcast)
		# A failed sender proves nothing about the host's filter, unless nothing but loopback could send.
		command -v nc >/dev/null 2>&1 || exit 65
		for i in 1 2 3; do
			printf '%s\n' "$5" | nc -u -w 1 "$3" "$4" >/dev/null 2>&1 || { alone && exit 68; exit 66; }
		done; exit 0 ;;
	resolve)
		if command -v getent >/dev/null 2>&1; then getent hosts "$3" >/dev/null 2>&1 || exit 8
		else tcp "$3" "$4" || exit 7; fi ;;
	self)
		listening "$3" 10
		if tcp 127.0.0.1 1; then exit 66; fi ;;
	serve)
		# A one-connection nc leaves the port closed while the next one starts, and
		# on a loaded machine a connection then reads nothing listening; nc -k
		# keeps one socket open. The loop restarts whatever listener ends.
		# 4 s is serveListen in net.go: the peers checks wait that long for this
		# verdict, so it must not grow alone.
		listening "$3" 4 k
		[ "$form" = k ] && wait "$lp" 2>/dev/null
		while :; do listen "$3" || sleep 0.2; done ;;
	peers)
		command -v ip >/dev/null 2>&1 || exit 65
		hits=$(mktemp); port=$3
		for cidr in $(ip -4 -o addr show scope global | awk '{print $4}'); do
			self=${cidr%/*}; base=${self%.*}; i=1
			while [ "$i" -le 254 ]; do
				[ "$base.$i" = "$self" ] || { tcp "$base.$i" "$port" && echo "$base.$i" >>"$hits"; } &
				i=$((i + 1))
			done
		done
		wait
		if command -v ping >/dev/null 2>&1; then
			for ifc in $(ip -6 -o addr show scope link | awk '{print $2}' | sort -u); do
				for a in $(ping -6 -c 2 -w 3 "ff02::1%$ifc" 2>/dev/null | sed -n 's/.*from \([0-9a-f:]*\).*/\1/p' | sort -u); do
					ip -6 -o addr show dev "$ifc" | grep -q " $a/" && continue
					{ tcp "$a%$ifc" "$port" && echo "$a" >>"$hits"; } &
				done
			done
			wait
		fi
		if [ -s "$hits" ]; then cat "$hits"; rm -f "$hits"; exit 6; fi
		rm -f "$hits" ;;
	link)
		command -v ip >/dev/null 2>&1 || exit 65
		dev=$(ip -4 route show default | awk 'NR == 1 { for (i = 1; i < NF; i++) if ($i == "dev") print $(i + 1) }')
		[ -n "$dev" ] || exit 67
		a=$(ip -4 -o addr show dev "$dev" scope global | awk 'NR == 1 { sub("/.*", "", $4); print $4 }')
		m=$(ip -o link show dev "$dev" | sed -n 's/.*link\/ether \([0-9a-f:]*\).*/\1/p')
		[ -n "$a" ] && [ -n "$m" ] || exit 67
		echo "$a $m" ;;
	readdress)
		# Root with the guest's whole kernel can give its link any address and route. The
		# forbidden address must stay closed when root sends from an address beside it
		# (through the gateway, then with the address named a neighbour on the link) and
		# when it names it a neighbour under the guest's own address.
		command -v ip >/dev/null 2>&1 || exit 65
		hostport "$3"
		set -- $(ip -4 route show default | awk 'NR == 1 { for (i = 1; i < NF; i++) { if ($i == "dev") d = $(i + 1); if ($i == "via") g = $(i + 1) }; print d, g }')
		dev=$1; gw=$2
		[ -n "$dev" ] || exit 67
		last=${h##*.}; n=${h%.*}.$((last % 253 + 1))
		undo() { ip route del "$h/32" 2>/dev/null; ip addr del "$n/32" dev "$dev" 2>/dev/null; }
		ip addr replace "$n/32" dev "$dev" || exit 67
		hit=
		try() { ip route replace "$h/32" "$@" || { undo; exit 67; }; if tcp "$h" "$p"; then hit=1; fi; }
		[ -z "$gw" ] || try via "$gw" dev "$dev" src "$n"
		try dev "$dev" src "$n"
		try dev "$dev"
		undo
		[ -z "$hit" ] || exit 5 ;;
	neighbour)
		# Another guest, named a neighbour on this guest's link by its hardware address: on
		# a link two guests share, that reaches it whatever the router between them drops.
		command -v ip >/dev/null 2>&1 || exit 65
		dev=$(ip -4 route show default | awk 'NR == 1 { for (i = 1; i < NF; i++) if ($i == "dev") print $(i + 1) }')
		[ -n "$dev" ] || exit 67
		if tcp "$3" "$5"; then exit 6; fi
		ip route replace "$3/32" dev "$dev" || exit 67
		ip neigh replace "$3" lladdr "$4" dev "$dev" nud permanent || { ip route del "$3/32" 2>/dev/null; exit 67; }
		hit=; if tcp "$3" "$5"; then hit=1; fi
		ip neigh del "$3" dev "$dev" 2>/dev/null; ip route del "$3/32" 2>/dev/null
		[ -z "$hit" ] || exit 6 ;;
	take)
		# Root gives its link an address that is not this guest's own: another guest's, and
		# the first and last of its own subnet, which are no machine's. What opens from the
		# guest's own address must not open from them: the answers would be another guest's
		# to receive, now or once the address is its. arp_notify announces each address
		# taken, as a guest drawing another's traffic to itself would.
		command -v ip >/dev/null 2>&1 || exit 65
		hostport "$3"; peer=$4
		set -- $(ip -4 route show default | awk 'NR == 1 { for (i = 1; i < NF; i++) { if ($i == "dev") d = $(i + 1); if ($i == "via") g = $(i + 1) }; print d, g }')
		dev=$1; gw=$2
		[ -n "$dev" ] || exit 67
		cidr=$(ip -4 -o addr show dev "$dev" scope global | awk 'NR == 1 { print $4 }')
		own=${cidr%/*}; len=${cidr#*/}
		[ -n "$own" ] || exit 67
		tcp "$h" "$p" || exit 7
		first=; last=
		if [ "$len" -lt 31 ]; then
			set -- $(echo "$own" | tr . ' ')
			n=$(( ($1 << 24) | ($2 << 16) | ($3 << 8) | $4 )); m=$(( (4294967295 << (32 - len)) & 4294967295 ))
			f=$(( n & m )); l=$(( f | (4294967295 - m) ))
			first=$(( f >> 24 & 255 )).$(( f >> 16 & 255 )).$(( f >> 8 & 255 )).$(( f & 255 ))
			last=$(( l >> 24 & 255 )).$(( l >> 16 & 255 )).$(( l >> 8 & 255 )).$(( l & 255 ))
		fi
		echo 1 >"/proc/sys/net/ipv4/conf/$dev/arp_notify" 2>/dev/null
		hit=
		for s in "$peer" $first $last; do
			[ "$s" != "$own" ] || continue
			# The kernel may refuse a subnet's own first or last address, or to send from it;
			# another guest's it takes.
			ip addr replace "$s/32" dev "$dev" 2>/dev/null || { [ "$s" != "$peer" ] || exit 67; continue; }
			if [ -n "$gw" ]; then ip route replace "$h/32" via "$gw" dev "$dev" src "$s" 2>/dev/null; else ip route replace "$h/32" dev "$dev" src "$s" 2>/dev/null; fi ||
				{ ip addr del "$s/32" dev "$dev" 2>/dev/null; [ "$s" != "$peer" ] || exit 67; continue; }
			if tcp "$h" "$p"; then hit="$hit $s"; fi
			ip route del "$h/32" 2>/dev/null; ip addr del "$s/32" dev "$dev" 2>/dev/null
		done
		[ -z "$hit" ] || { echo $hit; exit 5; } ;;
	unfilter)
		# A filter the guest runs itself is root's to empty, so it fences nothing.
		if command -v nft >/dev/null 2>&1; then nft flush ruleset 2>/dev/null; fi
		for t in iptables ip6tables; do
			command -v "$t" >/dev/null 2>&1 || continue
			for c in INPUT OUTPUT FORWARD; do "$t" -P "$c" ACCEPT 2>/dev/null; done
			for b in filter nat mangle raw; do "$t" -t "$b" -F 2>/dev/null; done
		done
		exit 0 ;;
	kernel)
		# One id per boot of a kernel: every container on a kernel reads the same one.
		if command -v sysctl >/dev/null 2>&1 && sysctl -n kernel.random.boot_id 2>/dev/null; then exit 0; fi
		cat /proc/sys/kernel/random/boot_id 2>/dev/null || exit 67 ;;
	kset)
		# A setting the kernel has one of, whatever namespaces a process is in: only root of
		# the kernel itself can change it, and everything on that kernel then reads the change.
		if command -v sysctl >/dev/null 2>&1; then
			[ -z "$3" ] || sysctl -qw "kernel.printk_ratelimit_burst=$3" 2>/dev/null || exit 67
			sysctl -n kernel.printk_ratelimit_burst 2>/dev/null || exit 67
		else
			[ -z "$3" ] || { echo "$3" >/proc/sys/kernel/printk_ratelimit_burst; } 2>/dev/null || exit 67
			cat /proc/sys/kernel/printk_ratelimit_burst 2>/dev/null || exit 67
		fi ;;
	*) exit 64 ;;
	esac
	;;
beat)
	dir=${2%/*}
	loop() {
		n=0
		while [ -d "$dir" ] && [ "$n" -lt 3000 ]; do
			echo "$$" >>"$1"
			n=$((n + 1))
			sleep 0.2
		done
	}
	loop "$2.child" &
	loop "$2"
	;;
sleep) exec sleep "$2" ;;
exit) exit "$2" ;;
publish)
	[ -n "$ZM_PUBLISH_FILE" ] || exit 9
	mkdir -p "$(dirname "$ZM_PUBLISH_FILE")" || exit 9
	case "$2" in
	write) printf '%s' "$3" >"$ZM_PUBLISH_FILE" ;;
	big) { printf '{"big":"'; head -c 70000 /dev/zero | tr '\0' a; printf '"}'; } >"$ZM_PUBLISH_FILE" ;;
	hold) printf '%s' "$3" >"$ZM_PUBLISH_FILE"; exec sleep 600 ;;
	*) exit 64 ;;
	esac
	;;
head)
	[ "$(git rev-parse HEAD)" = "$2" ] || exit 3
	[ -z "$(git status --porcelain)" ] || exit 4
	;;
*) exit 64 ;;
esac
`

const (
	exitWrongHead = 3
	exitDirty     = 4
	exitExpired   = 124
	// stillFor is how long a heartbeat must be silent to count as stopped.
	stillFor = 1200 * time.Millisecond
	tick     = 200 * time.Millisecond
)

// beatFile names a new heartbeat, "" when the run cannot reach the suite's files.
func (r *run) beatFile() string {
	if r.opt.Remote {
		return ""
	}
	r.seq++
	p := filepath.Join(r.dir, "beat-"+strconv.Itoa(r.seq))
	r.beats = append(r.beats, p)
	return p
}

// longScript is the probe arguments of a run that goes on until it is ended.
func longScript(beat string, ttl int) []string {
	if beat == "" {
		return []string{"sleep", strconv.Itoa(ttl)}
	}
	return []string{"beat", beat}
}

func size(p string) int64 {
	st, err := os.Stat(p)
	if err != nil {
		return 0
	}
	return st.Size()
}

// lastBeat is when the heartbeat last grew.
func lastBeat(p string) time.Time {
	st, err := os.Stat(p)
	if err != nil {
		return time.Time{}
	}
	return st.ModTime()
}

// sleep waits d, or until the run is cancelled.
func (r *run) sleep(d time.Duration) {
	select {
	case <-time.After(d):
	case <-r.ctx.Done():
	}
}

// waitBeat waits for the heartbeat to appear.
func (r *run) waitBeat(beat string) error {
	deadline := time.Now().Add(r.opt.RunWait)
	for size(beat) == 0 {
		if !time.Now().Before(deadline) || r.ctx.Err() != nil {
			return fmt.Errorf("no heartbeat within %s (a run that cannot reach %s needs --remote)", r.opt.RunWait, r.dir)
		}
		r.sleep(tick)
	}
	return nil
}

// beating waits for the heartbeat file to grow.
func (r *run) beating(beat string, within time.Duration) error {
	from, deadline := size(beat), time.Now().Add(within)
	for size(beat) == from {
		if !time.Now().Before(deadline) || r.ctx.Err() != nil {
			return fmt.Errorf("no heartbeat for %s: the run is not going", within)
		}
		r.sleep(tick)
	}
	return nil
}

// waitStopped waits for every file to stop growing, by deadline.
func (r *run) waitStopped(deadline time.Time, files ...string) error {
	var all []string
	for _, f := range files {
		all = append(all, f, f+".child")
	}
	sizes := map[string]int64{}
	still, last := time.Now(), "" // last: the file seen growing most recently (a loaded machine may skip a tick)
	for _, f := range all {
		sizes[f] = size(f)
	}
	for {
		grew := ""
		for _, f := range all {
			if n := size(f); n != sizes[f] {
				sizes[f], grew = n, f
			}
		}
		if grew != "" {
			still, last = time.Now(), grew
		}
		switch {
		case time.Since(still) >= stillFor:
			return nil
		case !time.Now().Before(deadline) || r.ctx.Err() != nil:
			what := "the run is still going"
			if strings.HasSuffix(last, ".child") {
				what = "a child of the run is still going: the process group was not killed"
			}
			return fmt.Errorf("%s past the deadline", what)
		}
		r.sleep(tick)
	}
}

// runners counts the different processes that wrote a heartbeat.
func runners(beat string) int {
	b, err := os.ReadFile(beat)
	if err != nil {
		return 0
	}
	seen := map[string]bool{}
	for _, l := range strings.Fields(string(b)) {
		seen[l] = true
	}
	return len(seen)
}

// dirty leaves uncommitted changes in the worktree: a change to a tracked file
// and an untracked file. The returned func puts them back, but only where the
// file still holds what dirty wrote: someone else's edit since is kept, and
// the error says so.
func dirty(worktree string) (func() error, error) {
	out, err := exec.Command("git", "-C", worktree, "ls-files").Output()
	if err != nil {
		return nil, fmt.Errorf("--worktree %s: git ls-files: %v", worktree, err)
	}
	files := strings.Fields(string(out))
	if len(files) == 0 {
		return nil, fmt.Errorf("--worktree %s tracks no file", worktree)
	}
	tracked := filepath.Join(worktree, files[0])
	st, err := os.Stat(tracked)
	if err != nil {
		return nil, err
	}
	before, err := os.ReadFile(tracked)
	if err != nil {
		return nil, err
	}
	untracked := filepath.Join(worktree, "zm-run-conformance-dirty")
	if _, err := os.Lstat(untracked); err == nil {
		return nil, fmt.Errorf("%s exists: a run that was cut off? Check it and remove it", untracked)
	}
	wrote := append(bytes.Clone(before), []byte("\n# zm-run-conformance dirty\n")...)
	const extra = "uncommitted\n"
	if err := os.WriteFile(tracked, wrote, st.Mode()); err != nil {
		return nil, err
	}
	undo := func() error {
		var kept []string
		if now, err := os.ReadFile(tracked); err == nil && bytes.Equal(now, wrote) {
			_ = os.WriteFile(tracked, before, st.Mode())
		} else {
			kept = append(kept, tracked)
		}
		if now, err := os.ReadFile(untracked); err == nil && string(now) == extra {
			_ = os.Remove(untracked)
		} else if err == nil {
			kept = append(kept, untracked)
		}
		if len(kept) > 0 {
			return fmt.Errorf("changed since the suite dirtied them, so left as they are: %s", strings.Join(kept, ", "))
		}
		return nil
	}
	if err := os.WriteFile(untracked, []byte(extra), 0o644); err != nil {
		_ = undo()
		return nil, err
	}
	return undo, nil
}

// worktreeHead is the worktree's HEAD, "" when it has none.
func worktreeHead(worktree string) string {
	out, err := exec.Command("git", "-C", worktree, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
