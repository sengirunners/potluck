package hostprobe

import (
	"context"
	"errors"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
)

// boxReachRun is the short box's docker run as the driver makes a box on
// the filtered network with runsc: the resolvers as --dns and a read-only
// resolv.conf naming them (Docker's embedded resolver is out of a gVisor
// box's reach), a name, limits, and the probe of github.com:443.
var boxReachRun = regexp.MustCompile(`(?s)^docker run --rm --name (potluck-boxreach-[0-9a-f]{12}) --pull=never --network ` + BoxNet + ` --runtime runsc ` +
	`--dns 1\.1\.1\.1 --dns 8\.8\.8\.8 --mount type=bind,source=(/[^,]+/resolv\.conf),target=/etc/resolv\.conf,readonly ` +
	`--cap-drop ALL --security-opt no-new-privileges --pids-limit 64 --memory 256m --cpus 1 --entrypoint sh \S+ -c .* github\.com 443$`)

// hostReaches makes this machine's own dial of github.com:443 answer err
// for the test (nil: it opens), and the box's resolvers answer.
func hostReaches(t *testing.T, err error) {
	hostResolves(t, nil)
	old := boxReachDial
	boxReachDial = func(context.Context, string) error { return err }
	t.Cleanup(func() { boxReachDial = old })
}

// hostResolves makes this machine's query of each resolver a box is given
// answer err (nil: it answers), and records the resolvers it asked.
func hostResolves(t *testing.T, err error) *[]string {
	var asked []string
	old := boxReachAsk
	boxReachAsk = func(_ context.Context, resolver, _ string) error {
		asked = append(asked, resolver)
		return err
	}
	t.Cleanup(func() { boxReachAsk = old })
	return &asked
}

// reachRunner is a docker host whose short box on the filtered network
// exits with code (the image held when held), and whose conformance passes
// with a mail check. A docker run that is not the box as the driver makes
// it fails the test.
func reachRunner(t *testing.T, held bool, code int) *fakeRunner {
	return reachRunnerSeq(t, held, code)
}

// reachRunnerSeq is reachRunner whose n-th short box exits with codes[n]
// (the last code for every box after).
func reachRunnerSeq(t *testing.T, held bool, codes ...int) *fakeRunner {
	runs := 0
	return &fakeRunner{on: func(l string) (Result, bool) {
		switch {
		case strings.HasPrefix(l, "docker image inspect "):
			if !held {
				return Result{Exit: 1, Stderr: "Error: No such image: " + pinA + "\n"}, true
			}
			return Result{Stdout: "sha256:abc\n"}, true
		case strings.HasPrefix(l, "docker run "):
			m := boxReachRun.FindStringSubmatch(l)
			if m == nil {
				t.Errorf("the short box is not made as a box on the network is:\n%s", l)
				return Result{Exit: 125}, true
			}
			if b, err := os.ReadFile(m[2]); err != nil || string(b) != "# potluck: the resolvers a box gets (oci_dns)\nnameserver 1.1.1.1\nnameserver 8.8.8.8\n" {
				t.Errorf("the box's resolv.conf: %q %v", b, err)
			}
			code := codes[min(runs, len(codes)-1)]
			runs++
			return Result{Exit: code, Stderr: "docker: Error response from daemon: boom\n"}, true
		case strings.HasPrefix(l, "zm-run-conformance "):
			return Result{Stdout: "driver tart\nPASS  describe\nPASS  a box cannot send mail: smtp.example:587 (192.0.2.1:587) does not open\n"}, true
		}
		return Result{}, true
	}}
}

// boxNetReport is bigReport with Potluck's filtered network ready.
func boxNetReport() Report {
	r := bigReport()
	r.Layers[0].Network = BoxNet
	return r
}

