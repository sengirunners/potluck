package refdriver

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/sengirunners/potluck/boxproc"
)

func TestMain(m *testing.M) {
	if code, handled := Main(); handled {
		os.Exit(code)
	}
	os.Exit(m.Run())
}

// The spawning driver already owns this state lock when it starts the
// detached holder. Both normal and PTY holders must wait for that parent to
// publish Holder before reading fresh metadata and publishing Group.
func TestHolderMetadataPublicationWaitsForSpawnLock(t *testing.T) {
	for _, pty := range []bool{false, true} {
		t.Run(fmt.Sprintf("pty=%v", pty), func(t *testing.T) {
			state := t.TempDir()
			t.Setenv("HOME", t.TempDir())
			r := record{Handle: "box:test/h1", Kind: "box", State: "ready", Dir: t.TempDir(), Deadline: time.Now().Add(time.Minute)}
			if err := save(state, r); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { KillAll(state) })
			d := drv{state: state}
			ps := procsOf(state, r.Handle)
			if err := os.MkdirAll(string(ps), 0o700); err != nil {
				t.Fatal(err)
			}
			var pd boxproc.Dir
			var holder int
			err := locked(state, func() error {
				var err error
				pd, err = ps.New("publication")
				if err != nil {
					return err
				}
				spec := boxproc.Spec{Argv: []string{"/bin/sh", "-c", "exit 0"}}
				if pty {
					spec.PTY = &boxproc.PTY{Rows: 24, Cols: 80, Term: "xterm"}
					m, _ := pd.Meta()
					m.PTY = true
					if err := pd.SetMeta(m); err != nil {
						return err
					}
				}
				raw, _ := json.Marshal(spec)
				holder, err = d.startHolder(r.Handle, pd.ID(), raw)
				if err != nil {
					return err
				}
				// The holder's stdout log proves it reached start: Hold opens its logs
				// just before. The child, its exec mark and its Group all wait for
				// the lock (startHeld). A mark, Group or exit already there is also
				// evidence the holder got past the lock, which fails below.
				until := time.Now().Add(3 * time.Second)
				for {
					logs, _ := filepath.Glob(filepath.Join(string(pd), "stdout.*"))
					marks, _ := filepath.Glob(filepath.Join(r.Dir, ".execs", "*"))
					m, _ := pd.Meta()
					if len(logs) > 0 || len(marks) > 0 || m.Group > 0 || pd.Exit() != nil {
						break
					}
					if time.Now().After(until) {
						return fmt.Errorf("holder never reached its start")
					}
					time.Sleep(5 * time.Millisecond)
				}
				for until := time.Now().Add(150 * time.Millisecond); time.Now().Before(until); time.Sleep(5 * time.Millisecond) {
					m, err := pd.Meta()
					if err != nil {
						return err
					}
					marks, _ := filepath.Glob(filepath.Join(r.Dir, ".execs", "*"))
					if m.Group != 0 || len(marks) > 0 || pd.Exit() != nil {
						return fmt.Errorf("holder started its process (Group=%d, %d marks, exit=%v) while spawning driver still owns state lock", m.Group, len(marks), pd.Exit())
					}
				}
				m, err := pd.Meta()
				if err != nil {
					return err
				}
				m.Holder = holder
				return pd.SetMeta(m)
			})
			if err != nil {
				t.Fatal(err)
			}
			until := time.Now().Add(3 * time.Second)
			for pd.Exit() == nil && time.Now().Before(until) {
				time.Sleep(5 * time.Millisecond)
			}
			if code := pd.Exit(); code == nil || *code != 0 {
				t.Fatalf("holder failed after lock release: exit=%v", code)
			}
			m, err := pd.Meta()
			if err != nil {
				t.Fatal(err)
			}
			if m.Holder != holder || m.Group <= 0 || m.PTY != pty {
				t.Fatalf("publication lost parent/holder fields: %+v; holder=%d pty=%v", m, holder, pty)
			}
		})
	}
}

// The spawner publishes Holder and the holder publishes Group, each by
// reading meta.json and writing it back. Raced, neither may lose the other's
// field.
func TestHolderAndSpawnerMetadataRaceKeepsBothFields(t *testing.T) {
	state := t.TempDir()
	d := drv{state: state}
	box := record{Dir: t.TempDir()} // its .execs marks only
	const rounds = 40
	for i := 0; i < rounds; i++ {
		// A box of its own per round. The fake Holder pid below may be a live
		// process on the machine running the test, which makes the box count
		// the round as running; sharing one box would then reach MaxProcs.
		ps := procsOf(state, fmt.Sprintf("box:test/race-%d", i))
		if err := os.MkdirAll(string(ps), 0o700); err != nil {
			t.Fatal(err)
		}
		pd, err := ps.New("race")
		if err != nil {
			t.Fatal(err)
		}
		start := make(chan struct{})
		var wg sync.WaitGroup
		var spawnErr, holdErr error
		wg.Add(2)
		go func() { // the spawning driver, as in spawn
			defer wg.Done()
			<-start
			spawnErr = locked(state, func() error {
				m, _ := pd.Meta()
				m.Holder = 1234
				return pd.SetMeta(m)
			})
		}()
		go func() { // the holder, as in hold and holdPTY
			defer wg.Done()
			<-start
			_, holdErr = d.startHeld(box, pd, func() (int, error) { return 5678, nil })
		}()
		close(start)
		wg.Wait()
		if err := errors.Join(spawnErr, holdErr); err != nil {
			t.Fatal(err)
		}
		m, err := pd.Meta()
		if err != nil {
			t.Fatal(err)
		}
		if m.Holder != 1234 || m.Group != 5678 {
			t.Fatalf("round %d lost a field: Holder=%d Group=%d, want 1234 and 5678", i, m.Holder, m.Group)
		}
	}
}

// A box's end holds the state lock while it kills the groups it finds and
// removes its processes' records. A holder that reaches its start during the
// end starts nothing after it: the end never saw that process, so it would
// outlive its box (zm-23dj: it kept writing a build volume after its seal).
func TestHolderStartsNothingOnceItsBoxEnded(t *testing.T) {
	state := t.TempDir()
	d := drv{state: state}
	r := record{Handle: "box:test/ended", Kind: "box", State: "ready", Dir: t.TempDir()}
	ps := procsOf(state, r.Handle)
	if err := os.MkdirAll(string(ps), 0o700); err != nil {
		t.Fatal(err)
	}
	pd, err := ps.New("late")
	if err != nil {
		t.Fatal(err)
	}
	started := make(chan struct{}, 1)
	done := make(chan error, 1)
	err = locked(state, func() error { // the box's end, as in end and stopNow
		go func() {
			_, err := d.startHeld(r, pd, func() (int, error) { started <- struct{}{}; return 5678, nil })
			done <- err
		}()
		time.Sleep(100 * time.Millisecond) // the holder reaches its start meanwhile
		select {
		case <-started:
			return fmt.Errorf("the holder started its process while the box's end held the lock")
		default:
		}
		endProcs(state, r.Handle)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("startHeld answered ok for a box that ended")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("startHeld never answered once the lock was free")
	}
	if len(started) > 0 {
		t.Fatal("the holder started its process after the box ended")
	}
	if marks, _ := filepath.Glob(filepath.Join(r.Dir, ".execs", "*")); len(marks) > 0 {
		t.Fatalf("a process of an ended box was marked: %v", marks)
	}
}
