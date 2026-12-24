package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/sengirunners/potluck/attach"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/conformance/refdriver"
	"github.com/sengirunners/potluck/hostprobe"
	"github.com/sengirunners/potluck/internal/upgrade"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/daemonrecord"
	"github.com/sengirunners/potluck/kit/release"
	"github.com/sengirunners/potluck/kit/server"
	"github.com/sengirunners/potluck/kit/swap"
	"github.com/sengirunners/potluck/kit/tailnet"
	"github.com/sengirunners/potluck/kit/tailnet/tailnettest"
	"github.com/sengirunners/potluck/kit/teamlink"
	"github.com/sengirunners/potluck/menubar"
	"github.com/sengirunners/potluck/runtarget"
	"github.com/sengirunners/potluck/wiring"
)

// noop is a module that serves nothing: a program built on Potluck adds
// modules of its own on top of wiring.Compute.
type noop struct{}

func (noop) Routes(*core.Router) {}

// startProgram starts, in home, a daemon wired as a program built on
// Potluck runs it: its own names (home SUPPER_HOME or ~/.supper, socket
// supper.sock), config.Program "supper", wiring.Compute plus one module of its
// own. It returns once the daemon is in the machine's records.
func startProgram(t *testing.T, tn *tailnettest.Net, home string) *machine {
	t.Helper()
	config.Use(config.Names{HomeEnvs: []string{"SUPPER_HOME"}, HomeDirs: []string{".supper"}, Sockets: []string{"supper.sock"}})
	config.Program, config.Lacks, config.MachineSuffix = "supper", nil, ""
	defer UseHome()
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadFrom(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Human, cfg.Machine = "supper-human", "solo"
	cfg.File.Admission = config.Admission{MinMemoryFreePercent: 1, MaxSwapUsedMB: 1 << 40, MinDiskFreeMB: 1}
	ctx, cancel := context.WithCancel(context.Background())
	dm, err := server.New(ctx, cfg, slog.New(slog.NewTextHandler(io.Discard, nil)), func(d *core.Deps) ([]core.Module, error) {
		mods, err := wiring.Compute(d)
		return append(mods, noop{}), err
	})
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	for _, m := range dm.Modules() {
		if s, ok := m.(*tailnet.Service); ok {
			s.NewNode = tn.NodeFunc(tailnettest.Identity{NodeID: "nsupper", NodeKey: "nodekey:supper", Login: "judy@example.com", Host: "solo"})
		}
	}
	done := make(chan error, 1)
	go func() { done <- dm.Serve(ctx) }()
	t.Cleanup(func() {
		cancel()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Errorf("supper's daemon did not stop")
		}
	})
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		if live, _ := daemonrecord.Live(ctx, nil); len(live) > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("supper's daemon wrote no machine record")
		}
	}
	return &machine{name: "supper", home: home, dm: dm}
}

// runAs runs one potluck command line as the binary would on this machine,
// with POTLUCK_HOME as given ("" unset).
func runAs(t *testing.T, potluckHome string, args ...string) (stdout, stderr string, code int) {
	t.Helper()
	t.Setenv(EnvHome, potluckHome)
	var o, e bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	code = Run(ctx, args, strings.NewReader(""), &o, &e)
	if os.Getenv("POTLUCK_TEST_SHOW") != "" {
		t.Logf("$ potluck %s\n%s%s(exit %d)", strings.Join(args, " "), o.String(), e.String(), code)
	}
	return o.String(), e.String(), code
}

func okAs(t *testing.T, potluckHome string, args ...string) string {
	t.Helper()
	o, e, code := runAs(t, potluckHome, args...)
	if code != 0 {
		t.Fatalf("potluck %s: exit %d\nstdout:\n%s\nstderr:\n%s", strings.Join(args, " "), code, o, e)
	}
	return o
}

