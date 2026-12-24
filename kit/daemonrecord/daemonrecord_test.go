package daemonrecord_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/daemonrecord"
)

// answer serves GET /v0/health on a Unix socket, saying it is process pid,
// until the test ends or stop is called.
func answer(t *testing.T, pid int) (sock string, stop func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "dr") // short: the socket path has a limit
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock = filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v0/health" {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		api.SetHeader(w.Header(), api.HeaderProtocol, api.WireProtocol)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "pid": pid})
	})}
	go func() { _ = srv.Serve(ln) }()
	stop = func() { _ = srv.Close() }
	t.Cleanup(stop)
	return sock, stop
}

// answerProtocol serves health on a Unix socket under another protocol
// major: a daemon that is up but that this build cannot talk to.
func answerProtocol(t *testing.T, protocol string) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "dr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.SetHeader(w.Header(), api.HeaderProtocol, protocol)
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "pid": os.Getpid()})
	})}
	go func() { _ = srv.Serve(ln) }()
	t.Cleanup(func() { _ = srv.Close() })
	return sock
}

// deadPID is the pid of a process that has exited.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command("true")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

func record(program, home, sock string, pid int) daemonrecord.Record {
	return daemonrecord.Record{Program: program, Exe: "/bin/" + program, Home: home, Socket: sock, PID: pid,
		Protocol: "potluck/1", Version: "v0", Modules: []string{"core", "runtarget"}, Started: time.Now().UTC().Truncate(time.Second)}
}

// A record is written whole, private, one file per program; read back as
// written; marked stopped only by the daemon it names, and kept.
func TestWriteReadMarkStopped(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "daemons")
	ctx := context.Background()
	r := record("supper", "/h/supper", "/h/supper/supper.sock", os.Getpid())
	if err := daemonrecord.Write(ctx, dir, r); err != nil {
		t.Fatalf("write: %v", err)
	}
	if fi, err := os.Stat(dir); err != nil || fi.Mode().Perm() != 0o700 {
		t.Fatalf("dir: %v %v", fi.Mode(), err)
	}
	if fi, err := os.Stat(filepath.Join(dir, "supper.json")); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("file: %v %v", fi.Mode(), err)
	}
	if err := os.WriteFile(filepath.Join(dir, "notes.txt"), []byte("x"), 0o600); err != nil {
		t.Fatal(err) // not a .json file: not a record
	}
	got, err := daemonrecord.Read(dir)
	if err != nil || len(got) != 1 || got[0].Program != "supper" || got[0].Home != r.Home || !got[0].Started.Equal(r.Started) || !got[0].Serves("runtarget") || got[0].Serves("runtarget", "usage") {
		t.Fatalf("read: %+v %v", got, err)
	}
	other := r
	other.PID++
	if err := daemonrecord.MarkStopped(dir, other, time.Now()); err != nil {
		t.Fatal(err)
	}
	if got, _ := daemonrecord.Read(dir); len(got) != 1 || !got[0].Stopped.IsZero() {
		t.Fatalf("marked another process's record stopped: %+v", got)
	}
	at := time.Date(2026, 12, 22, 9, 0, 0, 0, time.UTC)
	if err := daemonrecord.MarkStopped(dir, r, at); err != nil {
		t.Fatal(err)
	}
	if got, _ := daemonrecord.Read(dir); len(got) != 1 || !got[0].Stopped.Equal(at) || got[0].PID != r.PID || got[0].Home != r.Home {
		t.Fatalf("its own record, stopped: %+v", got)
	}
	if err := daemonrecord.Write(ctx, dir, record("../x", "/h", "/h/s", 1)); err == nil {
		t.Fatal("a program name that is a path wrote a record")
	}
}

// Live is the records whose process is alive and whose socket answers as
// that process; a dead record never is.
func TestLive(t *testing.T) {
	dir := t.TempDir()
	t.Setenv(daemonrecord.EnvDir, dir)
	ctx := context.Background()
	me := os.Getpid()
	up, _ := answer(t, me)
	wrongPID, _ := answer(t, me+1)
	silent := filepath.Join(t.TempDir(), "none.sock")
	otherProtocol := answerProtocol(t, "zm/v9")
	for _, r := range []daemonrecord.Record{
		record("up", "/h/up", up, me),
		record("dead", "/h/dead", up, deadPID(t)),      // the process is gone
		record("silent", "/h/silent", silent, me),      // nothing answers
		record("reused", "/h/reused", wrongPID, me),    // another process answers
		record("newer", "/h/newer", otherProtocol, me), // up, but speaks another protocol major
		record("unanswered", "/h/unanswered", up, 0),   // no pid
	} {
		if err := daemonrecord.Write(ctx, dir, r); err != nil {
			t.Fatal(err)
		}
	}
	live, err := daemonrecord.Live(ctx, nil)
	if err != nil || len(live) != 2 || live[0].Program != "newer" || live[1].Program != "up" {
		t.Fatalf("live: %+v %v", live, err)
	}
}

