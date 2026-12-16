package hostprobe

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/vmhost"
)

// testPublicAddrFile is the kept file doctor names in tests (TestMain).
const testPublicAddrFile = "/home/runner/.cache/potluck/public-addresses.json"

// testPublicKept is that file as the public unit reads it: as the user who
// ran doctor (TestMain).
var testPublicKept = publicKept{File: testPublicAddrFile, UID: 1000, GID: 1000}

// fakeSetpriv runs what follows its "--" as the caller: tests run as no
// root, and TestBoxPublicScriptNeverReadsAsRootWhatTheOwnerCannot runs the
// real one.
const fakeSetpriv = "#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done\nshift\nexec \"$@\"\n"

func publicUnitText(n boxNetNames) string {
	return strings.Join(n.publicUnitFile(testPublicKept), "\n") + "\n"
}

// The root steps write exactly the embedded script and the network's public
// unit, reading this user's kept file, and start it; under either set of
// names. The script runs no Potluck.
func TestBoxPublicSteps(t *testing.T) {
	for _, n := range []boxNetNames{currentBoxNet, legacyBoxNet} {
		steps := n.publicSteps(testPublicKept)
		var script string
		for _, s := range steps {
			if rest, ok := strings.CutPrefix(s, "printf %s "); ok {
				b64, _, _ := strings.Cut(rest, " ")
				b, err := base64.StdEncoding.DecodeString(b64)
				if err != nil {
					t.Fatal(err)
				}
				script = string(b)
			}
		}
		if script != boxPublicScript || !strings.HasPrefix(script, "#!/bin/sh\n") {
			t.Fatalf("%s: the installed script differs from the embedded one", n.Net)
		}
		unit := strings.TrimSuffix(n.Unit, "-net.service") + "-public.service"
		table := strings.ReplaceAll(n.Net, "-", "_") + "_public"
		all := strings.Join(steps, "\n")
		for _, want := range []string{"mv -f " + BoxPublicBin + ".new " + BoxPublicBin, ">/etc/systemd/system/" + unit, "systemctl enable " + unit, "systemctl restart " + unit,
			`"ExecStart=` + BoxPublicBin + " " + n.Net + " " + n.Bridge + " " + table + " " + testPublicAddrFile + " /run/potluck-box-public/" + n.Net + ` 1000:1000"`,
			`"ExecStartPre=` + BoxPublicBin + " " + n.Net + " " + n.Bridge + " " + table + " " + testPublicAddrFile + " /run/potluck-box-public/" + n.Net + ` 1000:1000 --once"`, `"Restart=always"`} {
			if !strings.Contains(all, want) {
				t.Errorf("%s: steps lack %q:\n%s", n.Net, want, all)
			}
		}
	}
	for _, bad := range []string{"zm ", "potluck ", "potluck-driver"} {
		if strings.Contains(strings.ReplaceAll(boxPublicScript, "potluck-box-public", ""), bad) {
			t.Errorf("the public script runs %q as root", bad)
		}
	}
	// The script's drop is the network's bridge to the set, before every
	// other rule.
	for _, want := range []string{`add rule ip $tbl from_box iifname "$br" ip daddr @public counter drop`, "hook prerouting priority -300"} {
		if !strings.Contains(boxPublicScript, want) {
			t.Errorf("the script lacks %q", want)
		}
	}
}

// publicHost is a docker host whose filtered network is ready under names n,
// with the public unit answering as given: its state ("" for none), script
// and unit file.
func publicHost(n boxNetNames, state, script, unit string) (fakeFacts, *fakeRunner) {
	inspect := ""
	if n == currentBoxNet {
		inspect = boxInspect()
	}
	f, run := dockerHost(inspect, "", "", "systemctl")
	if n == legacyBoxNet {
		run.out["docker network inspect --format {{json .}} "+LegacyBoxNet] = ok(legacyInspect() + "\n")
	}
	run.out["systemctl is-active "+n.Unit] = ok("active\n")
	if state != "" {
		run.out["systemctl is-active "+n.publicUnit()] = Result{Stdout: state + "\n", Exit: map[bool]int{true: 0, false: 3}[state == "active"]}
	}
	if script != "" {
		run.out["cat "+BoxPublicBin] = ok(script)
	}
	if unit != "" {
		run.out["cat /etc/systemd/system/"+n.publicUnit()] = ok(unit)
	}
	return f, run
}