// One daemon per machine: on a machine whose Potluck daemon is another
// program's (built on Potluck: wiring.Compute plus its own module), and no
// home of potluck's own, potluck's commands use that daemon: status, host
// status and a sandbox's life, all through its socket. Potluck makes no home
// of its own, starts no daemon, and refuses to start one or to write that
// program's home. With POTLUCK_HOME set, potluck runs its own daemon beside
// it, and both are in the machine's records.
func TestPotluckUsesAnotherProgramsDaemon(t *testing.T) {
	oldRunner, oldDetect, oldDriver := shareRunner, detectHost, shareDriver
	t.Cleanup(func() {
		shareRunner, detectHost, shareDriver = oldRunner, oldDetect, oldDriver
	})
	t.Cleanup(teamlink.SetBeatEvery(time.Hour)) // beaten by hand, below
	shareRunner = runnerFunc(func(context.Context, string, ...string) (hostprobe.Result, error) {
		return hostprobe.Result{Stdout: "PASS"}, nil
	})
	detectHost = func(context.Context, string) hostprobe.Report {
		return hostprobe.Report{OS: "linux", Arch: "amd64", Cores: 8, RAMMB: 16 << 10, FreeDiskGB: 100, KVM: true,
			Layers: []hostprobe.Layer{{Name: "oci", Available: true, Supported: true, CLI: "docker", Runtime: "runsc", Runtimes: []string{"runsc"}}}}
	}
	shareDriver = "ref"

	user, err := os.MkdirTemp("", "pu") // short: the sockets under it have a limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(user) })
	user, _ = filepath.EvalSymlinks(user)
	t.Setenv("HOME", user)
	records := filepath.Join(user, ".local", "state", "potluck", "daemons")
	t.Setenv(daemonrecord.EnvDir, records)
	t.Setenv("SUPPER_HOME", "")

	supper := startProgram(t, tailnettest.New(), filepath.Join(user, ".supper"))
	fix, _ := filepath.EvalSymlinks(t.TempDir())
	state := filepath.Join(fix, "state")
	drv, err := refdriver.Install(fix, state, "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { refdriver.KillAll(state) })
	module[*runtarget.Service](t, supper).SetLookPath(func(string) (string, error) { return drv, nil })
	installed := filepath.Join(supper.home, runtarget.DriversDir, "zm-run-ref")
	if err := os.MkdirAll(filepath.Dir(installed), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(drv, installed); err != nil {
		t.Fatal(err)
	}
	stop := beat(module[*teamlink.Service](t, supper))
	defer stop()

	ownHome := filepath.Join(user, HomeDir)
	if out := okAs(t, "", "status"); !strings.Contains(out, "using supper's daemon") || !strings.Contains(out, "~/.supper") {
		t.Fatalf("status:\n%s", out)
	}
	var st struct {
		Home     string `json:"home"`
		DaemonOf *struct {
			Program string `json:"program"`
		} `json:"daemon_of"`
	}
	if err := json.Unmarshal([]byte(okAs(t, "", "--json", "status")), &st); err != nil || st.Home != supper.home || st.DaemonOf == nil || st.DaemonOf.Program != "supper" {
		t.Fatalf("status --json: %+v %v", st, err)
	}
	if out := okAs(t, "", "create", "--via", "tunnel", "trial"); !strings.Contains(out, "pool trial is ready") {
		t.Fatalf("create:\n%s", out)
	}
	if out := okAs(t, "", "host", "--image", refPin, "--sizes", "c1m2", "--name-prefix", "solo", "--reclaim-idle-s", "0", "--no-sudo"); !strings.Contains(out, "shared solo-c1m2") {
		t.Fatalf("host:\n%s", out)
	}
	var hs menubar.Status
	if err := json.Unmarshal([]byte(okAs(t, "", "--json", "host", "status")), &hs); err != nil || hs.Menu.Title == "Potluck is not running" {
		t.Fatalf("host status: %+v %v", hs, err)
	}
	out := okAs(t, "", "sandbox", "create", "--ttl", "5m")
	id, _, _ := strings.Cut(strings.TrimSpace(out), " ")
	if !strings.Contains(out, " ready ") {
		t.Fatalf("sandbox create:\n%s", out)
	}
	if o := okAs(t, "", "sandbox", "exec", id, "--", "echo", "hi"); o != "hi\n" {
		t.Fatalf("exec: %q", o)
	}
	okAs(t, "", "sandbox", "rm", id)

	// What starts or stops a daemon, or writes supper's home itself, is refused.
	for _, args := range [][]string{{"daemon"}, {"daemon", "--detach"}, {"daemon", "stop"}, {"daemon", "preflight"}, {"driver", "pin", "ref"},
		{"isolation", "test", "solo-c1m2"}, {"host", "shelf", "status"}, {"host", "shelf", "fill", "--go-sum", "go.sum"}} {
		_, e, code := runAs(t, "", args...)
		if code != 1 || !strings.Contains(e, "supper's") || !strings.Contains(e, "POTLUCK_HOME=") {
			t.Errorf("potluck %s: exit %d\n%s", strings.Join(args, " "), code, e)
		}
	}
	for _, f := range []string{fileAutostartLock, release.StateFile, swap.FileLock, config.FileLog} {
		if _, err := os.Stat(filepath.Join(supper.home, f)); !os.IsNotExist(err) {
			t.Errorf("potluck wrote %s into supper's home: %v", f, err)
		}
	}
	if _, err := os.Stat(ownHome); !os.IsNotExist(err) {
		t.Fatalf("potluck made a home of its own beside supper's daemon: %v", err)
	}
	if all, _ := daemonrecord.Read(records); len(all) != 1 || all[0].Program != "supper" {
		t.Fatalf("records: %+v", all)
	}
	if _, err := client.NewUnix(filepath.Join(supper.home, "supper.sock")).Health(context.Background()); err != nil {
		t.Fatalf("supper's daemon after potluck's refusals: %v", err)
	}

	// POTLUCK_HOME naming supper's home chooses supper's daemon.
	if out := okAs(t, supper.home, "status"); !strings.Contains(out, "using supper's daemon") {
		t.Fatalf("status with POTLUCK_HOME=supper's home:\n%s", out)
	}

	// POTLUCK_HOME set to a home of potluck's own: potluck's own daemon,
	// beside supper's, and a record for each.
	pl := startMachine(t, tailnettest.New(), "pl", "judy@example.com")
	if out := okAs(t, pl.home, "status"); strings.Contains(out, "supper") || !strings.HasPrefix(out, "potluck ") {
		t.Fatalf("status with POTLUCK_HOME set:\n%s", out)
	}
	live, err := daemonrecord.Live(context.Background(), nil)
	slices.SortFunc(live, func(a, b daemonrecord.Record) int { return strings.Compare(b.Program, a.Program) }) // supper, potluck
	if err != nil || len(live) != 2 || live[0].Program != "supper" || live[1].Program != "potluck" || live[1].Home != pl.home {
		t.Fatalf("live records: %+v %v", live, err)
	}
	// Potluck's own daemon serves compute, so supper's commands' rule would
	// find it; potluck's never attaches to its own program's.
	if got, _, err := attach.Choose(attach.Facts{}, func(keep func(daemonrecord.Record) bool) ([]daemonrecord.Record, []daemonrecord.Record, error) {
		if keep(live[1]) {
			return live[1:], live[1:], nil
		}
		return nil, nil, nil
	}); err != nil || got != nil {
		t.Fatalf("potluck attached to its own program's daemon: %+v %v", got, err)
	}
}

// A home of potluck's own that holds nothing (what a daemon start beside
// another program's daemon leaves, and the menu bar item's note) does not
// hide that daemon: status, host status and the refusals are as with no own
// home (uninstall too is the other program's). A potluck daemon still
// running there is named, and daemon stop stops it. Once the home holds a
// pool it is potluck's own again.
func TestEmptyOwnHomeYieldsToAnotherProgramsDaemon(t *testing.T) {
	user, err := os.MkdirTemp("", "pe") // short: the sockets under it have a limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(user) })
	user, _ = filepath.EvalSymlinks(user)
	t.Setenv("HOME", user)
	records := filepath.Join(user, ".local", "state", "potluck", "daemons")
	t.Setenv(daemonrecord.EnvDir, records)
	t.Setenv("SUPPER_HOME", "")
	t.Cleanup(teamlink.SetBeatEvery(time.Hour))
	supper := startProgram(t, tailnettest.New(), filepath.Join(user, ".supper"))

	own := filepath.Join(user, HomeDir)
	if err := os.MkdirAll(filepath.Join(own, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := config.ClaimHome(own, config.Program); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{config.FileLog, "menubar-seen.json", "served.json"} {
		if err := os.WriteFile(filepath.Join(own, f), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if out := okAs(t, "", "status"); !strings.Contains(out, "using supper's daemon") || strings.Contains(out, "second potluck daemon") {
		t.Fatalf("status beside an empty own home:\n%s", out)
	}
	var hs menubar.Status
	if err := json.Unmarshal([]byte(okAs(t, "", "--json", "host", "status")), &hs); err != nil || hs.Menu.Title == "Potluck is not running" {
		t.Fatalf("host status beside an empty own home: %+v %v", hs.Menu, err)
	}
	if _, e, code := runAs(t, "", "daemon", "--detach"); code != 1 || !strings.Contains(e, "already has a Potluck daemon: supper's") {
		t.Fatalf("daemon --detach beside an empty own home: exit %d\n%s", code, e)
	}
	if _, e, code := runAs(t, "", "daemon", "stop"); code != 1 || !strings.Contains(e, "supper's") { // none of potluck's runs there
		t.Fatalf("daemon stop with no potluck daemon on the empty home: exit %d\n%s", code, e)
	}
	if _, e, code := runAs(t, "", "uninstall", "--dry-run"); code != 1 || !strings.Contains(e, "belongs to supper") {
		t.Fatalf("uninstall --dry-run beside an empty own home: exit %d\n%s", code, e)
	}

	// A potluck daemon left running on the empty home is named, with how to
	// stop it, and daemon stop stops it.
	sock := filepath.Join(own, SocketName)
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{}, 1)
	oldGone := processGone // it runs in this test's process
	t.Cleanup(func() { processGone = oldGone })
	processGone = func(int) bool { return true }
	srv := &http.Server{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.SetHeader(w.Header(), api.HeaderProtocol, api.WireProtocol)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "pid": os.Getpid()})
		if r.URL.Path == "/v0/daemon/stop" { // it stops: its socket goes
			_ = http.NewResponseController(w).Flush() // the reply is out before Close cuts the connection
			stopped <- struct{}{}
			go srv.Shutdown(context.Background()) // after this reply is written
		}
	})
	srv.Handler = handler
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Close() })
	if err := daemonrecord.Write(context.Background(), records, daemonrecord.Record{Program: config.Program, Home: own, Socket: sock, PID: os.Getpid(), Modules: wiring.ComputeModules}); err != nil {
		t.Fatal(err)
	}
	out := okAs(t, "", "status")
	stop := "potluck daemon stop"
	if !strings.Contains(out, "using supper's daemon") || !strings.Contains(out, "second potluck daemon runs on ~/"+HomeDir) || !strings.Contains(out, stop) {
		t.Fatalf("status with a potluck daemon on the empty home:\n%s", out)
	}
	var st struct {
		Stray *struct {
			Home string `json:"home"`
			Stop string `json:"stop"`
		} `json:"stray"`
	}
	if err := json.Unmarshal([]byte(okAs(t, "", "--json", "status")), &st); err != nil || st.Stray == nil || st.Stray.Home != own || st.Stray.Stop != stop {
		t.Fatalf("status --json: %+v %v", st.Stray, err)
	}
	okAs(t, "", "daemon", "stop")
	select {
	case <-stopped:
	default:
		t.Fatal("daemon stop did not reach the potluck daemon on the empty home")
	}
	if _, err := os.Stat(filepath.Join(supper.home, "supper.sock")); err != nil {
		t.Fatalf("supper's daemon after potluck's daemon stop: %v", err)
	}

	// Holding a pool, the home is potluck's own again, as today.
	if err := os.MkdirAll(filepath.Join(own, "projects", "01JPOOL"), 0o700); err != nil {
		t.Fatal(err)
	}
	if o, e, _ := runAs(t, "", "status"); strings.Contains(o+e, "supper") {
		t.Fatalf("status with a pool in the own home used supper's daemon:\n%s%s", o, e)
	}

	// What a first potluck daemon start leaves holds nothing (last: its
	// machine record is potluck's one).
	if first := startMachine(t, tailnettest.New(), "first", "judy@example.com"); attach.Holds(first.home) {
		ents, _ := os.ReadDir(first.home)
		t.Fatalf("a first daemon start's home holds something: %v", ents)
	}
}

