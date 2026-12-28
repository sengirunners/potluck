package vmhost

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/sengirunners/potluck/protocol"
)

// Internal states besides SPEC 20's: starting (cloned, booting, fetching; on
// the wire it is running) and failed (it never started; acquire reports why
// and drops the record).
const (
	stStarting  = "starting"
	stRunning   = "running"
	stReady     = "ready" // a box: up, answering exec
	stEnded     = "ended"
	stExpired   = "expired"
	stReleased  = "released"
	stReclaimed = "reclaimed"
	stLost      = "lost"
	stFailed    = "failed"
	stStopped   = "stopped" // a persistent box: powered off, its disk kept until Deadline (persist.go)
)

// keepFor is how long an ended handle's record stays (SPEC 20: at least 24 h).
const keepFor = 7 * 24 * time.Hour

type record struct {
	Database                *protocol.Database // immutable recipe, never its connection URL
	Handle, Target, Key, ID string
	Kind                    string           // "run" ("" in older records) or "box"
	Digest                  string           // a box: the image_digest it booted
	JIT                     bool             // a box: acquire brought a jit_config (the value is never stored)
	JITRepo                 string           // a box's jit_guard: the repository its runner serves (lowercase owner/name)
	JITEvents               []string         // and the events whose runs it serves (none: any)
	JITOpenIfPrivate        bool             // and, beyond those, any run whose event payload says the repository is private
	JITRun                  *protocol.JITRun // and the one run it serves, held for the door's ready marker (nil: any run)
	Net                     string           // a box: acquire's net, "on", "off" or "" (unsaid: jobNet)
	Persist                 bool             // a box acquired with persist: a stop keeps its VM (persist.go)
	KeepS                   int              // a persistent box: how long a stopped disk is kept (persist_keep_s)
	Seg                     time.Time        // a persistent box: when its current time up began (zero: stopped)
	RanMs                   int64            // a persistent box: milliseconds up before Seg
	Starts                  int              // a persistent box: starts after a stop (0: the first boot, which clones)
	Finished                int              // a persistent box: 1 + the Starts whose supervisor finished with the VM
	State                   string
	cause                                  // why it ended or stopped (boxend.go)
	NoRoom                  *protocol.Busy // a failed start's: the admission controller had no room (Why its reason)
	OS, VM, Image           string
	Remote, Ref, Commit     string
	Script                  string
	Args                    []string
	TTL                     int
	Exit                    *int
	Start, RunStart         time.Time
	Deadline, End           time.Time
	Supervisor, RunPID      int
	Log                     string
	Config                  map[string]string
	Engine                  *dockerAllocation
	HostBudget              *hostBudget // immutable local allocation, independent of subsequent profile edits
	Volumes                 []volUse    // a box's named volumes (volume.go)
	VolOwner                string      // whose they are
	VolProject              string      // and the owner's project (volume.go caps)
	COWBytes                int64       // what its cow copies hold, as its supervisor last measured
	Warm                    bool        // a warm box no acquire has taken yet (warm.go): no handle on the wire
	Seal                    bool        // released with seal while ready: its build volumes are that release's to seal (volume_seal.go)
	Keep                    []string    // that release's keep: all its build volumes keep when sealed (volume_keep.go)
	Rules                   string      // a Tart box: why it may reach an address this Mac gained since it booted ("": it may not; softnetwatch.go)
	Ending                  bool        // it ended (State, End) or stopped, and its VM is not known to be gone yet (ending.go)
	MidStart                bool        // an Ending record's end found it still starting (mayMake)
	EndTried                time.Time   // when a sweep last tried to end an Ending record's VM
	EndFails                time.Time   // when a sweep's try first failed
	EndWhy                  string      // why the last try to end an Ending record's VM failed (job's Stuck)
	Answered                bool        // its acquire answered its handle but could not write progress ready (progress.go)

	asOf time.Time // never stored: the instant a spend is counted to while no End says (stamp)
}

func (r record) live() bool {
	return r.State == stStarting || r.State == stRunning || r.State == stReady
}

// wireState is the state SPEC 20 sees. An end shows once the VM is gone, a
// finished run's at once (ending.go).
func (r record) wireState() string {
	if (r.State == stStarting || r.unsaid()) && r.Kind == "box" {
		return stReady
	}
	if r.State == stStarting || r.unsaid() {
		return stRunning
	}
	return r.State
}

type store struct{ dir string }

func (s store) file(id string) string { return filepath.Join(s.dir, "runs", id+".json") }

func (s store) load(id string) (record, error) {
	var r record
	b, err := os.ReadFile(s.file(id))
	if err != nil {
		return r, err
	}
	return r, json.Unmarshal(b, &r)
}

// read loads a record under the lock, stamped: what a verb answers from.
func (s store) read(id string) (record, error) {
	var r record
	err := s.locked(func() error {
		var err error
		if r, err = s.load(id); err == nil {
			s.stamp(&r)
		}
		return err
	})
	return r, err
}

