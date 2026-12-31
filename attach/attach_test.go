package attach

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/daemonrecord"
	"github.com/sengirunners/potluck/wiring"
)

// The one rule for which daemon potluck's commands use (Choose).
func TestChooseDaemon(t *testing.T) {
	prev := config.Wired()
	t.Cleanup(func() { config.Use(prev) })
	config.Use(config.Names{HomeEnvs: []string{"POTLUCK_HOME"}, HomeDirs: []string{".potluck"}, Sockets: []string{"potluck.sock"}})
	compute := append([]string{"core", "teamlink"}, wiring.ComputeModules...)
	supper := daemonrecord.Record{Program: "supper", Home: "/u/.supper", Socket: "/u/.supper/supper.sock", Modules: compute}
	other := daemonrecord.Record{Program: "other", Home: "/u/.other", Socket: "/u/.other/o.sock", Modules: compute}
	t0 := time.Date(2026, 12, 23, 9, 0, 0, 0, time.UTC)
	supper.Started, other.Started = t0, t0.Add(time.Hour)
	supperLater := supper
	supperLater.Started = t0.Add(2 * time.Hour)
	scratch := supperLater // a second home of supper's
	scratch.Home, scratch.Socket, scratch.Second = "/u/scratch", "/u/scratch/supper.sock", true
	kitOnly := daemonrecord.Record{Program: "kitonly", Home: "/u/.kit", Socket: "/u/.kit/k.sock", Modules: []string{"core", "teamlink"}}
	// A program's daemon from before the pool view serves the rest of compute.
	older := daemonrecord.Record{Program: "older", Home: "/u/.older", Socket: "/u/.older/o.sock", Modules: []string{"core", "teamlink", "grants", "runners", "runtarget", "usage"}}
	own := daemonrecord.Record{Program: "potluck", Home: "/tmp/pl", Socket: "/tmp/pl/potluck.sock", Modules: compute}
	for _, tc := range []struct {
		name   string
		facts  Facts
		live   []daemonrecord.Record
		down   []daemonrecord.Record // daemons down, their programs still here
		liveEr error
		want   string // the program attached to; "" potluck's own
		isDown bool   // want's daemon is down
		err    string
		noRead bool   // the records are never read
		home   string // want's home, when it matters which
	}{
		{name: "box credential", facts: Facts{BoxCredential: true, HomeEnv: "/u/.supper"}, live: []daemonrecord.Record{supper}, noRead: true},
		{name: "own home holds something", facts: Facts{OwnHome: true, OwnHolds: true}, live: []daemonrecord.Record{supper}, noRead: true},
		{name: "own home holds nothing: the one other compute daemon", facts: Facts{OwnHome: true}, live: []daemonrecord.Record{supper, kitOnly, own}, want: "supper"},
		{name: "own home holds nothing, none other", facts: Facts{OwnHome: true}, live: []daemonrecord.Record{kitOnly, own}},
		{name: "own home holds nothing, two others: its own, no refusal", facts: Facts{OwnHome: true}, live: []daemonrecord.Record{supper, other}},
		{name: "own home holds nothing, records unreadable: its own, no error", facts: Facts{OwnHome: true}, liveEr: errors.New("permission denied")},
		{name: "POTLUCK_HOME: a new home", facts: Facts{HomeEnv: "/u/new"}, live: []daemonrecord.Record{supper}},
		{name: "POTLUCK_HOME: another program's running home", facts: Facts{HomeEnv: "/u/.supper"}, live: []daemonrecord.Record{other, supper}, want: "supper"},
		{name: "POTLUCK_HOME: a home whose daemon serves no compute", facts: Facts{HomeEnv: "/u/.kit"}, live: []daemonrecord.Record{kitOnly}},
		{name: "one other compute daemon", live: []daemonrecord.Record{supper, kitOnly, own}, want: "supper"},
		{name: "one other compute daemon, from before the pool view", live: []daemonrecord.Record{older, kitOnly, own}, want: "older"},
		{name: "none", live: []daemonrecord.Record{kitOnly, own}},
		{name: "no records", live: nil},
		{name: "two others", live: []daemonrecord.Record{supper, other}, err: "more than one Potluck daemon (supper's at /u/.supper, other's at /u/.other)"},
		{name: "records unreadable", liveEr: errors.New("permission denied"), err: "permission denied"},
		{name: "a bad file beside the running daemon's record", live: []daemonrecord.Record{supper}, liveEr: errors.New("permission denied"), want: "supper"},
		{name: "a bad file beside it, own home holds nothing", facts: Facts{OwnHome: true}, live: []daemonrecord.Record{supper}, liveEr: errors.New("permission denied"), want: "supper"},
		{name: "a bad file beside the record of the one that is down", down: []daemonrecord.Record{supper}, liveEr: errors.New("permission denied"), want: "supper", isDown: true},
		// A second home of a program is never the machine's daemon by itself.
		{name: "a second home's daemon runs too", live: []daemonrecord.Record{supper, scratch}, want: "supper", home: supper.Home},
		{name: "a second home's daemon runs while the program's restarts", live: []daemonrecord.Record{scratch}, down: []daemonrecord.Record{supper}, want: "supper", isDown: true, home: supper.Home},
		{name: "a second home's started last, both down", down: []daemonrecord.Record{supper, scratch}, want: "supper", isDown: true, home: supper.Home},
		{name: "POTLUCK_HOME: the second home", facts: Facts{HomeEnv: scratch.Home}, live: []daemonrecord.Record{supper, scratch}, want: "supper", home: scratch.Home},
		{name: "records unreadable, POTLUCK_HOME set", facts: Facts{HomeEnv: "/u/.supper"}, liveEr: errors.New("permission denied")},
		// The machine's daemon is another program's and is down (restarting,
		// stopped, crashed): potluck's commands wait for it or say to start
		// it, and never start potluck's own on a home that holds nothing.
		{name: "no home, the other compute daemon down", down: []daemonrecord.Record{supper, kitOnly, own}, want: "supper", isDown: true},
		{name: "own home holds nothing, the other compute daemon down", facts: Facts{OwnHome: true}, down: []daemonrecord.Record{supper}, want: "supper", isDown: true},
		{name: "own home holds something, the other daemon down", facts: Facts{OwnHome: true, OwnHolds: true}, down: []daemonrecord.Record{supper}, noRead: true},
		{name: "one other runs, another down: the one that runs", live: []daemonrecord.Record{other}, down: []daemonrecord.Record{supper}, want: "other"},
		{name: "POTLUCK_HOME: another program's home, its daemon down", facts: Facts{HomeEnv: "/u/.supper"}, down: []daemonrecord.Record{supper}},
		{name: "only potluck's own down", down: []daemonrecord.Record{own}},
		// Two or more down: the one that started last, whose program the
		// person ran last; no refusal, and no daemon of potluck's beside.
		{name: "two others down: the one that started last", down: []daemonrecord.Record{supper, other}, want: "other", isDown: true},
		{name: "two others down, the first started last", down: []daemonrecord.Record{supperLater, other}, want: "supper", isDown: true},
		{name: "own home holds nothing, two others down: the one that started last", facts: Facts{OwnHome: true}, down: []daemonrecord.Record{supper, other}, want: "other", isDown: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			read := false
			got, isDown, err := Choose(tc.facts, func(keep func(daemonrecord.Record) bool) (live, down []daemonrecord.Record, err error) {
				read = true
				for _, r := range tc.live {
					if keep(r) {
						live = append(live, r)
					}
				}
				for _, r := range tc.down {
					if keep(r) {
						down = append(down, r)
					}
				}
				return live, down, tc.liveEr
			})
			switch {
			case tc.err != "":
				if err == nil || !strings.Contains(err.Error(), tc.err) || (strings.Contains(tc.err, "more than") && !strings.Contains(err.Error(), "POTLUCK_HOME=")) || got != nil || isDown {
					t.Fatalf("err %v, want %q", err, tc.err)
				}
				if many := (*Many)(nil); strings.Contains(tc.err, "more than") && (!errors.As(err, &many) || len(many.Daemons) != 2) {
					t.Fatalf("err %#v: not the refusal of many", err)
				}
				return
			case err != nil:
				t.Fatal(err)
			}
			name := ""
			if got != nil {
				name = got.Program
				if tc.home != "" && got.Home != tc.home {
					t.Fatalf("attached to the daemon on %s, want %s", got.Home, tc.home)
				}
			}
			if name != tc.want || isDown != tc.isDown || (tc.noRead && read) {
				t.Fatalf("attached to %q (down %v, records read: %v), want %q (down %v)", name, isDown, read, tc.want, tc.isDown)
			}
		})
	}
}

