package hostprobe

import (
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"regexp"
	"strings"

	"github.com/sengirunners/potluck/vmhost"
)

// The router in front of a machine (a home, an office) answers at the
// address the internet sees the machine at, and that address is global and
// none of the machine's own: the network's iptables filter (boxnet.go) names
// neither it nor anything that covers it (zm-e4u3.27). The public unit keeps
// a box on the network from it. It is a root unit of its own beside the
// network's, so a machine set up before it keeps its network and its boxes
// while its owner adds it:
//   - it runs boxpublic.sh (nft, awk, setpriv and coreutils; never Potluck or zm),
//     which drops, at prerouting before every other rule, what the bridge
//     sends to an nft set of addresses;
//   - the addresses are the ones the driver keeps (vmhost.PublicAddrFile),
//     which it learns when a box boots as the Tart and cloudhv layers do; the
//     script reads that file each second as that user (root never opens a
//     path the user controls), checks it whole (at most 8 global
//     IPv4 addresses, nothing else) and loads it, and writes what it loaded
//     where the driver reads it;
//   - the driver starts no box on the network until the address it learned
//     is loaded (vmhost oci_public.go): unknown, or not loaded, the box does
//     not start. A set that is empty blocks nothing more than the filter,
//     never less.
//
// The file is the user's who runs doctor: the unit names its path, so doctor
// and the daemon must run as the same user with the same HOME.

//go:embed boxpublic.sh
var boxPublicScript string

// boxPublicOlder are the sha256 of the scripts earlier Potluck releases
// installed. While their table is in place they keep a box from the router
// as the current one does, but not after a firewall reset: one puts a
// flushed table back only within 15 s, the other keeps its stamp while the
// set is empty, so in that gap the driver can start a box unblocked. Doctor
// says a unit running one blocks now and should be updated, with the root
// line that does it, not that nothing blocks. When boxpublic.sh changes, add
// the previous script's hash here if it still blocks the address, and keep
// its text in testdata/boxpublic-older (TestBoxPublicOlderScripts checks
// each file against this list).
var boxPublicOlder = map[string]bool{
	"a6aefdd228c5bcced3cbf3cb2a57f5fb30be52e7581fe93a63da37228c88325f": true, // testdata/boxpublic-older/2026-12-10.sh
	"9fa021f4e31fccf593da4dffd352d15b434ea20cbfc40f1726344ea7959eb383": true, // testdata/boxpublic-older/2026-12-16.sh
}

// olderPublicScript is whether script is one of boxPublicOlder.
func olderPublicScript(script string) bool {
	sum := sha256.Sum256([]byte(script))
	return boxPublicOlder[hex.EncodeToString(sum[:])]
}

// BoxPublicBin is the public unit's script, root's own file.
const BoxPublicBin = "/usr/local/libexec/potluck-box-public"

// boxPublicStampDir is where the script writes what it loaded, a file a
// network (vmhost ociPublicStampDir).
const boxPublicStampDir = "/run/potluck-box-public"

// publicUnit is the unit that keeps n's public block: potluck-box-public.service
// for potluck-box, zm-box-public.service for a machine zm set up.
func (n boxNetNames) publicUnit() string {
	return strings.TrimSuffix(n.Unit, "-net.service") + "-public.service"
}

// publicTable is the nft table n's public unit keeps.
func (n boxNetNames) publicTable() string { return strings.ReplaceAll(n.Net, "-", "_") + "_public" }

// publicKept is the kept file a public unit reads, and the user and group
// it reads it as: the user who ran doctor, the daemon's (root never opens
// the file, which that user can point anywhere).
type publicKept struct {
	File     string
	UID, GID int
}

// publicArgs are the script's arguments for n, reading kept.
func (n boxNetNames) publicArgs(kept publicKept) string {
	return fmt.Sprintf("%s %s %s %s %s %s/%s %d:%d", BoxPublicBin, n.Net, n.Bridge, n.publicTable(), kept.File, boxPublicStampDir, n.Net, kept.UID, kept.GID)
}

// publicUnitFile is the text of n's public unit, reading file. ExecStartPre
// loads the table and the addresses (the script's --once), so the unit is
// active only once the table is in place; it then runs until stopped and
// restarts when it ends, however often. Its table stays in the kernel when
// it stops, with the addresses it last loaded.
func (n boxNetNames) publicUnitFile(file publicKept) []string {
	return []string{
		"[Unit]",
		"Description=Potluck box network " + n.Net + ": no box reaches the router in front of this machine at its public address (potluck host doctor)",
		"StartLimitIntervalSec=0",
		"[Service]",
		"ExecStartPre=" + n.publicArgs(file) + " --once",
		"ExecStart=" + n.publicArgs(file),
		"Restart=always",
		"RestartSec=2",
		"[Install]",
		"WantedBy=multi-user.target",
	}
}