// Doctor counts the public unit only as this Potluck installs it for this
// user and only while it runs; else, with the network in use, it warns that
// a box there reaches the router at the public address and gives the root
// line that adds or rolls the unit, under either set of names. The network
// stays in use: a box there gets what its filter gives it, as before.
func TestDetectBoxPublic(t *testing.T) {
	for _, n := range []boxNetNames{currentBoxNet, legacyBoxNet} {
		for _, tc := range []struct {
			name, state, script, unit string
			block                     bool
			problem                   string
		}{
			{"running as installed", "active", boxPublicScript, publicUnitText(n), true, ""},
			{"not installed (a network set up before it)", "", "", "", false, "is not installed"},
			{"an older script", "active", "#!/bin/sh\nexit 0\n", publicUnitText(n), false, "is not this Potluck's"},
			{"an older unit", "active", boxPublicScript, "[Unit]\n", false, "is not this Potluck's"},
			{"another user's file", "active", boxPublicScript, strings.ReplaceAll(publicUnitText(n), "/home/runner/", "/home/other/"), false, "another user's file"},
			{"read as another user", "active", boxPublicScript, strings.ReplaceAll(publicUnitText(n), " 1000:1000", " 1001:1001"), false, "as another user"},
			{"stopped", "inactive", boxPublicScript, publicUnitText(n), false, "is not running"},
			{"failed", "failed", boxPublicScript, publicUnitText(n), false, "failed"},
		} {
			t.Run(n.Net+"/"+tc.name, func(t *testing.T) {
				f, run := publicHost(n, tc.state, tc.script, tc.unit)
				l, _ := Detect(context.Background(), run, f, "").Layer("oci")
				if l.Network != n.Net {
					t.Fatalf("fixture: the network is not ready: %q %q", l.Network, l.NetworkProblem)
				}
				if l.PublicBlock != tc.block || !strings.Contains(l.PublicProblem, tc.problem) || (len(l.PublicSteps) > 0) == tc.block {
					t.Fatalf("block %v problem %q steps %d", l.PublicBlock, l.PublicProblem, len(l.PublicSteps))
				}
				warn := strings.Join(l.Warnings, "\n")
				if tc.block {
					if strings.Contains(warn, "public address") {
						t.Errorf("a warning with the unit running: %q", l.Warnings)
					}
					return
				}
				if !strings.Contains(warn, "a box on "+n.Net+" is not kept from the router in front of this machine at its public address") ||
					!strings.Contains(warn, RootCommand(n.publicSteps(testPublicKept))) || !strings.Contains(warn, "systemctl restart "+n.publicUnit()) {
					t.Errorf("the warning lacks the problem or the root line:\n%s", warn)
				}
			})
		}
	}
}