// stamp sets the instant r's spend counts to while it has no End: now, or
// no later than what a sweep would count to if its supervisor died then.
// For a persistent box that is up that is its supervisor's last beat
// (persist.go stoppedAt); for any other job with a supervisor, the last its
// files show of it (lastSeen, the End the sweep gives it). Stamped under the
// lock, it is no later than any End or stop a later change stamps (also
// under the lock, from now, the last beat or lastSeen, which only grow), so
// a reported spend never falls (zm-eakh.12.51).
func (s store) stamp(r *record) {
	r.asOf = time.Now().UTC()
	switch {
	case r.Persist && !r.Seg.IsZero():
		if b := s.lastBeat(r.ID); b.Before(r.asOf) {
			r.asOf = b
		}
	case !r.Persist && r.Supervisor > 0 && r.End.IsZero():
		if seen := s.lastSeen(*r); seen.Before(r.asOf) {
			r.asOf = seen
		}
	}
}

func (s store) save(r record) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	p := s.file(r.ID)
	if err := os.WriteFile(p+".tmp", b, 0o600); err != nil {
		return err
	}
	return os.Rename(p+".tmp", p)
}

// remove forgets r and what it left. Lock held. A job's record leaves its
// line in the job archive first (jobs.go), so the lender's list keeps it.
func (s store) remove(r record) {
	s.archive(r)
	_ = os.Remove(s.file(r.ID))
	_ = os.Remove(s.beatFile(r.ID)) // persist.go
	_ = os.Remove(filepath.Join(s.dir, "logs", r.ID+".log"))
	_ = os.Remove(filepath.Join(s.dir, "logs", r.ID+".supervisor.log"))
	_ = os.Remove(filepath.Join(s.dir, "logs", r.ID+".secrets.lock")) // secrets.go
	s.endProcs(r.ID)
}

func (s store) all() []record { return s.scan(nil) }

// scan is all, and calls bad (when not nil) with each file that is no record.
func (s store) scan(bad func(path string)) []record {
	ps, _ := filepath.Glob(filepath.Join(s.dir, "runs", "*.json"))
	var out []record
	for _, p := range ps {
		var r record
		b, err := os.ReadFile(p)
		switch {
		case err == nil && json.Unmarshal(b, &r) == nil:
			out = append(out, r)
		case err == nil && bad != nil:
			bad(p)
		}
	}
	return out
}

// withKey is the records whose Key is key. A file that does not name the key is
// not parsed: a reader that wants one key's records (progress) must not pay
// for parsing every kept record.
func (s store) withKey(key string) []record {
	want, err := json.Marshal(key)
	if err != nil {
		return nil
	}
	needle := append([]byte(`"Key":`), want...) // save writes compact JSON, so a record of key holds this
	ps, _ := filepath.Glob(filepath.Join(s.dir, "runs", "*.json"))
	var out []record
	for _, p := range ps {
		var r record
		if b, err := os.ReadFile(p); err == nil && bytes.Contains(b, needle) && json.Unmarshal(b, &r) == nil && r.Key == key {
			out = append(out, r)
		}
	}
	return out
}

// setAsideTorn renames a file that is no record to <name>.torn when it was
// written before this host last started: an unclean shutdown can leave a
// record just saved empty, and the VM it named ended with the host. A count
// that must read every record (readAll) refuses for as long as such a file
// is there. One written since the host started is left: it may name a VM
// that runs. A file set aside is kept keepFor from then (sweepTorn). Lock
// held.
func (s store) setAsideTorn(path string) {
	boot := hostBootTime()
	if fi, err := os.Stat(path); err == nil && !boot.IsZero() && fi.ModTime().Before(boot) {
		if os.Rename(path, path+".torn") == nil {
			now := time.Now()
			_ = os.Chtimes(path+".torn", now, now)
		}
	}
}

// sweepTorn removes the files setAsideTorn set aside keepFor ago. Lock held.
func (s store) sweepTorn() {
	ps, _ := filepath.Glob(filepath.Join(s.dir, "runs", "*.torn"))
	for _, p := range ps {
		if fi, err := os.Stat(p); err == nil && time.Since(fi.ModTime()) > keepFor {
			_ = os.Remove(p)
		}
	}
}

// hostBootTime is when this host last started (zero where it cannot be told:
// no /proc/stat).
func hostBootTime() time.Time {
	b, _ := os.ReadFile("/proc/stat")
	for _, line := range strings.Split(string(b), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[0] == "btime" {
			if n, err := strconv.ParseInt(f[1], 10, 64); err == nil {
				return time.Unix(n, 0)
			}
		}
	}
	return time.Time{}
}

// readAll is all for a count that must not miss a record: one that cannot be
// read is an error.
func (s store) readAll() ([]record, error) {
	ents, err := os.ReadDir(filepath.Join(s.dir, "runs"))
	if err != nil {
		return nil, fmt.Errorf("the records cannot be listed: %w", noPath(err))
	}
	var out []record
	for _, e := range ents {
		if !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		var r record
		b, err := os.ReadFile(filepath.Join(s.dir, "runs", e.Name()))
		if err == nil {
			err = json.Unmarshal(b, &r)
		}
		if err != nil {
			return nil, fmt.Errorf("record %s: %w", e.Name(), noPath(err))
		}
		out = append(out, r)
	}
	return out, nil
}

