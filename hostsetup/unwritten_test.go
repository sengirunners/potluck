package hostsetup

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A run whose record cannot be written leaves no older run's record to read.
func TestUnwrittenRecordDropsTheLastRuns(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	home := t.TempDir()
	Start(home, Command{Prefix: "potluck host", Path: []string{"host"}, Pool: "old"}).End(nil)
	// No new file can be made, as on a full disk; the old one can still be emptied.
	if err := os.Chmod(home, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(home, 0o700) })

	tr := Start(home, Command{Prefix: "potluck host", Path: []string{"host"}, Pool: "new"})
	tr.End(nil)
	if tr.Err() == nil {
		t.Fatal("the write did not fail")
	}
	if r, err := Read(home); !errors.Is(err, ErrEmpty) {
		t.Fatalf("the last run's record is still read: %+v, %v", r, err)
	}
	if fi, err := os.Stat(filepath.Join(home, FileName)); err != nil || fi.Size() != 0 {
		t.Fatalf("record: %v, %v", fi, err)
	}
}

// A run's own record stays when a later write fails: it holds what the run did.
func TestUnwrittenRecordKeepsItsOwn(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes into a read-only directory")
	}
	home := t.TempDir()
	tr := Start(home, Command{Prefix: "potluck host", Path: []string{"host"}, Pool: "new"})
	if err := os.Chmod(home, 0o500); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.Chmod(home, 0o700) })
	tr.Begin(Images, "")
	if r, err := Read(home); tr.Err() == nil || err != nil || r == nil || r.Pool() != "new" {
		t.Fatalf("write error %v; read %+v, %v", tr.Err(), r, err)
	}
}