// A client never starts another program's daemon, nor a daemon on another
// program's home; it starts potluck's own when the command may. Where the
// machine's daemon is another program's and down, it waits for that one and
// starts nothing.
func TestClientStartsOnlyPotlucksDaemon(t *testing.T) {
	old := attach.StartWait
	t.Cleanup(func() { attach.StartWait = old })
	attach.StartWait = 0
	t.Setenv(daemonrecord.EnvDir, t.TempDir())
	oldSpawn := spawnDetached // never the test binary, whatever a start calls
	t.Cleanup(func() { spawnDetached = oldSpawn })
	spawnDetached = func(context.Context, swap.Detach) (*swap.Detached, error) {
		t.Error("a daemon was started")
		return nil, errors.New("not started in a test")
	}
	t.Setenv(EnvNoAutostart, "")
	t.Setenv(EnvBoxCredential, "")
	root := programApp(Program{}, nil, io.Discard, io.Discard).root()
	create, _, err := root.Find([]string{"sandbox", "create"})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := config.LoadClientFrom(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	supper := &daemonrecord.Record{Program: "supper", Home: "/u/.supper", Socket: "/u/.supper/supper.sock"}
	for _, tc := range []struct {
		name  string
		home  daemonHome
		start bool
	}{
		{"potluck's own home", daemonHome{Cfg: cfg, Existed: true}, true},
		{"another program's daemon", daemonHome{Cfg: cfg, Other: supper, Owner: "supper", Existed: true}, false},
		{"another program's home, its daemon not running", daemonHome{Cfg: cfg, Owner: "supper", Existed: true}, false},
		{"the machine's daemon another program's, down", daemonHome{Cfg: cfg, Down: supper, Owner: "supper", Existed: true}, true},
	} {
		a := programApp(Program{}, nil, io.Discard, io.Discard)
		a.running, a.homeDone, a.homeV = create, true, tc.home
		c, _, err := a.client()
		if err != nil {
			t.Fatal(err)
		}
		if (c.Autostart != nil) != tc.start {
			t.Errorf("%s: may start a daemon %v, want %v", tc.name, c.Autostart != nil, tc.start)
		}
		if tc.home.Down != nil && c.Autostart != nil { // it waits, then says which program to start
			if err := c.Autostart(context.Background()); err == nil || !strings.Contains(err.Error(), "start supper") {
				t.Errorf("%s: %v", tc.name, err)
			}
		}
	}
}

// potluck daemon, and what writes a home, refuse a home another program
// claimed, while its daemon is not running.
func TestPotluckRefusesAnotherProgramsHome(t *testing.T) {
	home, err := os.MkdirTemp("", "pl")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(home) })
	if err := config.ClaimHome(home, "supper"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"daemon"}, {"driver", "pin", "ref"}} {
		_, e, code := runAs(t, home, args...)
		if code != 1 || !strings.Contains(e, "is supper's home") {
			t.Errorf("potluck %s on supper's home: exit %d\n%s", strings.Join(args, " "), code, e)
		}
	}
	if ents, _ := os.ReadDir(home); len(ents) != 1 {
		t.Errorf("potluck wrote into supper's home: %d files", len(ents))
	}
}

