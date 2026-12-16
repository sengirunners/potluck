package hostprobe

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/sengirunners/potluck/vmhost"
)

// Whether a box on Potluck's filtered network reaches the internet
// (zm-vqjm). Docker's own forwarding and NAT rules for the network are what
// let a box out, and they go with any firewall reset (an "nft flush
// ruleset", a firewalld reload): the network still exists and its unit is
// still active, so nothing else here sees it, and every runner job and
// sandbox on the network fails. Reading the rules needs root, so doctor and
// share run one short box on the network instead, made as the driver makes
// a box there (the same runtime, and its resolvers: --dns and a read-only
// resolv.conf, since Docker's embedded resolver is out of reach of a gVisor
// or Kata box; vmhost/oci.go), and say what to run when it does not get out.
// The check only reports: it never stops a binding or the daemon, so a
// machine lending keeps lending as it is.

// boxReachTimeout bounds the short box, boot included (Kata's is the
// slowest); boxReachDockerTimeout bounds each other docker call.
var (
	boxReachTimeout       = 90 * time.Second
	boxReachDockerTimeout = 15 * time.Second
)

// boxReachTries is how often the short box tries before it counts as not
// getting out: one dropped packet fails one try, and its restart advice ends
// running containers.
const boxReachTries = 2

// boxReachAsk asks resolver (an IP, port 53) for host's name servers, as a
// box asks the resolvers it is given. An NS lookup always goes to the
// resolver; an address lookup can be answered by /etc/hosts, which a box
// does not have. Tests replace it.
var boxReachAsk = func(ctx context.Context, resolver, host string) error {
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		d := net.Dialer{Timeout: 4 * time.Second}
		return d.DialContext(ctx, network, net.JoinHostPort(resolver, "53"))
	}}
	lctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	_, err := r.LookupNS(lctx, host)
	return err
}

// boxReachDial opens hostport from this machine itself, through its own
// resolver: when that fails too, the box network is not what is wrong.
// Tests replace it.
var boxReachDial = func(ctx context.Context, hostport string) error {
	d := net.Dialer{Timeout: 8 * time.Second}
	c, err := d.DialContext(ctx, "tcp", hostport)
	if err == nil {
		_ = c.Close()
	}
	return err
}

// boxReachScript runs in the box: exit 0 when a TCP connection to $0:$1
// opens, 65 when the image has neither bash with timeout nor nc, any other
// code when it does not open.
const boxReachScript = `if command -v bash >/dev/null 2>&1 && command -v timeout >/dev/null 2>&1; then
	exec timeout 8 bash -c 'exec 3<>"/dev/tcp/$0/$1"' "$0" "$1" 2>/dev/null
fi
command -v nc >/dev/null 2>&1 || exit 65
exec nc -w 8 "$0" "$1" </dev/null >/dev/null 2>&1`