// The scripts earlier releases installed block while their table is in
// place: a host that has not run the root line since an update is told its
// unit is an older version that blocks now and can leave boxes unprotected
// after a firewall reset, with the root line that updates it, never that
// boxes are not kept from the router; share's root line updates it too.
// Each earlier script is kept in testdata and is in the list doctor knows
// them by, and the current one is not.
func TestBoxPublicOlderScripts(t *testing.T) {
	files, err := filepath.Glob("testdata/boxpublic-older/*.sh")
	if err != nil || len(files) != len(boxPublicOlder) {
		t.Fatalf("%d older scripts kept for %d known: %v", len(files), len(boxPublicOlder), err)
	}
	if olderPublicScript(boxPublicScript) {
		t.Fatal("the current script is listed as an older one")
	}
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !olderPublicScript(string(b)) || string(b) == boxPublicScript {
			t.Errorf("%s is not an older script doctor knows", f)
			continue
		}
		for _, n := range []boxNetNames{currentBoxNet, legacyBoxNet} {
			t.Run(n.Net+"/"+filepath.Base(f), func(t *testing.T) {
				f2, run := publicHost(n, "active", string(b), publicUnitText(n))
				l, _ := Detect(context.Background(), run, f2, "").Layer("oci")
				warn := strings.Join(l.Warnings, "\n")
				if !l.PublicBlock || l.PublicProblem != "" || !slices.Equal(l.PublicSteps, n.publicSteps(testPublicKept)) ||
					!strings.Contains(warn, "runs an older version of its script: it keeps a box from the router in front of this machine at its public address now, but after a firewall reset it can leave boxes unprotected") ||
					!strings.Contains(warn, RootCommand(n.publicSteps(testPublicKept))) || strings.Contains(warn, "is not kept") {
					t.Fatalf("block %v problem %q steps %d warnings %q", l.PublicBlock, l.PublicProblem, len(l.PublicSteps), l.Warnings)
				}
				r := Detect(context.Background(), run, f2, "")
				if steps := (ShareOptions{Report: r, Layer: "oci", RunnerDir: "/home/runner"}).RootSteps(); !slices.Contains(steps, "systemctl restart "+n.publicUnit()) {
					t.Errorf("share of runner boxes leaves the older script as it is: root line\n%s", strings.Join(steps, "\n"))
				}
			})
		}
	}
	// An older script that is not stopped or not under this unit file blocks
	// nothing doctor can vouch for.
	b, _ := os.ReadFile(files[0])
	for name, tc := range map[string]struct{ state, unit string }{"stopped": {"inactive", publicUnitText(currentBoxNet)}, "another unit file": {"active", "[Unit]\n"}} {
		f2, run := publicHost(currentBoxNet, tc.state, string(b), tc.unit)
		l, _ := Detect(context.Background(), run, f2, "").Layer("oci")
		if l.PublicBlock || l.PublicProblem == "" {
			t.Errorf("%s: block %v problem %q", name, l.PublicBlock, l.PublicProblem)
		}
	}
}

// A machine with no network yet gets the public unit in the same root line
// that makes it; share's root line adds it to a network made before it,
// when its boxes use the network, and doctor's does not (its warning has it).
func TestBoxPublicStepsInTheRootLines(t *testing.T) {
	f, run := dockerHost("", "inactive", "", "systemctl")
	r := Detect(context.Background(), run, f, "")
	if steps := r.RootSteps("oci"); !slices.Contains(steps, "systemctl restart potluck-box-net.service") || !slices.Contains(steps, "systemctl restart potluck-box-public.service") {
		t.Errorf("a machine with no network: doctor's root line\n%s", strings.Join(steps, "\n"))
	}
	f, run = publicHost(currentBoxNet, "", "", "")
	r = Detect(context.Background(), run, f, "")
	if steps := r.RootSteps("oci"); slices.Contains(steps, "systemctl restart potluck-box-public.service") {
		t.Errorf("a network made before its public unit: doctor's root line has it too:\n%s", strings.Join(steps, "\n"))
	}
	if steps := (ShareOptions{Report: r, Layer: "oci", RunnerDir: "/home/runner"}).RootSteps(); !slices.Contains(steps, "systemctl restart potluck-box-public.service") {
		t.Errorf("share of runner boxes on a network made before its public unit: root line\n%s", strings.Join(steps, "\n"))
	}
	if steps := (ShareOptions{Report: r, Layer: "oci", RunnerDir: "none"}).RootSteps(); slices.Contains(steps, "systemctl restart potluck-box-public.service") {
		t.Errorf("share of boxes with no network asks to add the public unit:\n%s", strings.Join(steps, "\n"))
	}
}