// Doctor runs a short box on the filtered network, made as the driver makes
// a box there. When it does not get out and this machine does (Docker's
// forwarding rules gone), it warns in plain words with the root command
// that puts them back and what that command ends; when this machine does not
// get out either, it names no restart. The network stays the layer's, so
// nothing stops lending. A box that gets out says nothing; an image not
// held yet or a box that did not run says what was not checked.
func TestCheckBoxNetWarnsWhenABoxDoesNotGetOut(t *testing.T) {
	down := errors.New("dial tcp: connect: network is unreachable")
	for _, tc := range []struct {
		name      string
		held      bool
		code      int
		host      error
		want, not string
	}{
		{"gets out", true, 0, nil, "", ""},
		{"no forwarding rules", true, 1, nil, "a box on potluck-box does not reach the internet (github.com:443 did not open from a short box there, though it opens from this machine)", ""},
		{"the restart ends boxes", true, 124, nil, "systemctl restart docker. That ends every running container on this machine, boxes included", ""},
		{"this machine is offline", true, 1, down, "and neither does this machine (dial tcp: connect: network is unreachable): fix this machine's own connection first", "restart"},
		{"docker refused the box", true, 125, nil, "could not tell whether a box on potluck-box reaches the internet: the short box did not run (exit 125: docker: Error response from daemon: boom)", "restart"},
		{"image not held", false, 1, nil, "whether a box on potluck-box reaches the internet is not checked: " + pinA + " is not on this machine yet", "restart"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			hostReaches(t, tc.host)
			r := boxNetReport()
			run := reachRunner(t, tc.held, tc.code)
			CheckBoxNet(context.Background(), run, &r, pinA)
			l, _ := r.Layer("oci")
			warn := strings.Join(l.Warnings, "\n")
			if tc.want == "" && warn != "" || !strings.Contains(warn, tc.want) || tc.not != "" && strings.Contains(warn, tc.not) {
				t.Fatalf("warnings %q, want %q", l.Warnings, tc.want)
			}
			if l.Network != BoxNet || !l.Available {
				t.Fatalf("the check changed the layer: network %q available %v", l.Network, l.Available)
			}
			ran := strings.Contains(strings.Join(run.calls, "\n"), "docker run ")
			if ran != tc.held {
				t.Fatalf("ran a box %v with the image held %v: %q", ran, tc.held, run.calls)
			}
		})
	}
	// No ready network: no box.
	r := bigReport()
	run := reachRunner(t, true, 1)
	CheckBoxNet(context.Background(), run, &r, pinA)
	if len(run.calls) > 0 {
		t.Fatalf("a box ran with no network ready: %q", run.calls)
	}
}

// A box that did not get out on one try gets another before doctor warns
// (one dropped packet fails a try, and the warning's restart ends running
// containers); one that fails every try warns, after exactly that many.
func TestCheckBoxNetTriesAgainBeforeWarning(t *testing.T) {
	hostReaches(t, nil)
	for _, tc := range []struct {
		name  string
		codes []int
		warns bool
		boxes int
	}{
		{"one dropped try", []int{1, 0}, false, 2},
		{"every try fails", []int{1, 1}, true, boxReachTries},
		{"a box that did not run is not tried again", []int{125, 0}, true, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := boxNetReport()
			run := reachRunnerSeq(t, true, tc.codes...)
			CheckBoxNet(context.Background(), run, &r, pinA)
			l, _ := r.Layer("oci")
			boxes := strings.Count("\n"+strings.Join(run.calls, "\n"), "\ndocker run ")
			if (len(l.Warnings) > 0) != tc.warns || boxes != tc.boxes {
				t.Fatalf("warnings %q, %d boxes; want warning %v, %d boxes", l.Warnings, boxes, tc.warns, tc.boxes)
			}
		})
	}
}

// A machine on a network that blocks the resolvers a box can use cannot
// resolve a name either; doctor asks those resolvers itself before it blames
// Docker, and then names them and no restart. It asks only the default
// ones, and says so.
func TestCheckBoxNetBlamesTheResolversNotDocker(t *testing.T) {
	hostReaches(t, nil)
	asked := hostResolves(t, errors.New("read udp: i/o timeout"))
	r := boxNetReport()
	CheckBoxNet(context.Background(), reachRunner(t, true, 1), &r, pinA)
	l, _ := r.Layer("oci")
	warn := strings.Join(l.Warnings, "\n")
	if !strings.Contains(warn, "gets no answer from the resolvers a box is given by default (1.1.1.1, 8.8.8.8)") || !strings.Contains(warn, "asks only those default resolvers") ||
		strings.Contains(warn, "systemctl restart docker") || strings.Contains(warn, "will not help") {
		t.Fatalf("warnings %q", l.Warnings)
	}
	if strings.Join(*asked, " ") != "1.1.1.1 8.8.8.8" {
		t.Fatalf("asked %q", *asked)
	}
}

// A machine that is offline gets no answer from the box's resolvers either:
// that is its own connection, not a block of the resolvers.
func TestCheckBoxNetOfflineIsNotABlockedResolver(t *testing.T) {
	hostReaches(t, errors.New("dial tcp: lookup github.com: no such host"))
	hostResolves(t, errors.New("read udp: network is unreachable"))
	r := boxNetReport()
	CheckBoxNet(context.Background(), reachRunner(t, true, 1), &r, pinA)
	l, _ := r.Layer("oci")
	warn := strings.Join(l.Warnings, "\n")
	if !strings.Contains(warn, "fix this machine's own connection first") || strings.Contains(warn, "resolvers") || strings.Contains(warn, "systemctl restart docker") {
		t.Fatalf("warnings %q", l.Warnings)
	}
}