// potluck upgrade installs the programs alone, and touches no home, when it
// has no home of its own yet, the home is another program's, or the rule
// that picks one refuses.
func TestUpgradeFilesOnly(t *testing.T) {
	cfg, _ := config.LoadClientFrom("/u/.potluck")
	supper := &daemonrecord.Record{Program: "supper", Home: "/u/.supper", PID: 7}
	for _, tc := range []struct {
		name string
		home daemonHome
		err  error
		want string // in the reason; "" upgrades the home and daemon too
	}{
		{"potluck's own home", daemonHome{Cfg: cfg, Existed: true}, nil, ""},
		{"no home yet", daemonHome{Cfg: cfg}, nil, "no home yet"},
		{"another program's daemon", daemonHome{Cfg: cfg, Other: supper, Owner: "supper", Existed: true}, nil,
			"this machine's Potluck daemon is supper's (home /u/.supper, pid 7), and potluck's commands use it; potluck upgrade leaves that daemon and its home as they are: supper keeps them, so update supper its own way"},
		{"another program's home", daemonHome{Cfg: cfg, Owner: "supper", Existed: true}, nil, "supper's home"},
		{"the rule refuses", daemonHome{}, errors.New("more than one Potluck daemon"), "more than one"},
	} {
		got := filesOnlyWhy(tc.home, tc.err)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}

	stage, dir := t.TempDir(), filepath.Join(t.TempDir(), "bin")
	if err := os.WriteFile(filepath.Join(stage, "potluck"), []byte("new"), 0o755); err != nil {
		t.Fatal(err)
	}
	var o bytes.Buffer
	a := programApp(Program{}, nil, &o, io.Discard)
	if err := a.upgradeFilesOnly(t.Context(), dir, stage, upgrade.Staged{Names: []string{"potluck"}}, driverHolds{}, "the reason", false); err != nil {
		t.Fatal(err)
	}
	if b, err := os.ReadFile(filepath.Join(dir, "potluck")); err != nil || string(b) != "new" || !strings.Contains(o.String(), "the reason") {
		t.Fatalf("installed %q %v; said %q", b, err, o.String())
	}
}