// noPath is err without the path a file call put in it. What a count's
// failure says reaches a box's caller, who is not told this host's paths.
func noPath(err error) error {
	var pe *fs.PathError
	var le *os.LinkError
	switch {
	case errors.As(err, &le):
		return fmt.Errorf("%s: %w", le.Op, le.Err)
	case errors.As(err, &pe):
		return fmt.Errorf("%s: %w", pe.Op, pe.Err)
	}
	return err
}

// locked runs f holding the state directory's lock: every change to a record
// and every slot count happens under it. It makes the subdirectories but never
// the state directory itself (create makes that): a supervisor still running
// after the owner removed the directory must find it gone, not recreate it.
func (s store) locked(f func() error) error {
	if _, err := os.Stat(s.dir); err != nil {
		return fmt.Errorf("state directory: %w", err)
	}
	for _, d := range []string{"runs", "logs", "cache"} {
		if err := os.Mkdir(filepath.Join(s.dir, d), 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return flocked(filepath.Join(s.dir, "lock"), f)
}

// create makes the state directory, for the driver's entry point: the one
// place a missing directory is a first run, not a removal.
func (s store) create() error { return os.MkdirAll(s.dir, 0o700) }

// mkdirUnder makes dir and its parents below the state directory stateDir,
// never the state directory itself (create makes that): a supervisor still
// running after the owner removed the directory must find it gone, not
// recreate it. Where locked cannot be used, this is its rule.
func mkdirUnder(stateDir, dir string, perm os.FileMode) error {
	if _, err := os.Stat(stateDir); err != nil {
		return fmt.Errorf("state directory: %w", err)
	}
	return os.MkdirAll(dir, perm)
}

func flocked(path string, f func() error) error {
	l, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer l.Close()
	if err := syscall.Flock(int(l.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	defer syscall.Flock(int(l.Fd()), syscall.LOCK_UN)
	return f()
}

// tryLocked is locked for a caller that must not wait for the lock, and
// makes nothing: held false says another holds the lock now, and f did not
// run.
func (s store) tryLocked(f func() error) (held bool, err error) {
	if _, err := os.Stat(s.dir); err != nil {
		return false, fmt.Errorf("state directory: %w", noPath(err))
	}
	l, err := os.OpenFile(filepath.Join(s.dir, "lock"), os.O_RDWR, 0)
	if err != nil {
		return false, fmt.Errorf("state directory's lock: %w", noPath(err))
	}
	defer l.Close()
	if err := syscall.Flock(int(l.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return false, nil
		}
		return false, err
	}
	defer syscall.Flock(int(l.Fd()), syscall.LOCK_UN)
	return true, f()
}

// update changes one record under the lock.
func (s store) update(id string, f func(*record) error) (record, error) {
	var r record
	err := s.locked(func() error {
		var err error
		r, err = s.change(id, f)
		return err
	})
	return r, err
}

// change is update for a caller that holds the lock.
func (s store) change(id string, f func(*record) error) (record, error) {
	r, err := s.load(id)
	if err != nil {
		return r, err
	}
	if err = f(&r); err != nil {
		return r, err
	}
	s.stamp(&r)
	return r, s.save(r)
}

// vmPrefix named this state directory's VMs before the rename's step 2
// (zmrt-<hash>-); vmPrefixNew names new ones. A record keeps the name its VM
// was made under, and a sweep takes both as its own (ownVM).
func (s store) vmPrefix() string {
	h := sha256.Sum256([]byte(s.dir))
	return "zmrt-" + hex.EncodeToString(h[:4]) + "-"
}

// vmPrefixNew is the prefix of new VMs: potluck-<the same hash>-. The hash
// is of the state directory's path, as before, so an existing directory
// (~/.zm-run-tart, kept where it exists) gives the same hash.
func (s store) vmPrefixNew() string {
	return "potluck-" + strings.TrimPrefix(s.vmPrefix(), "zmrt-")
}

// ownVM reports whether a VM name is this state directory's (either prefix).
func (s store) ownVM(name string) bool {
	return strings.HasPrefix(name, s.vmPrefix()) || strings.HasPrefix(name, s.vmPrefixNew())
}

// potluckVMRe is the form of every state directory's VM names: either
// prefix (vmPrefix, vmPrefixNew), whatever the directory's hash.
var potluckVMRe = regexp.MustCompile(`^(zmrt|potluck)-[0-9a-f]{8}-`)

// PotluckVMName reports whether a VM name has the form a Potluck driver
// gives its VMs, under any state directory. Such a VM is a box's or a kept
// box's disk, and its driver deletes it; nothing else should.
func PotluckVMName(name string) bool { return potluckVMRe.MatchString(name) }

func alive(pid int) bool { return pid > 0 && syscall.Kill(pid, 0) == nil }