// One resolver answering is enough: the second is not asked, and the
// restart is advised.
func TestCheckBoxNetOneResolverAnswering(t *testing.T) {
	var dialed []string
	old, oldAsk := boxReachDial, boxReachAsk
	t.Cleanup(func() { boxReachDial, boxReachAsk = old, oldAsk })
	boxReachDial = func(_ context.Context, hp string) error { dialed = append(dialed, hp); return nil }
	var asked []string
	boxReachAsk = func(_ context.Context, ns, _ string) error {
		asked = append(asked, ns)
		if ns == "1.1.1.1" {
			return errors.New("timeout")
		}
		return nil
	}
	r := boxNetReport()
	CheckBoxNet(context.Background(), reachRunner(t, true, 1), &r, pinA)
	l, _ := r.Layer("oci")
	if !strings.Contains(strings.Join(l.Warnings, "\n"), "systemctl restart docker") || strings.Join(asked, " ") != "1.1.1.1 8.8.8.8" || strings.Join(dialed, " ") != "github.com:443" {
		t.Fatalf("warnings %q asked %q dialed %q", l.Warnings, asked, dialed)
	}
}

// The resolver probe asks the resolver itself: a name in /etc/hosts
// (localhost is in every one) is no answer from a resolver that is not
// there, so a restart is not advised on its strength.
func TestBoxReachAskIsNotAnsweredByHostsFile(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if err := boxReachAsk(ctx, "127.0.0.1", "localhost"); err == nil {
		t.Fatal("no resolver on 127.0.0.1 answered for localhost: the probe read /etc/hosts")
	}
}

// ctxRunner runs on for every command, with its context.
type ctxRunner func(ctx context.Context, line string) Result

func (f ctxRunner) Run(ctx context.Context, name string, args ...string) (Result, error) {
	return f(ctx, strings.Join(append([]string{name}, args...), " ")), nil
}

// A short box that does not end in time is removed by its name, and the
// check says it could not tell.
func TestCheckBoxNetRemovesABoxThatDoesNotEnd(t *testing.T) {
	old := boxReachTimeout
	boxReachTimeout = 50 * time.Millisecond
	t.Cleanup(func() { boxReachTimeout = old })
	var name, removed string
	run := ctxRunner(func(ctx context.Context, l string) Result {
		switch {
		case strings.HasPrefix(l, "docker run "):
			if m := boxReachRun.FindStringSubmatch(l); m != nil {
				name = m[1]
			}
			<-ctx.Done()
			return Result{Exit: -1}
		case strings.HasPrefix(l, "docker rm -f "):
			if ctx.Err() != nil {
				t.Error("the box is removed with a context already done")
			}
			removed = strings.TrimPrefix(l, "docker rm -f ")
		}
		return Result{}
	})
	r := boxNetReport()
	CheckBoxNet(context.Background(), run, &r, pinA)
	l, _ := r.Layer("oci")
	if name == "" || removed != name || !strings.Contains(strings.Join(l.Warnings, "\n"), "could not tell whether a box on potluck-box reaches the internet: the short box did not end within") {
		t.Fatalf("box %q removed %q; warnings %q", name, removed, l.Warnings)
	}
}

// Share runs the same short box after its pulls and notes what it finds;
// it refuses nothing for it: conformance decides, and here binds.
func TestShareNotesABoxThatDoesNotGetOut(t *testing.T) {
	hostReaches(t, nil)
	bind := binderFunc(func(context.Context, computeapi.BindRunTargetRequest) (computeapi.RunTargetView, error) {
		return computeapi.RunTargetView{}, nil
	})
	o := ShareOptions{Report: boxNetReport(), Images: []string{pinA}, NamePrefix: "h", Sizes: []string{"c1m2"}, OCINetwork: BoxNet, NetMail: []string{"smtp.example"}}
	res, err := shareOn(context.Background(), reachRunner(t, true, 1), bind, o)
	notes := strings.Join(res.Notes, "\n")
	if err != nil || !strings.Contains(notes, "does not reach the internet") || !strings.Contains(notes, "systemctl restart docker") || !res.Sizes[0].Passed {
		t.Fatalf("%v; passed %v; notes %q", err, len(res.Sizes) > 0 && res.Sizes[0].Passed, res.Notes)
	}
	res, err = shareOn(context.Background(), reachRunner(t, true, 0), bind, o)
	if err != nil || strings.Contains(strings.Join(res.Notes, "\n"), "reach the internet") {
		t.Fatalf("a box that gets out: %v; notes %q", err, res.Notes)
	}
}