// A command that would make potluck's first home waits a moment for a
// daemon of another program that is restarting, rather than starting a
// second daemon whose new home would keep the machine.
func TestAutostartWaitsForARestartingDaemon(t *testing.T) {
	user, err := os.MkdirTemp("", "pw")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(user) })
	t.Setenv("HOME", user)
	t.Setenv(EnvHome, "")
	records := filepath.Join(user, "records")
	t.Setenv(daemonrecord.EnvDir, records)
	old := attach.StartWait
	t.Cleanup(func() { attach.StartWait = old })

	// No records directory: nothing built on Potluck ran here; no wait.
	attach.StartWait = time.Hour
	if o := programApp(Program{}, nil, io.Discard, io.Discard).otherStarting(context.Background()); o != nil {
		t.Fatalf("no records: %+v", o)
	}
	if err := os.MkdirAll(records, 0o700); err != nil {
		t.Fatal(err)
	}
	attach.StartWait = 200 * time.Millisecond
	if o := programApp(Program{}, nil, io.Discard, io.Discard).otherStarting(context.Background()); o != nil {
		t.Fatalf("no daemon came back: %+v", o)
	}

	// supper's daemon comes back while the command waits.
	sock := filepath.Join(user, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.SetHeader(w.Header(), api.HeaderProtocol, api.WireProtocol)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "pid": os.Getpid()})
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { srv.Close() })
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = daemonrecord.Write(context.Background(), records, daemonrecord.Record{Program: "supper", Home: filepath.Join(user, ".supper"),
			Socket: sock, PID: os.Getpid(), Modules: wiring.ComputeModules})
	}()
	attach.StartWait = 10 * time.Second
	if o := programApp(Program{}, nil, io.Discard, io.Discard).otherStarting(context.Background()); o == nil || o.Program != "supper" {
		t.Fatalf("supper's daemon came back: %+v", o)
	}

	// Only a second home's daemon runs: Choose never picks it, so waiting
	// for it would refuse this command every time.
	if err := daemonrecord.Write(t.Context(), records, daemonrecord.Record{Program: "supper", Home: filepath.Join(user, "second"),
		Socket: sock, PID: os.Getpid(), Modules: wiring.ComputeModules}); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(records, "supper.json")); err != nil {
		t.Fatal(err)
	}
	if rs, err := daemonrecord.Live(t.Context(), func(daemonrecord.Record) bool { return true }); err != nil || len(rs) != 1 || !rs[0].Second {
		t.Fatalf("live %+v %v, want the second home's alone", rs, err)
	}
	attach.StartWait = 200 * time.Millisecond
	if o := programApp(Program{}, nil, io.Discard, io.Discard).otherStarting(context.Background()); o != nil {
		t.Fatalf("a second home's daemon: %+v", o)
	}
	if _, err := os.Stat(filepath.Join(user, HomeDir)); !os.IsNotExist(err) {
		t.Fatalf("made potluck's home: %v", err)
	}
}

