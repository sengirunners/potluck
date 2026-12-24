// Package daemonrecord is the machine's record of its Potluck daemons: a
// daemon built on Potluck's kit (potluck's own, or a program that adds
// modules on top of it) writes one record when it listens and marks it
// stopped when it stops, and a client that has no home of its own finds the
// machine's daemon by reading them (Live), or, while that daemon is down
// (restarting, stopped, crashed), whose daemon it is (Probe). kit/server
// writes the records and marks them stopped; potluck uninstall forgets its
// own (Forget); nothing else changes them.
//
// The records live in one per-user directory that is no program's home
// (Dir): one file per home of a program, written whole (0600, in a 0700
// directory) and replaced atomically. The program's first home's is
// <program>.json (what a reader built on an older Potluck reads); a second
// home's, while that one is still there, is <program>@<hash of its home>.json.
package daemonrecord

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sengirunners/potluck/kit/atomicfile"
	"github.com/sengirunners/potluck/kit/client"
)

// EnvDir names the records' directory instead of the default (tests, and a
// person who keeps per-user state elsewhere).
const EnvDir = "POTLUCK_DAEMONS_DIR"

// DefaultDir is the records' directory under the user's home.
const DefaultDir = ".local/state/potluck/daemons"

// Record is one running daemon, as the daemon wrote it when it started
// listening.
type Record struct {
	Program string `json:"program"` // config.Program of the binary that runs it
	Exe     string `json:"exe"`     // that binary, symlinks resolved
	// Invoked is the path the binary was started by when that is another
	// path to it ("" when not): a symlink that stays where an upgrade
	// replaces the versioned directory Exe is in (Homebrew's
	// /opt/homebrew/bin/zm into its Cellar).
	Invoked  string    `json:"invoked,omitempty"`
	Home     string    `json:"home"`     // its home directory
	Socket   string    `json:"socket"`   // the Unix socket it listens on
	PID      int       `json:"pid"`      // its process
	Protocol string    `json:"protocol"` // api.WireProtocol
	Version  string    `json:"version"`  // api.Version of its build
	Modules  []string  `json:"modules"`  // the modules its routes come from (core.Route.Module), sorted
	Started  time.Time `json:"started"`
	// Stopped is when the daemon stopped cleanly (zero while it runs, or
	// when it ended without stopping: a crash). The record stays: it is
	// the machine's fact of whose daemon this is while none runs.
	Stopped time.Time `json:"stopped,omitzero"`
	// Second: Read found r in a second home's file (homePath), so this is
	// not the daemon its program means on this machine.
	Second bool `json:"-"`
}

// Serves reports whether every one of modules has routes on this daemon.
func (r Record) Serves(modules ...string) bool {
	for _, m := range modules {
		if !slices.Contains(r.Modules, m) {
			return false
		}
	}
	return true
}

