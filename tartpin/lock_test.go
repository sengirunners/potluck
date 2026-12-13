package tartpin

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
)

func TestLockDirectoryRace(t *testing.T) {
	for _, tc := range []struct {
		name      string
		cause     error
		failures  int
		wantCalls int
		wantErr   error
	}{
		{"removed during mkdir", fs.ErrExist, 1, 2, nil},
		{"persistent conflict", fs.ErrExist, 101, 101, fs.ErrExist},
		{"permission denied", fs.ErrPermission, 1, 1, fs.ErrPermission},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := Place{RecordFile: filepath.Join(t.TempDir(), "support", "record")}
			calls := 0
			unlock, err := p.flockWithMkdir(syscall.LOCK_EX, func(dir string, mode fs.FileMode) error {
				calls++
				if calls <= tc.failures {
					return &os.PathError{Op: "mkdir", Path: dir, Err: tc.cause}
				}
				return os.MkdirAll(dir, mode)
			})
			if err == nil {
				defer unlock()
			}
			if !errors.Is(err, tc.wantErr) || calls != tc.wantCalls {
				t.Fatalf("%d calls, err %v; want %d calls, err %v", calls, err, tc.wantCalls, tc.wantErr)
			}
		})
	}
}