// An upgrade leaves the driver binaries alone where a daemon of another
// program (running or down, whichever daemon the run uses) runs its drivers
// from: it pins them by checksum. Elsewhere it places them; with records it
// cannot read, nowhere.
func TestUpgradeLeavesOtherProgramsDrivers(t *testing.T) {
	supper := daemonrecord.Record{Program: "supper", Exe: "/opt/supper/bin/supper", Home: "/h/supper"}
	zm := daemonrecord.Record{Program: "zm", Exe: "/opt/zm/bin/zm", Home: "/h/zm"}
	names := []string{"potluck", "potluck-driver-tart", "potluck-driver-local"}
	for _, tc := range []struct {
		name     string
		dir      string
		keep     driverHolds
		held     int
		programs string
	}{
		{"beside the daemon's program", "/opt/supper/bin", driverHolds{others: []daemonrecord.Record{supper}}, 2, "supper"},
		{"its home's drivers", "/h/supper/drivers", driverHolds{others: []daemonrecord.Record{supper}}, 2, "supper"},
		{"beside the second of two programs", "/opt/zm/bin", driverHolds{others: []daemonrecord.Record{supper, zm}}, 2, "zm"},
		{"somewhere else", "/usr/local/bin", driverHolds{others: []daemonrecord.Record{supper, zm}}, 0, ""},
		{"no other daemon", "/opt/supper/bin", driverHolds{}, 0, ""},
		{"records unread", "/usr/local/bin", driverHolds{unread: errors.New("records open to others")}, 2, ""},
	} {
		place, held := tc.keep.split(names, tc.dir)
		if len(held.names) != tc.held || len(place) != len(names)-tc.held || strings.Join(held.programs, ",") != tc.programs || (held.unread != nil) != (tc.keep.unread != nil) {
			t.Errorf("%s: place %v held %+v", tc.name, place, held)
		}
	}

	// A files-only upgrade while two programs' daemons are down, potluck's
	// binary beside the one that did not start last: that one's drivers stay.
	stage, dir := t.TempDir(), t.TempDir()
	for _, n := range names {
		for _, d := range []string{stage, dir} {
			if err := os.WriteFile(filepath.Join(d, n), []byte(d), 0o755); err != nil {
				t.Fatal(err)
			}
		}
	}
	beside := daemonrecord.Record{Program: "supper", Exe: filepath.Join(dir, "supper"), Home: "/h/supper"}
	var o bytes.Buffer
	a := programApp(Program{}, nil, &o, io.Discard)
	if err := a.upgradeFilesOnly(t.Context(), dir, stage, upgrade.Staged{Names: names}, driverHolds{others: []daemonrecord.Record{zm, beside}}, "the reason", false); err != nil {
		t.Fatal(err)
	}
	for _, n := range names {
		b, _ := os.ReadFile(filepath.Join(dir, n))
		if placed := string(b) == stage; placed != (n == "potluck") {
			t.Errorf("%s placed %v", n, placed)
		}
	}
	if !strings.Contains(o.String(), "the daemon of supper runs its drivers from there") {
		t.Errorf("said %q", o.String())
	}
}