// Each home of a program has its own record: a second home's daemon, while
// the first one's runs or is down with its program still there, writes one
// of its own beside it and leaves the first's as it is; both are probed.
// Each is marked stopped and forgotten alone. Once the first home is gone,
// the next daemon there takes the program's first file.
func TestASecondHomeKeepsItsOwnRecord(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "daemons")
	t.Setenv(daemonrecord.EnvDir, dir)
	ctx := context.Background()
	inst := t.TempDir()
	exe := filepath.Join(inst, "supper")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	one, two := filepath.Join(inst, "one"), filepath.Join(inst, "two")
	for _, h := range []string{one, two} {
		if err := os.Mkdir(h, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	homes := func(rs []daemonrecord.Record) (out []string) {
		for _, r := range rs {
			out = append(out, filepath.Base(r.Home))
		}
		return out
	}
	probe := func(wantLive, wantDown string) {
		t.Helper()
		live, down, err := daemonrecord.Probe(ctx, nil)
		if err != nil || strings.Join(homes(live), ",") != wantLive || strings.Join(homes(down), ",") != wantDown {
			t.Fatalf("live %v, down %v (%v); want live %q, down %q", homes(live), homes(down), err, wantLive, wantDown)
		}
	}

	sock, stop := answer(t, os.Getpid())
	first := record("supper", one, sock, os.Getpid())
	first.Exe = exe
	if err := daemonrecord.Write(ctx, dir, first); err != nil {
		t.Fatal(err)
	}
	stop()
	if err := daemonrecord.MarkStopped(dir, first, time.Now()); err != nil {
		t.Fatal(err)
	}
	probe("", "one")

	// A second home's daemon while the first is down: its own record.
	sock2, stop2 := answer(t, os.Getpid())
	second := record("supper", two, sock2, os.Getpid())
	second.Exe = exe
	if err := daemonrecord.Write(ctx, dir, second); err != nil {
		t.Fatal(err)
	}
	// It runs, so the program's first file is its: a reader of that file alone
	// (an older Potluck, the menu app) finds the daemon that runs.
	first1 := func(home string) {
		t.Helper()
		all, err := daemonrecord.Read(dir)
		if err != nil {
			t.Fatal(err)
		}
		for _, r := range all {
			if r.Second == (r.Home == home) {
				t.Fatalf("record of %s: second %v; the first file is %s's", r.Home, r.Second, home)
			}
		}
		if b, err := os.ReadFile(filepath.Join(dir, "supper.json")); err != nil || !strings.Contains(string(b), strconv.Quote(home)) {
			t.Fatalf("supper.json is not %s's: %s %v", home, b, err)
		}
	}
	first1(two)
	probe("two", "one")
	// The first home's daemon starts beside it: the one that runs keeps the file.
	if err := daemonrecord.Write(ctx, dir, first); err != nil {
		t.Fatal(err)
	}
	first1(two)
	if err := daemonrecord.MarkStopped(dir, first, time.Now()); err != nil {
		t.Fatal(err)
	}
	stop2()
	if err := daemonrecord.MarkStopped(dir, second, time.Now()); err != nil {
		t.Fatal(err)
	}
	probe("", "two,one")
	if err := daemonrecord.Forget(ctx, dir, "supper", two); err != nil {
		t.Fatal(err)
	}
	probe("", "one")

	// The first home's daemon again: the program's first file, its other gone.
	again := first
	again.Started = again.Started.Add(time.Second)
	if err := daemonrecord.Write(ctx, dir, again); err != nil {
		t.Fatal(err)
	}
	if all, err := daemonrecord.Read(dir); err != nil || len(all) != 1 || all[0].Home != one {
		t.Fatalf("records: %+v %v", all, err)
	}

	// The second home's again, then the first home removed: the next
	// daemon on the second takes the program's first file, and the one it
	// had goes.
	if err := daemonrecord.Write(ctx, dir, second); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(one); err != nil {
		t.Fatal(err)
	}
	if err := daemonrecord.Write(ctx, dir, second); err != nil {
		t.Fatal(err)
	}
	ents, _ := os.ReadDir(dir)
	if all, err := daemonrecord.Read(dir); err != nil || len(all) != 1 || all[0].Home != two || len(ents) != 1 || ents[0].Name() != "supper.json" {
		t.Fatalf("records after the first home went: %+v %v (%d files)", all, err, len(ents))
	}
}

// A program installed by a manager that keeps each version in its own
// directory (Homebrew's Cellar) is still on this machine once an upgrade
// removed the directory its record's binary was in: the path it was started
// by leads to the new one.
func TestInstalledThroughTheInvokedPath(t *testing.T) {
	inst := t.TempDir()
	home, link := filepath.Join(inst, "home"), filepath.Join(inst, "bin", "supper")
	v1, v2 := filepath.Join(inst, "Cellar", "1", "supper"), filepath.Join(inst, "Cellar", "2", "supper")
	for _, d := range []string{home, filepath.Dir(link), filepath.Dir(v1), filepath.Dir(v2)} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	for _, p := range []string{v1, v2} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(v1, link); err != nil {
		t.Fatal(err)
	}
	r := daemonrecord.Record{Program: "supper", Exe: v1, Invoked: link, Home: home, Socket: filepath.Join(home, "s")}
	if !daemonrecord.Installed(r) || r.Binary() != v1 {
		t.Fatalf("installed %v, binary %q", daemonrecord.Installed(r), r.Binary())
	}
	// The upgrade: the link leads to version 2, version 1 is gone.
	if err := os.Remove(link); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(v2, link); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(v1)); err != nil {
		t.Fatal(err)
	}
	if !daemonrecord.Installed(r) || r.Binary() != link {
		t.Fatalf("after the upgrade: installed %v, binary %q", daemonrecord.Installed(r), r.Binary())
	}
	r.Invoked = ""
	if daemonrecord.Installed(r) {
		t.Fatal("a record with its binary gone and no other path counts as installed")
	}
	if exe, _, err := daemonrecord.Executable(); err != nil || !filepath.IsAbs(exe) {
		t.Fatalf("Executable: %q %v", exe, err)
	}
}

