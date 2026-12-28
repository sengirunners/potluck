package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A lock file that cannot be written still locks: a filesystem gone
// read-only must not keep its owner from starting again.
func TestLockFileReadOnly(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("root writes everywhere")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "x.lock"), []byte("7\n"), 0o400); err != nil {
		t.Fatal(err)
	}
	busy := errors.New("busy")
	var holder string
	take := func() (func(), error) {
		return LockFile(dir, "x.lock", func(pid string) error { holder = pid; return busy })
	}
	release, err := take()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := take(); err != busy {
		t.Fatal("taken twice:", err)
	}
	if holder != "unknown" {
		t.Fatalf("named %q, a pid its holder never wrote", holder)
	}
	release()
	if release, err = take(); err != nil {
		t.Fatal(err)
	}
	release()
}