// The bead's two counterexamples (zm-ny2hw). While the machine's daemon is
// another program's and down (a restart's window: its record kept, marked
// stopped), a command that needs a daemon (join), potluck daemon and the
// menu's Start Potluck (daemon --detach) start none of potluck's, make no
// home, and say which program to start; status and the menu say it too.
// With an own home that holds something, or once that program is removed,
// potluck starts its own as before. A standalone person's fresh home, with
// only potluck's own record, starts at once: no added wait.
func TestDownDaemonKeepsTheMachine(t *testing.T) {
	user, err := os.MkdirTemp("", "pd")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(user) })
	user, _ = filepath.EvalSymlinks(user)
	t.Setenv("HOME", user)
	t.Setenv(EnvNoAutostart, "")
	t.Setenv(EnvBoxCredential, "")
	records := filepath.Join(user, ".local", "state", "potluck", "daemons")
	t.Setenv(daemonrecord.EnvDir, records)
	oldWait := attach.StartWait
	t.Cleanup(func() { attach.StartWait = oldWait })
	attach.StartWait = 200 * time.Millisecond
	spawned := 0
	oldSpawn := spawnDetached
	t.Cleanup(func() { spawnDetached = oldSpawn })
	spawnDetached = func(context.Context, swap.Detach) (*swap.Detached, error) {
		spawned++
		return nil, errors.New("not started in a test")
	}

	// supper, installed, its daemon in a restart's window.
	supperHome, supperExe := filepath.Join(user, ".supper"), filepath.Join(user, "bin", "supper")
	for _, d := range []string{supperHome, filepath.Dir(supperExe)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(supperExe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	supper := daemonrecord.Record{Program: "supper", Exe: supperExe, Home: supperHome, Socket: filepath.Join(supperHome, "supper.sock"),
		PID: os.Getpid(), Modules: wiring.ComputeModules}
	if err := daemonrecord.Write(context.Background(), records, supper); err != nil {
		t.Fatal(err)
	}
	if err := daemonrecord.MarkStopped(records, supper, time.Now()); err != nil {
		t.Fatal(err)
	}

	own := filepath.Join(user, HomeDir)
	refusals := func(t *testing.T) {
		t.Helper()
		for _, args := range [][]string{{"join", "acme"}, {"daemon"}, {"daemon", "--detach"}, {"--json", "daemon", "--detach"}} {
			_, e, code := runAs(t, "", args...)
			if code == 0 || !strings.Contains(e, "supper's") || !strings.Contains(e, "start supper") {
				t.Errorf("potluck %s while supper's daemon is down: exit %d\n%s", strings.Join(args, " "), code, e)
			}
		}
		if _, e, code := runAs(t, "", "status"); code != 3 || !strings.Contains(e, "this machine's Potluck daemon is supper's") || !strings.Contains(e, "start supper") {
			t.Errorf("status while supper's daemon is down: exit %d\n%s", code, e)
		}
		var hs menubar.Status
		if err := json.Unmarshal([]byte(okAs(t, "", "--json", "host", "status")), &hs); err != nil || !strings.Contains(hs.Menu.Note, "start supper") {
			t.Errorf("host status while supper's daemon is down: %+v %v", hs.Menu, err)
		}
		for _, c := range hs.Setup.Checks {
			if c.ID == "daemon" && (c.Do != nil || !strings.Contains(c.Detail, "supper's")) {
				t.Errorf("the menu's daemon check offers %+v: %q", c.Do, c.Detail)
			}
		}
		// daemon stop has nothing to stop, and says whose daemon is down.
		if o, e, code := runAs(t, "", "daemon", "stop"); code != 0 || !strings.Contains(o+e, "nothing to stop: this machine's Potluck daemon is supper's (home ~/.supper), and it is not running") {
			t.Errorf("daemon stop while supper's daemon is down: exit %d\n%s%s", code, o, e)
		}
		if spawned != 0 {
			t.Fatalf("started %d daemon(s) of potluck's beside supper's", spawned)
		}
	}

	// No home of potluck's: none is made.
	refusals(t)
	if _, err := os.Stat(own); !os.IsNotExist(err) {
		t.Fatalf("made potluck's home while supper's daemon was down: %v", err)
	}
	// An own home that holds nothing (what an earlier stray start left).
	if err := os.MkdirAll(filepath.Join(own, "projects"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := config.ClaimHome(own, config.Program); err != nil {
		t.Fatal(err)
	}
	refusals(t)
	if attach.Holds(own) {
		t.Fatal("the empty own home holds something after the refusals")
	}

	// A daemon of potluck's still runs on that home (a stray an older
	// potluck started): status names it and how to stop it, and says how to
	// use potluck on its own instead.
	strayLn, err := net.Listen("unix", filepath.Join(own, SocketName))
	if err != nil {
		t.Fatal(err)
	}
	straySrv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.SetHeader(w.Header(), api.HeaderProtocol, api.WireProtocol)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "pid": os.Getpid()})
	})}
	go func() { _ = straySrv.Serve(strayLn) }()
	strayRec := daemonrecord.Record{Program: config.Program, Exe: supperExe, Home: own, Socket: filepath.Join(own, SocketName), PID: os.Getpid(), Modules: wiring.ComputeModules}
	if err := daemonrecord.Write(context.Background(), records, strayRec); err != nil {
		t.Fatal(err)
	}
	_, e, code := runAs(t, "", "status")
	for _, w := range []string{"start supper", "a potluck daemon runs on ~/.potluck (pid", "stop it: potluck daemon stop", "set POTLUCK_HOME=~/.potluck"} {
		if code != 3 || !strings.Contains(e, w) {
			t.Errorf("status with a stray beside supper's down daemon lacks %q: exit %d\n%s", w, code, e)
		}
	}
	straySrv.Close()
	if err := daemonrecord.MarkStopped(records, strayRec, time.Now()); err != nil {
		t.Fatal(err)
	}
	if _, e, _ := runAs(t, "", "daemon"); !strings.Contains(e, "to use potluck on its own, set POTLUCK_HOME=~/.potluck") {
		t.Errorf("daemon's refusal does not say how to use potluck on its own:\n%s", e)
	}

	// supper's daemon comes back while a command waits: the command uses it.
	attach.StartWait = 10 * time.Second
	ln, err := net.Listen("unix", supper.Socket)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.SetHeader(w.Header(), api.HeaderProtocol, api.WireProtocol)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "pid": os.Getpid()})
	})}
	t.Cleanup(func() { srv.Close() })
	go func() {
		time.Sleep(300 * time.Millisecond)
		back := supper
		back.Started = time.Now()
		_ = daemonrecord.Write(context.Background(), records, back)
		_ = srv.Serve(ln)
	}()
	a := programApp(Program{}, nil, io.Discard, io.Discard)
	h, err := a.home()
	if err != nil || h.Down == nil || h.Down.Program != "supper" || h.Cfg.SocketPath() != supper.Socket {
		t.Fatalf("home while supper's daemon is down: %+v %v", h, err)
	}
	// Its drivers are supper's while it is down: an upgrade holds them.
	if dirs := a.driverDirs(h.Cfg); len(dirs) == 0 || dirs[0] != filepath.Dir(supperExe) {
		t.Fatalf("driver dirs while supper's daemon is down: %v", dirs)
	}
	if err := a.waitDown(h)(context.Background()); err != nil {
		t.Fatalf("supper's daemon came back: %v", err)
	}
	if _, err := client.NewUnix(h.Cfg.SocketPath()).Health(context.Background()); err != nil {
		t.Fatalf("supper's socket after it came back: %v", err)
	}
	srv.Close()
	if err := daemonrecord.MarkStopped(records, supper, time.Now()); err != nil {
		t.Fatal(err)
	}
	attach.StartWait = 200 * time.Millisecond

	// Holding a pool, the home is potluck's own: its daemon starts, as today.
	if err := os.MkdirAll(filepath.Join(own, "projects", "01JPOOL"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, _, code := runAs(t, "", "daemon", "--detach"); code == 0 || spawned != 1 {
		t.Fatalf("daemon --detach on an own home that holds a pool: exit %d, %d started", code, spawned)
	}
	if err := os.RemoveAll(own); err != nil {
		t.Fatal(err)
	}

	// supper removed (its binary gone): its record no longer keeps the
	// machine, and potluck starts its own.
	if err := os.Remove(supperExe); err != nil {
		t.Fatal(err)
	}
	if _, e, code := runAs(t, "", "daemon", "--detach"); spawned != 2 || strings.Contains(e, "supper") {
		t.Fatalf("daemon --detach with supper removed: exit %d, %d started\n%s", code, spawned, e)
	}

	// A standalone person: a fresh, empty home of potluck's own, and only
	// potluck's own stopped record. The start waits for nothing.
	if err := os.RemoveAll(records); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(own); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(own, 0o700); err != nil {
		t.Fatal(err)
	}
	mine := daemonrecord.Record{Program: config.Program, Exe: supperExe, Home: own, Socket: filepath.Join(own, SocketName), PID: os.Getpid(), Modules: wiring.ComputeModules}
	if err := daemonrecord.Write(context.Background(), records, mine); err != nil {
		t.Fatal(err)
	}
	if err := daemonrecord.MarkStopped(records, mine, time.Now()); err != nil {
		t.Fatal(err)
	}
	attach.StartWait = time.Minute
	began := time.Now()
	if _, e, _ := runAs(t, "", "daemon", "--detach"); spawned != 3 || time.Since(began) > 20*time.Second {
		t.Fatalf("a standalone fresh home: %d started after %s\n%s", spawned, time.Since(began), e)
	}
}