// publicScriptRun runs the public script once over kept (the kept file's
// text, or nil for none), with an nft that logs what it is given, and answers
// that log and what the script wrote to its stamp ("" for nothing).
func publicScriptRun(t *testing.T, kept []byte, link bool) (nftLog, stamp string) {
	t.Helper()
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	fakes := map[string]string{
		"nft":     "#!/bin/sh\n[ \"$1\" = -f ] && cat >>\"$NFT_LOG\"\n",
		"timeout": "#!/bin/sh\nshift\nexec \"$@\"\n",
		"setpriv": fakeSetpriv,
	}
	for name, body := range fakes {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "home", "public-addresses.json")
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		t.Fatal(err)
	}
	if kept != nil {
		target := file
		if link {
			target = filepath.Join(dir, "elsewhere")
			if err := os.Symlink(target, file); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(target, kept, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	script := filepath.Join(dir, "potluck-box-public")
	if err := os.WriteFile(script, []byte(boxPublicScript), 0o755); err != nil {
		t.Fatal(err)
	}
	st := filepath.Join(dir, "run", BoxNet)
	log := filepath.Join(dir, "nft.log")
	cmd := exec.Command("sh", script, BoxNet, BoxNetBridge, currentBoxNet.publicTable(), file, st, "1000:1000", "--once")
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "NFT_LOG=" + log, "TMPDIR=" + dir}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("public --once: %v: %s", err, out)
	}
	b, _ := os.ReadFile(log)
	s, _ := os.ReadFile(st)
	return string(b), string(s)
}

// keptFile is a kept file as the driver writes it, with addrs as given.
func keptFile(addrs ...string) []byte {
	q := make([]string, len(addrs))
	for i, a := range addrs {
		q[i] = `"` + a + `"`
	}
	cur := "null"
	if len(q) > 0 {
		cur = "[" + q[len(q)-1] + "]"
	}
	return []byte(`{"asked":"2026-12-10T12:00:00Z","tried":"0001-01-01T00:00:00Z","network":"192.168.1.20","current":` + cur + `,"addrs":[` + strings.Join(q, ",") + `]}`)
}