// Holds: what a daemon start, the daemon's own files and the menu bar item's
// note leave says nothing; a bindings file, a pool run or joined, or a host
// run does; what cannot be read counts as held. It creates nothing.
func TestHolds(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root reads a mode-000 directory")
	}
	fresh := func(t *testing.T) string { // what a first daemon start and the menu leave
		h := t.TempDir()
		for _, d := range []string{"projects", "drivers"} {
			if err := os.MkdirAll(filepath.Join(h, d), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		for _, f := range []string{"config.json", "program", "daemon.log", "daemon.lock", "registry.db", "served.json", "menubar-seen.json", "host_keys.json"} {
			if err := os.WriteFile(filepath.Join(h, f), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return h
	}
	for _, tc := range []struct {
		name string
		add  func(t *testing.T, h string)
		want bool
	}{
		{"a first daemon start's files", func(*testing.T, string) {}, false},
		{"bindings file", func(t *testing.T, h string) { write(t, filepath.Join(h, "run_targets.toml")) }, true},
		{"a pool it runs", func(t *testing.T, h string) { mkdir(t, filepath.Join(h, "projects", "01ABC")) }, true},
		{"a pool it joined", func(t *testing.T, h string) { write(t, filepath.Join(h, "remotes", "01ABC.token")) }, true},
		{"an empty remotes directory", func(t *testing.T, h string) { mkdir(t, filepath.Join(h, "remotes")) }, false},
		{"a host run began", func(t *testing.T, h string) { write(t, filepath.Join(h, "host-setup.json")) }, true},
		{"projects unreadable", func(t *testing.T, h string) {
			p := filepath.Join(h, "projects")
			if err := os.Chmod(p, 0); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(p, 0o700) })
		}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := fresh(t)
			tc.add(t, h)
			before := list(t, h)
			if got := Holds(h); got != tc.want {
				t.Fatalf("Holds %v, want %v", got, tc.want)
			}
			if after := list(t, h); !slices.Equal(before, after) {
				t.Fatalf("Holds changed the home: %v, then %v", before, after)
			}
		})
	}
	if Holds(filepath.Join(t.TempDir(), "none")) {
		t.Fatal("a home that is not there holds something")
	}
}