// boxReach runs one short box of image on network names.Net with the given
// runtime and answers "" when it reached RunnerNetAllow, else what is wrong
// and what to run, in plain words.
func boxReach(ctx context.Context, run Runner, cli, runtime, image string, names boxNetNames) string {
	if cli != "docker" || runtime == "" || image == "" {
		return ""
	}
	cannot := func(why string) string {
		return fmt.Sprintf("could not tell whether a box on %s reaches the internet: %s", names.Net, why)
	}
	ictx, cancel := context.WithTimeout(ctx, boxReachDockerTimeout)
	r, err := run.Run(ictx, cli, "image", "inspect", "--format", "{{.Id}}", image)
	late := ictx.Err() != nil
	cancel()
	switch {
	case ctx.Err() != nil:
		return ""
	case err == nil && r.Exit != 0 && strings.Contains(strings.ToLower(r.Stderr), "no such image"):
		return fmt.Sprintf("whether a box on %s reaches the internet is not checked: %s is not on this machine yet (host pulls it, and checks then)", names.Net, image)
	case late:
		return cannot(fmt.Sprintf("docker image inspect did not answer within %s", boxReachDockerTimeout))
	case err != nil:
		return cannot(err.Error())
	case r.Exit != 0:
		return cannot(fmt.Sprintf("docker image inspect: exit %d: %s", r.Exit, oneLine(r.Stderr)))
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "potluck-boxreach-" + hex.EncodeToString(b)
	dns, cleanup, err := boxReachDNS()
	if err != nil {
		return cannot(err.Error())
	}
	defer cleanup()
	host, port, _ := strings.Cut(RunnerNetAllow, ":")
	a := append([]string{"run", "--rm", "--name", name, "--pull=never", "--network", names.Net, "--runtime", runtime}, dns...)
	a = append(a, "--cap-drop", "ALL", "--security-opt", "no-new-privileges", "--pids-limit", "64", "--memory", "256m", "--cpus", "1",
		"--entrypoint", "sh", image, "-c", boxReachScript, host, port)
	for try := 0; try < boxReachTries; try++ {
		var timedOut bool
		r, timedOut, err = runShortBox(ctx, run, cli, name, a)
		switch {
		case ctx.Err() != nil:
			return ""
		case timedOut:
			return cannot(fmt.Sprintf("the short box did not end within %s", boxReachTimeout))
		case err != nil:
			return cannot(err.Error())
		case r.Exit == 0:
			return ""
		case r.Exit == 65:
			return cannot(fmt.Sprintf("the short box did not run (exit 65: %s has neither bash nor nc)", image))
		case r.Exit >= 125: // docker itself (125 its own error, 126 and 127 the command)
			return cannot(fmt.Sprintf("the short box did not run (exit %d: %s)", r.Exit, oneLine(r.Stderr)))
		}
	}
	if why := hostOpens(ctx, host, port); why != nil {
		if why.resolvers {
			return fmt.Sprintf("a box on %s does not reach the internet (%s did not open from a short box there, in %d tries, though it opens from this machine), and this machine gets no answer from the resolvers a box is given by default (%s) either (%v): "+
				"this machine's network most likely blocks them, so a box there cannot resolve a name; let this machine's network pass them. "+
				"This check asks only those default resolvers, not ones set in oci_dns. Until then GitHub runners and sandboxes on it fail. Nothing was paused: this machine goes on lending as it is",
				names.Net, RunnerNetAllow, boxReachTries, strings.Join(vmhost.OCIDefaultDNS(), ", "), why.err)
		}
		return fmt.Sprintf("a box on %s does not reach the internet (%s did not open from a short box there), and neither does this machine (%v): "+
			"fix this machine's own connection first; until it is back, GitHub runners and sandboxes on it fail. Nothing was paused: this machine goes on lending as it is",
			names.Net, RunnerNetAllow, why.err)
	}
	return fmt.Sprintf("a box on %s does not reach the internet (%s did not open from a short box there, though it opens from this machine), so GitHub runners and sandboxes on it fail. "+
		"Most often Docker's forwarding rules for the network are gone: a firewall reload or an `nft flush ruleset` removes them while the network stays. "+
		"Fix: as root, systemctl restart docker. That ends every running container on this machine, boxes included (their jobs fail), and puts back Docker's rules and %s's filter: "+
		"run it when no job you care about is running, then run doctor again. Nothing was paused: this machine goes on lending as it is", names.Net, RunnerNetAllow, names.Unit)
}

// runShortBox runs the short box once, named name, and takes it away when
// its client did not wait for it to end (timedOut).
func runShortBox(ctx context.Context, run Runner, cli, name string, args []string) (r Result, timedOut bool, err error) {
	cctx, cancel := context.WithTimeout(ctx, boxReachTimeout)
	defer cancel()
	r, err = run.Run(cctx, cli, args...)
	if cctx.Err() != nil { // the box may outlive its client: take it away
		rctx, rcancel := context.WithTimeout(context.WithoutCancel(ctx), boxReachDockerTimeout)
		_, _ = run.Run(rctx, cli, "rm", "-f", name)
		rcancel()
	}
	return r, ctx.Err() == nil && cctx.Err() != nil, err
}

// hostMiss is why this machine does not reach host:port as a box would:
// resolvers when it opens host:port itself but none of the resolvers a box
// is given by default answers it, else the dial's error.
type hostMiss struct {
	resolvers bool
	err       error
}

// hostOpens is nil when this machine opens host:port and one of the
// resolvers a box is given by default answers it (a box can use no others;
// this machine's own resolver may answer where they are blocked). The dial
// goes first: a machine that is offline gets no answer from them either,
// and that is not a block.
func hostOpens(ctx context.Context, host, port string) *hostMiss {
	if err := boxReachDial(ctx, net.JoinHostPort(host, port)); err != nil {
		return &hostMiss{err: err}
	}
	var err error
	for _, ns := range vmhost.OCIDefaultDNS() {
		if err = boxReachAsk(ctx, ns, host); err == nil {
			return nil
		}
	}
	return &hostMiss{resolvers: true, err: err}
}

// boxReachDNS are the short box's DNS flags, as the driver gives a box on a
// named network with docker (vmhost dnsArgs): --dns for each of the
// driver's default resolvers and a read-only resolv.conf naming them, in a
// directory of its own that cleanup removes.
func boxReachDNS() (args []string, cleanup func(), err error) {
	dir, err := os.MkdirTemp("", "potluck-boxreach-")
	if err != nil {
		return nil, nil, err
	}
	cleanup = func() { _ = os.RemoveAll(dir) }
	p := filepath.Join(dir, "resolv.conf")
	var b strings.Builder
	b.WriteString("# potluck: the resolvers a box gets (oci_dns)\n")
	for _, ip := range vmhost.OCIDefaultDNS() {
		args = append(args, "--dns", ip)
		b.WriteString("nameserver " + ip + "\n")
	}
	switch {
	case !filepath.IsAbs(p) || strings.ContainsAny(p, ",=\"\n"):
		err = fmt.Errorf("a --mount source must be an absolute path without , = or \": %q", p)
	default:
		err = os.Chmod(dir, 0o755) // the engine and the box's user read it
		if err == nil {
			err = os.WriteFile(p, []byte(b.String()), 0o644)
		}
	}
	if err != nil {
		cleanup()
		return nil, nil, err
	}
	return append(args, "--mount", "type=bind,source="+p+",target=/etc/resolv.conf,readonly"), cleanup, nil
}

// CheckBoxNet runs doctor's check that a box on the oci layer's filtered
// network reaches the internet, with image (the layer's default) and the
// layer's runtime, and adds what it finds to the layer's Warnings. It does
// nothing when the network is not ready.
func CheckBoxNet(ctx context.Context, run Runner, r *Report, image string) {
	for i := range r.Layers {
		l := &r.Layers[i]
		if l.Name != "oci" || !l.Available || !IsBoxNet(l.Network) {
			continue
		}
		if p := boxReach(ctx, run, l.CLI, l.Runtime, image, boxNetOf(*l)); p != "" {
			l.Warnings = append(l.Warnings, p)
		}
	}
}