// One pass of the real script: the table always, and the set and the stamp
// only from a kept file that checks whole: at most 8 addresses, each a
// global IPv4 address written as the driver writes it, in a plain file under
// 4 KiB. Anything else loads no address and writes no stamp, so the driver
// starts no box.
func TestBoxPublicScriptChecksTheKeptFile(t *testing.T) {
	for _, b := range []string{"sh", "awk", "head", "paste", "mktemp"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("no %s here", b)
		}
	}
	nine := []string{"198.51.100.1", "198.51.100.2", "198.51.100.3", "198.51.100.4", "198.51.100.5", "198.51.100.6", "198.51.100.7", "198.51.100.8", "198.51.100.9"}
	log, stamp := publicScriptRun(t, keptFile("198.51.100.9", "203.0.113.7", "198.51.100.9"), false)
	if stamp != "198.51.100.9\n203.0.113.7\n" || !strings.Contains(log, "add element ip potluck_box_public public { 198.51.100.9,203.0.113.7 }") ||
		!strings.Contains(log, `add rule ip potluck_box_public from_box iifname "br-potluckbox" ip daddr @public counter drop`) || !strings.Contains(log, "flush set ip potluck_box_public public") {
		t.Fatalf("a good kept file: stamp %q, nft given:\n%s", stamp, log)
	}
	if log, stamp := publicScriptRun(t, keptFile(nine[:8]...), false); stamp != strings.Join(nine[:8], "\n")+"\n" || !strings.Contains(log, "add element") {
		t.Errorf("eight addresses: stamp %q", stamp)
	}
	refused := map[string][]byte{
		"no file":             nil,
		"empty":               {},
		"garbage":             []byte("flush ruleset\n"),
		"no addresses":        keptFile(),
		"addrs null":          []byte(`{"current":null,"addrs":null}`),
		"nine addresses":      keptFile(nine...),
		"private":             keptFile("203.0.113.7", "192.168.1.1"),
		"loopback":            keptFile("127.0.0.1"),
		"a CGNAT (tailnet)":   keptFile("100.100.100.100"),
		"an octet over 255":   keptFile("203.0.113.256"),
		"a leading zero":      keptFile("203.0.113.07"),
		"three octets":        keptFile("203.0.113"),
		"IPv6":                keptFile("2001:db8::1"),
		"an nft injection":    keptFile(`203.0.113.7 } ; flush ruleset ; add element ip x y { 1.1.1.1`),
		"two addrs keys":      []byte(`{"addrs":["203.0.113.7"],"addrs":["198.51.100.9"]}`),
		"spaced":              []byte(`{"addrs": ["203.0.113.7"]}`),
		"4 KiB or more":       append(keptFile("203.0.113.7"), []byte(strings.Repeat(" ", 4096))...),
		"unquoted":            []byte(`{"addrs":[203.0.113.7]}`),
		"an address and junk": []byte(`{"addrs":["203.0.113.7","x"]}`),
	}
	// Every range no box reaches is refused, at its first and last address:
	// the script's list is docs/network.md's (vmhost.BoxForbidden).
	for _, p := range vmhost.BoxForbidden() {
		first, last := prefixEnds(p)
		refused["forbidden "+p.String()+" first"] = keptFile(first.String())
		refused["forbidden "+p.String()+" last"] = keptFile(last.String())
	}
	for name, kept := range refused {
		t.Run(name, func(t *testing.T) {
			log, stamp := publicScriptRun(t, kept, false)
			if stamp != "" || strings.Contains(log, "add element") || strings.Contains(log, "flush set") {
				t.Errorf("loaded from a file that is not the driver's: stamp %q, nft given:\n%s", stamp, log)
			}
			if !strings.Contains(log, "add chain ip potluck_box_public from_box") {
				t.Errorf("the table is not loaded:\n%s", log)
			}
		})
	}
	// The addresses just outside each range are global, and taken.
	for _, p := range vmhost.BoxForbidden() {
		first, last := prefixEnds(p)
		var edge []string
		if b := first.Prev(); b.IsValid() && vmhost.PublicAddressOK(b) {
			edge = append(edge, b.String())
		}
		if a := last.Next(); a.IsValid() && vmhost.PublicAddressOK(a) {
			edge = append(edge, a.String())
		}
		if len(edge) == 0 {
			continue
		}
		if _, stamp := publicScriptRun(t, keptFile(edge...), false); stamp != strings.Join(edge, "\n")+"\n" {
			t.Errorf("just outside %s: stamp %q, want %v", p, stamp, edge)
		}
	}
	// A link is read as the owner, who could read its target anyway (the
	// root case: TestBoxPublicScriptNeverReadsAsRootWhatTheOwnerCannot).
	if _, stamp := publicScriptRun(t, keptFile("203.0.113.7"), true); stamp != "203.0.113.7\n" {
		t.Errorf("a kept file that is a link to one its owner reads: stamp %q", stamp)
	}
}