func write(t *testing.T, p string) {
	t.Helper()
	mkdir(t, filepath.Dir(p))
	if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func mkdir(t *testing.T, p string) {
	t.Helper()
	if err := os.MkdirAll(p, 0o700); err != nil {
		t.Fatal(err)
	}
}

// list is every path under h (what is readable), sorted.
func list(t *testing.T, h string) []string {
	t.Helper()
	var out []string
	_ = filepath.WalkDir(h, func(p string, d os.DirEntry, err error) error {
		out = append(out, p)
		return nil
	})
	slices.Sort(out)
	return out
}

// Others is every other program's daemon that serves compute, down ones
// whose program is still here included; a records directory it cannot trust
// is an error, not "none".
func TestOthers(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "daemons")
	t.Setenv(daemonrecord.EnvDir, dir)
	compute := append([]string{"core"}, wiring.ComputeModules...)
	put := func(program string, modules []string, installed bool) {
		t.Helper()
		home := filepath.Join(t.TempDir(), "."+program)
		mkdir(t, home)
		exe := filepath.Join(home, program)
		if installed {
			if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		r := daemonrecord.Record{Program: program, Exe: exe, Home: home, Socket: filepath.Join(home, program+".sock"), PID: os.Getpid(), Modules: modules}
		if err := daemonrecord.Write(t.Context(), dir, r); err != nil {
			t.Fatal(err)
		}
		if err := daemonrecord.MarkStopped(dir, r, time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if rs, err := Others(t.Context()); err != nil || len(rs) != 0 {
		t.Fatalf("no records: %+v %v", rs, err)
	}
	put("supper", compute, true)
	put(config.Program, compute, true)
	put("kitonly", []string{"core"}, true)
	put("gone", compute, false)
	rs, err := Others(t.Context())
	if err != nil || len(rs) != 1 || rs[0].Program != "supper" {
		t.Fatalf("got %+v %v, want supper's alone", rs, err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if rs, err := Others(t.Context()); err == nil {
		t.Fatalf("a records directory others may write: %+v, no error", rs)
	}
}