// programName is what a record's file may be named after.
var programName = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,63}$`)

// Dir is the records' directory: $POTLUCK_DAEMONS_DIR, else DefaultDir in
// the user's home. In a test binary only the variable names one: with it
// unset Dir is "" and records are off (no write, none read), so no test
// touches a real home's records whatever HOME is.
func Dir() string {
	if d := os.Getenv(EnvDir); d != "" {
		if abs, err := filepath.Abs(d); err == nil {
			return abs
		}
		return d
	}
	if testing.Testing() {
		return ""
	}
	h, err := os.UserHomeDir()
	if err != nil || h == "" {
		return ""
	}
	return filepath.Join(h, DefaultDir)
}

// homeSep separates a program's name from its home's hash in the name of a
// second home's record file; no program name holds it.
const homeSep = "@"

// path is the file of program's first home's record in dir.
func path(dir, program string) (string, error) {
	if !programName.MatchString(program) {
		return "", fmt.Errorf("daemonrecord: program name %q cannot name a record", program)
	}
	return filepath.Join(dir, program+".json"), nil
}

// homePath is the file of program's record for a home other than the one
// path's names.
func homePath(dir, program, home string) string {
	sum := sha256.Sum256([]byte(filepath.Clean(home)))
	return filepath.Join(dir, program+homeSep+hex.EncodeToString(sum[:8])+".json")
}

// files are the record files of program in dir that are there: path's first.
func files(dir, program string) ([]string, error) {
	p, err := path(dir, program)
	if err != nil {
		return nil, err
	}
	out := []string{}
	if lexists(p) {
		out = append(out, p)
	}
	ents, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	for _, e := range ents {
		if n := e.Name(); strings.HasPrefix(n, program+homeSep) && strings.HasSuffix(n, ".json") {
			out = append(out, filepath.Join(dir, n))
		}
	}
	return out, nil
}

func lexists(p string) bool { _, err := os.Lstat(p); return err == nil }

// fileOf reports whether name is the file r is kept in: its program's first
// home's, or the one for r's home.
func fileOf(name string, r Record) bool {
	return programName.MatchString(r.Program) && (name == r.Program+".json" || name == filepath.Base(homePath("", r.Program, r.Home)))
}

// Write writes r as its home's record in dir (made 0700 when missing, and
// refused when it is not this user's alone). Each home of a program has its
// own: r takes its program's first file (path), the one the program's daemon
// on this machine is found by, unless another home's daemon that runs has it;
// r then has its own file (homePath). A home whose daemon is down gives the
// first file up and keeps its record in its own, while its program is still
// there (Installed). So the first file never names a stopped home while
// another's daemon starts, and no home's record is lost. It removes the program's
// records of homes that are gone, and r's home's other file (one that moved
// between the two). With dir "" (records off) it writes none.
func Write(ctx context.Context, dir string, r Record) error {
	if dir == "" {
		return nil
	}
	p, err := path(dir, r.Program)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if fi, err := os.Lstat(dir); err == nil && fi.IsDir() && fi.Mode().Perm()&0o077 != 0 {
		_ = os.Chmod(dir, 0o700) // this user's directory made under a looser umask; another's stays refused below
	}
	if err := private(dir, true); err != nil {
		return err
	}
	if old, err := read(p); err == nil && !SameHome(old.Home, r.Home) {
		switch {
		case alive(ctx, old):
			p = homePath(dir, r.Program, r.Home)
		case Installed(old):
			if err := put(homePath(dir, old.Program, old.Home), old); err != nil {
				return err
			}
		}
	}
	if err := put(p, r); err != nil {
		return err
	}
	others, err := files(dir, r.Program)
	if err != nil {
		return nil // written; what is left over is ignored as before
	}
	for _, f := range others {
		if f == p {
			continue
		}
		old, err := read(f)
		if err == nil && !alive(ctx, old) && (SameHome(old.Home, r.Home) || !isDir(old.Home)) {
			_ = os.Remove(f)
		}
	}
	return nil
}

// put writes r to the record file p.
func put(p string, r Record) error {
	b, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		return err
	}
	return atomicfile.WritePrivate(p, append(b, '\n'))
}

// MarkStopped marks r's record in dir stopped at now if it is still r's
// (the same process and home): a daemon that stops never marks the next
// one's. The record stays, so that while no daemon of that home runs the
// machine still says whose daemon it is (Probe).
func MarkStopped(dir string, r Record, now time.Time) error {
	if dir == "" {
		return nil
	}
	ps, err := files(dir, r.Program)
	if err != nil {
		return err
	}
	for _, p := range ps {
		old, err := read(p)
		if err != nil || old.PID != r.PID || old.Home != r.Home {
			continue
		}
		old.Stopped = now.UTC()
		return put(p, old)
	}
	return nil
}

// Forget removes program's record of home from dir when its daemon is not
// running: for a removal of that home (potluck uninstall), after which the
// program has no daemon there.
func Forget(ctx context.Context, dir, program, home string) error {
	if dir == "" {
		return nil
	}
	ps, err := files(dir, program)
	if err != nil {
		return err
	}
	for _, p := range ps {
		old, err := read(p)
		if err != nil || !SameHome(old.Home, home) || alive(ctx, old) {
			continue
		}
		if err := os.Remove(p); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	return nil
}

// Read is every record in dir, live or not, sorted by program. Every file
// <name>.json in it (not a dot file: a write's temporary copy) is a record,
// and one that is not this user's alone (private), does not read as a
// record, or is not in its record's file is an error, as is a directory that
// is not this user's alone: a record names a socket to dial and a program to
// run, so only this user may write one, and a record skipped would be a
// daemon not found. Each error names the file and what to do. The records
// that are good come with a bad file's error: who needs only one of them may
// use it, and who needs to know them all may not.
func Read(dir string) ([]Record, error) {
	if dir == "" {
		return nil, nil
	}
	if err := private(dir, true); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("daemonrecord: %w; %s", err, dirFix(dir))
	}
	var out []Record
	var bad []error
	for _, e := range ents {
		name := e.Name()
		if !strings.HasSuffix(name, ".json") || strings.HasPrefix(name, ".") {
			continue
		}
		p := filepath.Join(dir, name)
		r, err := read(p)
		switch {
		case errors.Is(err, fs.ErrNotExist): // removed since the listing
		case err != nil:
			bad = append(bad, err)
		case !fileOf(name, r):
			bad = append(bad, fmt.Errorf("daemonrecord: %s holds the record of %s's daemon on %s, which is kept in another file: %s", p, r.Program, r.Home, notRecordFix))
		default:
			r.Second = name != r.Program+".json"
			out = append(out, r)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Program < out[j].Program })
	return out, errors.Join(bad...)
}

// Live is the records in Dir that keep accepts (nil: all) whose daemon
// runs: not marked stopped, its process is this user's and alive, and its
// socket is there and, when it answers, answers as that process (a daemon too
// slow to answer, or on another protocol major, still counts: it is up). The
// records are probed at once, each for at most a few seconds.
func Live(ctx context.Context, keep func(Record) bool) ([]Record, error) {
	live, _, err := Probe(ctx, keep)
	return live, err
}

// Probe is the records in Dir that keep accepts (nil: all), each either
// live (Live's) or down: its daemon does not run (it stopped, crashed, or is
// restarting) but its program is still on this machine (Installed). A record
// of a program that was removed is in neither. With an error, both hold what
// the good records say (Read).
func Probe(ctx context.Context, keep func(Record) bool) (live, down []Record, err error) {
	all, err := Read(Dir())
	var asked []Record
	for _, r := range all {
		if keep == nil || keep(r) {
			asked = append(asked, r)
		}
	}
	up := make([]bool, len(asked))
	var wg sync.WaitGroup
	for i, r := range asked {
		wg.Go(func() { up[i] = alive(ctx, r) })
	}
	wg.Wait()
	for i, r := range asked {
		switch {
		case up[i]:
			live = append(live, r)
		case Installed(r):
			down = append(down, r)
		}
	}
	return live, down, err
}

// Installed reports whether r's program is still on this machine: it has a
// binary (Binary) and its home is a directory. A person who removed the
// program (its binary, or its home with everything in it) has no daemon of
// it to start again.
func Installed(r Record) bool {
	return r.Binary() != "" && isDir(r.Home)
}

// Binary is the path that starts r's program now: its binary (Exe), or, when
// that is no executable file any more, the path it was started by (Invoked),
// which an upgrade that put the new version in another directory still leads
// to the program by. "": neither is one.
func (r Record) Binary() string {
	for _, p := range []string{r.Exe, r.Invoked} {
		if fi, err := os.Stat(p); p != "" && err == nil && fi.Mode().IsRegular() && fi.Mode().Perm()&0o111 != 0 {
			return p
		}
	}
	return ""
}

func isDir(p string) bool { fi, err := os.Stat(p); return err == nil && fi.IsDir() }

// Executable is this process's binary, symlinks resolved (Record.Exe), and
// the path it was started by when that is another path to the same binary
// (Record.Invoked; "" when not): the program's argv[0], looked up on PATH
// when it names no directory, or the unresolved path the system gives.
func Executable() (exe, invoked string, err error) {
	raw, err := os.Executable()
	if err != nil {
		return "", "", err
	}
	exe = raw
	if r, err := filepath.EvalSymlinks(raw); err == nil {
		exe = r
	}
	var asked []string
	if a := os.Args; len(a) > 0 && a[0] != "" {
		p := a[0]
		if !strings.Contains(p, string(filepath.Separator)) {
			p, _ = exec.LookPath(p)
		}
		asked = append(asked, p)
	}
	for _, p := range append(asked, raw) {
		if p == "" {
			continue
		}
		abs, err := filepath.Abs(p)
		if err != nil || abs == exe {
			continue
		}
		if r, err := filepath.EvalSymlinks(abs); err == nil && r == exe {
			return exe, abs, nil
		}
	}
	return exe, "", nil
}

// SameHome reports whether a and b name one directory (symlinks resolved
// where they resolve): how a record's home is compared with another.
func SameHome(a, b string) bool {
	if filepath.Clean(a) == filepath.Clean(b) {
		return true
	}
	ra, err1 := filepath.EvalSymlinks(a)
	rb, err2 := filepath.EvalSymlinks(b)
	return err1 == nil && err2 == nil && ra == rb
}

// probeWait bounds one record's socket probe.
const probeWait = 2 * time.Second

// alive reports whether r is not marked stopped, its process is alive and
// this user's (a signal may be sent to it), and its socket is there and does
// not answer as another process.
func alive(ctx context.Context, r Record) bool {
	if r.PID <= 0 || r.Socket == "" || !r.Stopped.IsZero() {
		return false
	}
	if err := syscall.Kill(r.PID, 0); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, probeWait)
	defer cancel()
	h, err := client.NewUnix(r.Socket).Health(ctx)
	if err != nil {
		// A live process whose socket is there but did not answer health
		// (slow, or speaking another protocol major) is a daemon that is up:
		// treating it as absent would let a second daemon start beside it.
		// Only "not running" (socket missing or refused) means gone.
		return !client.NotRunning(err)
	}
	return h.PID == r.PID
}

// private checks that p is this user's alone: owned by this user, no
// group or other permission bits, not a symlink, and a directory (dir) or
// a regular file.
func private(p string, dir bool) error {
	fix := fileFix
	if dir {
		fix = dirFix
	}
	fi, err := os.Lstat(p)
	if errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if err != nil {
		return fmt.Errorf("daemonrecord: %w; %s", err, fix(p))
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	switch {
	case fi.Mode()&fs.ModeSymlink != 0:
		return fmt.Errorf("daemonrecord: %s is a symbolic link, which a record's %s may not be; %s", p, map[bool]string{true: "directory", false: "file"}[dir], fix(p))
	case dir && !fi.IsDir(), !dir && !fi.Mode().IsRegular():
		return fmt.Errorf("daemonrecord: %s is not a %s; %s", p, map[bool]string{true: "directory", false: "regular file"}[dir], fix(p))
	case !ok || int(st.Uid) != os.Getuid():
		return fmt.Errorf("daemonrecord: %s is not owned by this user; %s", p, fix(p))
	case fi.Mode().Perm()&0o077 != 0:
		return fmt.Errorf("daemonrecord: %s is open to other users (mode %v); want %s: %s", p, fi.Mode().Perm(), map[bool]string{true: "0700", false: "0600"}[dir], fix(p))
	}
	return nil
}

// dirFix says how a person makes the records directory dir one this user's
// alone, or names another.
func dirFix(dir string) string {
	return fmt.Sprintf("make it a directory of this user's alone (chmod 700 %s, once it is one), or set %s to another directory", dir, EnvDir)
}

// fileFix says what a person does with a file in the records directory that
// is no record of this user's daemons.
func fileFix(p string) string {
	return fmt.Sprintf("if it is a daemon's record this user wrote, chmod 600 %s; else remove it (the daemon writes its record again when it starts)", p)
}

// notRecordFix is what a person does with a file there that is no record.
const notRecordFix = "remove it (a daemon writes its record again when it starts)"

func read(p string) (Record, error) {
	if err := private(p, false); err != nil {
		return Record{}, err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return Record{}, err
	}
	var r Record
	if err := json.Unmarshal(b, &r); err != nil {
		return Record{}, fmt.Errorf("daemonrecord: %s is not a record (%v): %s", p, err, notRecordFix)
	}
	if r.Program == "" || r.Home == "" || r.Socket == "" {
		return Record{}, fmt.Errorf("daemonrecord: %s is an incomplete record (no program, home or socket): %s", p, notRecordFix)
	}
	return r, nil
}