// Run as the unit runs it, the script follows the kept file: an address the
// driver adds is loaded within a second or two, and a file that stops
// checking leaves what was loaded.
func TestBoxPublicScriptFollowsTheKeptFile(t *testing.T) {
	for _, b := range []string{"sh", "awk", "head", "paste", "mktemp", "sleep"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("no %s here", b)
		}
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range map[string]string{"nft": "#!/bin/sh\ncat >/dev/null\n", "timeout": "#!/bin/sh\nshift\nexec \"$@\"\n", "setpriv": fakeSetpriv} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	file, st := filepath.Join(dir, "kept.json"), filepath.Join(dir, "run", BoxNet)
	write := func(b []byte) {
		t.Helper()
		tmp := file + ".new"
		if err := os.WriteFile(tmp, b, 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(tmp, file); err != nil {
			t.Fatal(err)
		}
	}
	write(keptFile("198.51.100.9"))
	script := filepath.Join(dir, "potluck-box-public")
	if err := os.WriteFile(script, []byte(boxPublicScript), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", script, BoxNet, BoxNetBridge, currentBoxNet.publicTable(), file, st, "1000:1000")
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "TMPDIR=" + dir}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	wait := func(want string) {
		t.Helper()
		for range 50 {
			if b, _ := os.ReadFile(st); string(b) == want {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		b, _ := os.ReadFile(st)
		t.Fatalf("loaded %q, want %q", b, want)
	}
	wait("198.51.100.9\n")
	write(keptFile("198.51.100.9", "203.0.113.7"))
	wait("198.51.100.9\n203.0.113.7\n")
	write([]byte("not the driver's"))
	time.Sleep(2500 * time.Millisecond)
	wait("198.51.100.9\n203.0.113.7\n")
}

// An "nft flush ruleset" takes the table and its addresses while the stamp
// still lists them (zm-e4u3.27.1): the running script puts both back within
// a second or two, not at its next 15 s reload. When the kept file does not
// check at that moment, the stamp goes, so the driver starts no box, until
// the file checks again.
func TestBoxPublicScriptReloadsAFlushedTableAtOnce(t *testing.T) {
	for _, b := range []string{"sh", "awk", "head", "paste", "mktemp", "sleep"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("no %s here", b)
		}
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	// nft keeps one fact, whether the table is there (NFT_TABLE), and logs
	// each load and each set of addresses.
	nft := `#!/bin/sh
case $1 in
-f)
	in=$(cat)
	case $in in *"add table"*) : >"$NFT_TABLE"; echo load >>"$NFT_LOG" ;; esac
	case $in in *"add element"*) [ -e "$NFT_TABLE" ] || exit 1; echo addrs >>"$NFT_LOG" ;; esac
	;;
list) [ -e "$NFT_TABLE" ] ;;
esac
`
	for name, body := range map[string]string{"nft": nft, "timeout": "#!/bin/sh\nshift\nexec \"$@\"\n", "setpriv": fakeSetpriv} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	file, st, table, log := filepath.Join(dir, "kept.json"), filepath.Join(dir, "run", BoxNet), filepath.Join(dir, "table"), filepath.Join(dir, "nft.log")
	if err := os.WriteFile(file, keptFile("203.0.113.7"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "potluck-box-public")
	if err := os.WriteFile(script, []byte(boxPublicScript), 0o755); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("sh", script, BoxNet, BoxNetBridge, currentBoxNet.publicTable(), file, st, "1000:1000")
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "TMPDIR=" + dir, "NFT_TABLE=" + table, "NFT_LOG=" + log}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	// wait: within the time, nft has been given want and the stamp is stamp
	// ("": none).
	wait := func(want, stamp string, within time.Duration) {
		t.Helper()
		for end := time.Now().Add(within); time.Now().Before(end); time.Sleep(100 * time.Millisecond) {
			b, _ := os.ReadFile(log)
			s, _ := os.ReadFile(st)
			if string(b) == want && string(s) == stamp {
				return
			}
		}
		b, _ := os.ReadFile(log)
		s, _ := os.ReadFile(st)
		t.Fatalf("nft given %q and stamp %q within %s, want %q and %q", b, s, within, want, stamp)
	}
	wait("load\naddrs\n", "203.0.113.7\n", 5*time.Second)
	time.Sleep(1500 * time.Millisecond) // a pass or two with the table there: nothing again
	wait("load\naddrs\n", "203.0.113.7\n", time.Millisecond)
	if err := os.Remove(table); err != nil { // the flush
		t.Fatal(err)
	}
	wait("load\naddrs\nload\naddrs\n", "203.0.113.7\n", 3*time.Second)
	// Flushed while the kept file does not check: the table, no addresses,
	// no stamp; then the same address once the file checks again.
	if err := os.WriteFile(file, []byte("not the driver's"), 0o644); err != nil {
		t.Fatal(err)
	}
	time.Sleep(1500 * time.Millisecond)
	if err := os.Remove(table); err != nil {
		t.Fatal(err)
	}
	wait("load\naddrs\nload\naddrs\nload\n", "", 3*time.Second)
	tmp := file + ".new"
	if err := os.WriteFile(tmp, keptFile("203.0.113.7"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, file); err != nil {
		t.Fatal(err)
	}
	wait("load\naddrs\nload\naddrs\nload\naddrs\n", "203.0.113.7\n", 3*time.Second)
}

// The script reads the kept file as a uid:gid it is given, never root's,
// and refuses to run with none.
func TestBoxPublicScriptNeedsAnOwnerNotRoot(t *testing.T) {
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "potluck-box-public")
	if err := os.WriteFile(script, []byte(boxPublicScript), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, owner := range []string{"", "0:0", "0:1000", "1000:0", "00:5", "5:00", "1000", "1000:", ":1000", "a:b", "1000:1000:1", "-1:5"} {
		out, err := exec.Command("sh", script, BoxNet, BoxNetBridge, currentBoxNet.publicTable(), filepath.Join(dir, "k"), filepath.Join(dir, "s"), owner, "--once").CombinedOutput()
		if err == nil || !strings.Contains(string(out), "owner must be") {
			t.Errorf("owner %q: %v: %s", owner, err, out)
		}
	}
	// A good one gets past that check (to the tools this host may lack).
	if out, _ := exec.Command("sh", script, BoxNet, BoxNetBridge, currentBoxNet.publicTable(), filepath.Join(dir, "k"), filepath.Join(dir, "s"), "1000:1000", "--once").CombinedOutput(); strings.Contains(string(out), "owner must be") {
		t.Errorf("1000:1000 refused: %s", out)
	}
	// And doctor, run as root, gives no unit that would read as root.
	old := publicOwner
	publicOwner = func() (int, int) { return 0, 0 }
	t.Cleanup(func() { publicOwner = old })
	f, run := publicHost(currentBoxNet, "", "", "")
	l, _ := Detect(context.Background(), run, f, "").Layer("oci")
	if len(l.PublicSteps) > 0 || !strings.Contains(l.PublicProblem, "doctor runs as root") || !strings.Contains(strings.Join(l.Warnings, "\n"), "doctor runs as root") {
		t.Errorf("doctor as root: problem %q steps %d warnings %q", l.PublicProblem, len(l.PublicSteps), l.Warnings)
	}
}

// The public table does what it is for, on a real kernel: in a network
// namespace with Potluck's bridge, a box behind it reaches an outside
// address and, once the script has loaded the kept file, not the stand-in
// for this machine's public address, which it reached before. It needs
// unprivileged user namespaces, nft, ip, nsenter and ping (CI's Linux
// runner); elsewhere it skips.
func TestBoxPublicBlocksOnARealKernel(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux only")
	}
	for _, b := range []string{"unshare", "nsenter", "nft", "ip", "ping", "timeout", "awk", "paste"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("no %s here: the public table is unproven on a kernel", b)
		}
	}
	if err := exec.Command("unshare", "-rn", "true").Run(); err != nil {
		t.Skipf("no unprivileged network namespace here (%v): the public table is unproven on a kernel", err)
	}
	const public, outside = "203.0.113.7", "198.51.100.50"
	dir := t.TempDir()
	script := filepath.Join(dir, "potluck-box-public")
	if err := os.WriteFile(script, []byte(boxPublicScript), 0o755); err != nil {
		t.Fatal(err)
	}
	kept := filepath.Join(dir, "public-addresses.json")
	if err := os.WriteFile(kept, keptFile("198.51.100.9", public), 0o644); err != nil {
		t.Fatal(err)
	}
	rig := `set -eu
D=$1 S=$2 K=$3
ip link set lo up
unshare -n sh -c 'echo $$ >"$0/box.pid.new"; mv "$0/box.pid.new" "$0/box.pid"; exec sleep 120' "$D" &
unshare -n sh -c 'echo $$ >"$0/out.pid.new"; mv "$0/out.pid.new" "$0/out.pid"; exec sleep 120' "$D" &
i=0; while [ ! -s "$D/box.pid" ] || [ ! -s "$D/out.pid" ]; do i=$((i+1)); [ $i -lt 100 ] || exit 3; sleep 0.1; done
bp=$(cat "$D/box.pid") op=$(cat "$D/out.pid")
trap 'kill $bp $op 2>/dev/null || :' EXIT
ip link add br-potluckbox type bridge
ip addr add 10.199.0.1/24 dev br-potluckbox
ip link set br-potluckbox up
ip link add vh type veth peer name vb
ip link set vh master br-potluckbox
ip link set vh up
ip link set vb netns "$bp"
nsenter -t "$bp" -n sh -c 'ip link set lo up; ip addr add 10.199.0.2/24 dev vb; ip link set vb up; ip route add default via 10.199.0.1'
# The two addresses are past this machine where this namespace may forward
# (a namespace of their own, routed), else this machine's own (a dummy
# interface: a container's /proc/sys is read-only); prerouting sees both.
if echo 1 2>/dev/null >/proc/sys/net/ipv4/ip_forward; then
	echo "mode routed"
	ip link add up0 type veth peer name up1
	ip addr add 192.0.2.1/24 dev up0
	ip link set up0 up
	ip link set up1 netns "$op"
	nsenter -t "$op" -n sh -c 'ip link set lo up; ip addr add 192.0.2.2/24 dev up1; ip addr add ` + public + `/32 dev up1; ip addr add ` + outside + `/32 dev up1; ip link set up1 up; ip route add default via 192.0.2.1'
	ip route add ` + public + `/32 via 192.0.2.2
	ip route add ` + outside + `/32 via 192.0.2.2
else
	echo "mode local"
	ip link add up0 type dummy
	ip addr add ` + public + `/32 dev up0
	ip addr add ` + outside + `/32 dev up0
	ip link set up0 up
fi
reach() { if nsenter -t "$bp" -n ping -n -c1 -W2 "$1" >/dev/null 2>&1; then echo "$2 reach $1"; else echo "$2 blocked $1"; fi; }
reach ` + outside + ` before
reach ` + public + ` before
PATH="$D/bin:$PATH" sh "$S" potluck-box br-potluckbox potluck_box_public "$K" "$D/stamp" 1000:1000 --once
reach ` + outside + ` after
reach ` + public + ` after
echo "stamp $(paste -sd, "$D/stamp")"
`
	fakeBin := filepath.Join(dir, "bin")
	if err := os.Mkdir(fakeBin, 0o755); err != nil {
		t.Fatal(err)
	}
	// Root in the namespace is this test's user: there is no other uid to
	// read as (the link race has its own test, as real root).
	if err := os.WriteFile(filepath.Join(fakeBin, "setpriv"), []byte(fakeSetpriv), 0o755); err != nil {
		t.Fatal(err)
	}
	rigFile := filepath.Join(dir, "rig.sh")
	if err := os.WriteFile(rigFile, []byte(rig), 0o755); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command("unshare", "-rn", "sh", rigFile, dir, script, kept).CombinedOutput()
	if err != nil {
		t.Fatalf("the rig: %v:\n%s", err, out)
	}
	got := string(out)
	t.Logf("the rig:\n%s", got)
	for _, want := range []string{"before reach " + outside, "before reach " + public, "after reach " + outside, "after blocked " + public, "stamp 198.51.100.9," + public} {
		if !strings.Contains(got, want) {
			t.Errorf("want %q:\n%s", want, got)
		}
	}
}

// prefixEnds is p's first and last address.
func prefixEnds(p netip.Prefix) (first, last netip.Addr) {
	b := p.Masked().Addr().As4()
	v := binary.BigEndian.Uint32(b[:]) | (1<<(32-p.Bits()) - 1)
	var l [4]byte
	binary.BigEndian.PutUint32(l[:], v)
	return p.Masked().Addr(), netip.AddrFrom4(l)
}