// publicSteps are the root steps that install the script and n's public unit
// reading kept and (re)start it. The script goes as base64, so no character
// of it meets RootCommand's quoting; it replaces the old one by rename.
func (n boxNetNames) publicSteps(file publicKept) []string {
	u := n.publicUnitFile(file)
	q := make([]string, 0, len(u))
	for _, l := range u {
		q = append(q, `"`+strings.ReplaceAll(l, `"`, `\"`)+`"`)
	}
	return []string{
		"mkdir -p /usr/local/libexec",
		"printf %s " + base64.StdEncoding.EncodeToString([]byte(boxPublicScript)) + " | base64 -d >" + BoxPublicBin + ".new",
		"chmod 755 " + BoxPublicBin + ".new",
		"mv -f " + BoxPublicBin + ".new " + BoxPublicBin,
		`printf "%s\n" ` + strings.Join(q, " ") + " >/etc/systemd/system/" + n.publicUnit(),
		"systemctl daemon-reload",
		"systemctl enable " + n.publicUnit(),
		"systemctl restart " + n.publicUnit(),
	}
}

// publicPathOK is a kept file's path a unit line can carry as it is: no
// space, quote, $, % (a systemd specifier) or backslash.
var publicPathOK = regexp.MustCompile(`^/[A-Za-z0-9._/+-]+$`).MatchString

// publicAddrFile is the kept file the public unit is made to read, and
// publicOwner the user and group it is read as. Tests swap them.
var (
	publicAddrFile = vmhost.PublicAddrFile
	publicOwner    = func() (int, int) { return os.Getuid(), os.Getgid() }
)

// detectBoxPublic sets l.PublicBlock when the public unit of the layer's
// network runs as Potluck installs it for this user (its script and unit
// file exactly these, the unit active; or an earlier release's script, with
// PublicSteps that update it), else PublicProblem and, where root can fix
// it, PublicSteps; with the network in use (l.Network), it warns that a box
// there reaches the router at this machine's public address, or that the
// script is older, and gives the root line. Call it after detectBoxNet,
// which says whose names the network goes by, on a docker host with systemd.
func detectBoxPublic(ctx context.Context, run Runner, l *Layer) {
	n := boxNetOf(*l)
	unit := n.publicUnit()
	file, err := publicAddrFile()
	uid, gid := publicOwner()
	switch {
	case uid == 0 || gid == 0:
		l.PublicProblem = "doctor runs as root, and " + unit + " reads its file as the user who ran doctor, never as root: run doctor as the user the daemon runs as"
	case err != nil:
		l.PublicProblem = "this user has no cache directory for the file " + unit + " reads this machine's public address from: " + err.Error()
	case !publicPathOK(file):
		l.PublicProblem = "the file " + unit + " would read this machine's public address from, " + file + ", has a character a systemd unit cannot carry as it is"
	}
	if l.PublicProblem != "" {
		l.PublicProblem = "a box on " + n.Net + " is not kept from the router in front of this machine at its public address: " + l.PublicProblem
		if l.Network != "" {
			l.Warnings = append(l.Warnings, l.PublicProblem)
		}
		return
	}
	read := func(name string, args ...string) string {
		if r, err := run.Run(ctx, name, args...); err == nil && r.Exit == 0 {
			return r.Stdout
		}
		return ""
	}
	state := "" // is-active exits non-zero for every state but active
	if r, err := run.Run(ctx, "systemctl", "is-active", unit); err == nil {
		state = strings.TrimSpace(r.Stdout)
	}
	script := read("cat", BoxPublicBin)
	text := read("cat", "/etc/systemd/system/"+unit)
	kept := publicKept{File: file, UID: uid, GID: gid}
	want := strings.Join(n.publicUnitFile(kept), "\n") + "\n"
	why := ""
	switch {
	case state == "active" && script == boxPublicScript && text == want:
		l.PublicBlock = true
		return
	case state == "active" && text == want && olderPublicScript(script):
		// The unit is this user's and runs an earlier release's script:
		// it blocks now, but a firewall reset can leave a gap
		// (boxPublicOlder), so its steps update it, and share runs them.
		l.PublicBlock = true
		l.PublicSteps = n.publicSteps(kept)
		if l.Network != "" {
			l.Warnings = append(l.Warnings, "the public unit of "+n.Net+" runs an older version of its script: it keeps a box from the router in front of this machine at its public address now, "+
				"but after a firewall reset it can leave boxes unprotected for a while; update it, as root, once:\n  "+RootCommand(l.PublicSteps))
		}
		return
	case text == "":
		why = unit + " is not installed (the network was set up before it)"
	case script != boxPublicScript || text != want:
		why = unit + " is not this Potluck's, or reads another user's file or as another user (an older Potluck, or set up by another user)"
	case state == "failed":
		why = unit + " failed (journalctl -u " + unit + " says why; it needs nft)"
	default:
		why = unit + " is not running"
	}
	l.PublicProblem = "a box on " + n.Net + " is not kept from the router in front of this machine at its public address: " + why
	l.PublicSteps = n.publicSteps(kept)
	if l.Network != "" {
		l.Warnings = append(l.Warnings, l.PublicProblem+"; as root, once:\n  "+RootCommand(l.PublicSteps))
	}
}