// In a test binary only POTLUCK_DAEMONS_DIR names the directory: with it
// unset, records are off, whatever HOME is.
func TestDirInTests(t *testing.T) {
	t.Setenv(daemonrecord.EnvDir, "")
	if d := daemonrecord.Dir(); d != "" {
		t.Fatalf("Dir() = %q in a test binary with %s unset", d, daemonrecord.EnvDir)
	}
	if err := daemonrecord.Write(context.Background(), daemonrecord.Dir(), record("supper", "/h", "/h/s", 1)); err != nil {
		t.Fatalf("write with records off: %v", err)
	}
	if live, err := daemonrecord.Live(context.Background(), nil); len(live) != 0 || err != nil {
		t.Fatalf("live with records off: %v %v", live, err)
	}
	t.Setenv(daemonrecord.EnvDir, "rel")
	if d := daemonrecord.Dir(); !filepath.IsAbs(d) {
		t.Fatalf("Dir() = %q", d)
	}
}

// Only this user may write a record: a directory open to others is refused
// (and Write makes this user's own private), and so is a file in it that is
// open to others, a symlink, no record, or a record in another's file, each
// naming the file and what to do; a record of another user's process counts
// for nothing.
func TestRecordsAreThisUsersAlone(t *testing.T) {
	ctx := context.Background()
	me := os.Getpid()
	sock, _ := answer(t, me)
	dir := filepath.Join(t.TempDir(), "daemons")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := daemonrecord.Read(dir); err == nil || !strings.Contains(err.Error(), "chmod 700 "+dir) || !strings.Contains(err.Error(), daemonrecord.EnvDir) {
		t.Fatalf("read a records directory open to other users: %v", err)
	}
	if err := daemonrecord.Write(ctx, dir, record("supper", "/h/supper", sock, me)); err != nil {
		t.Fatalf("write into this user's own directory: %v", err)
	}
	if fi, _ := os.Stat(dir); fi.Mode().Perm() != 0o700 {
		t.Fatalf("Write left the directory %v", fi.Mode().Perm())
	}
	b, _ := os.ReadFile(filepath.Join(dir, "supper.json"))
	outside := filepath.Join(t.TempDir(), "linked.json")
	if err := os.WriteFile(outside, []byte(strings.Replace(string(b), `"supper"`, `"linked"`, 1)), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, file string
		put        func(p string) error
		want       string
	}{
		{"open to others", "open.json", func(p string) error {
			return os.WriteFile(p, []byte(`{"program":"open","home":"/h","socket":"`+sock+`","pid":`+strconv.Itoa(me)+`}`), 0o644)
		}, "chmod 600"},
		{"a symlink", "linked.json", func(p string) error { return os.Symlink(outside, p) }, "symbolic link"},
		{"no record", "junk.json", func(p string) error { return os.WriteFile(p, []byte("{"), 0o600) }, "is not a record"},
		{"incomplete", "bare.json", func(p string) error { return os.WriteFile(p, []byte(`{"program":"bare"}`), 0o600) }, "incomplete"},
		{"in another's file", "other.json", func(p string) error { return os.WriteFile(p, b, 0o600) }, "kept in another file"},
	} {
		p := filepath.Join(dir, tc.file)
		if err := tc.put(p); err != nil {
			t.Fatal(err)
		}
		got, err := daemonrecord.Read(dir)
		if err == nil || !strings.Contains(err.Error(), p) || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v", tc.name, err)
		}
		if len(got) != 1 || got[0].Program != "supper" {
			t.Errorf("%s: the good record beside it: %+v", tc.name, got)
		}
		if err := os.Remove(p); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := daemonrecord.Read(dir); err != nil || len(got) != 1 || got[0].Program != "supper" {
		t.Fatalf("records: %+v %v", got, err)
	}
	// A symlinked directory is refused.
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := daemonrecord.Write(ctx, link, record("supper", "/h/supper", sock, me)); err == nil {
		t.Fatal("wrote through a symlinked directory")
	}
	if _, err := daemonrecord.Read(link); err == nil || !strings.Contains(err.Error(), daemonrecord.EnvDir) {
		t.Fatalf("read through a symlinked directory: %v", err)
	}
	// Another user's process (pid 1), whatever its socket answers.
	t.Setenv(daemonrecord.EnvDir, dir)
	root, _ := answer(t, 1)
	if err := daemonrecord.Write(ctx, dir, record("init", "/h/init", root, 1)); err != nil {
		t.Fatal(err)
	}
	if live, _ := daemonrecord.Live(ctx, func(r daemonrecord.Record) bool { return r.Program == "init" }); len(live) != 0 {
		t.Fatalf("another user's process counted as live: %+v", live)
	}
}

// A daemon's record outlives it: a daemon that stopped (marked) or crashed
// (its process gone) is down while its program is still on this machine,
// and in neither list once its binary or its home is gone. A record marked
// stopped is not live even when its pid is a live process that answers as
// it (a pid reused). Forget takes a down record of a home, never a live one.
func TestProbeLiveAndDown(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "daemons")
	t.Setenv(daemonrecord.EnvDir, dir)
	ctx := context.Background()
	inst := t.TempDir()
	exe, home := filepath.Join(inst, "supper"), filepath.Join(inst, "home")
	if err := os.WriteFile(exe, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	sock, _ := answer(t, os.Getpid())
	r := record("supper", home, sock, os.Getpid())
	r.Exe = exe
	if err := daemonrecord.Write(ctx, dir, r); err != nil {
		t.Fatal(err)
	}
	crashed := record("crashed", home, sock, deadPID(t))
	crashed.Exe = exe
	if err := daemonrecord.Write(ctx, dir, crashed); err != nil {
		t.Fatal(err)
	}
	gone := record("gone", home, sock, deadPID(t)) // its binary, /bin/gone, is not there
	if err := daemonrecord.Write(ctx, dir, gone); err != nil {
		t.Fatal(err)
	}
	programs := func(rs []daemonrecord.Record) (out []string) {
		for _, r := range rs {
			out = append(out, r.Program)
		}
		return out
	}
	probe := func(want, wantDown string) {
		t.Helper()
		live, down, err := daemonrecord.Probe(ctx, nil)
		if err != nil || strings.Join(programs(live), ",") != want || strings.Join(programs(down), ",") != wantDown {
			t.Fatalf("live %v, down %v (%v); want live %q, down %q", programs(live), programs(down), err, want, wantDown)
		}
	}
	probe("supper", "crashed")
	if err := daemonrecord.Forget(ctx, dir, "supper", home); err != nil {
		t.Fatal(err)
	}
	probe("supper", "crashed") // a live daemon's record is never forgotten
	if err := daemonrecord.MarkStopped(dir, r, time.Now()); err != nil {
		t.Fatal(err)
	}
	probe("", "crashed,supper") // stopped, though its pid lives and its socket answers as it
	if err := os.Chmod(exe, 0o644); err != nil {
		t.Fatal(err)
	}
	probe("", "") // a binary that cannot run is no program to start
	if err := os.Chmod(exe, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(home); err != nil {
		t.Fatal(err)
	}
	probe("", "")
	if err := os.Mkdir(home, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := daemonrecord.Forget(ctx, dir, "supper", filepath.Join(inst, "elsewhere")); err != nil {
		t.Fatal(err)
	}
	probe("", "crashed,supper") // another home's: kept
	if err := daemonrecord.Forget(ctx, dir, "supper", home); err != nil {
		t.Fatal(err)
	}
	probe("", "crashed")
	if all, _ := daemonrecord.Read(dir); len(all) != 2 {
		t.Fatalf("records after Forget: %+v", all)
	}
}
