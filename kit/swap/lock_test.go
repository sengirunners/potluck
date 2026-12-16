package swap_test

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/swap"
)

// A FIFO (or anything else that is not a file) at the lock's path never
// blocks a caller: it is no lock, and no swap takes it.
func TestLockPathNotARegularFile(t *testing.T) {
	for name, create := range map[string]func(string) error{
		"fifo":      func(p string) error { return syscall.Mkfifo(p, 0o600) },
		"directory": func(p string) error { return os.Mkdir(p, 0o700) },
	} {
		t.Run(name, func(t *testing.T) {
			home := t.TempDir()
			if err := create(filepath.Join(home, swap.FileLock)); err != nil {
				t.Fatal(err)
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				if _, held := swap.Holder(home); held {
					t.Error("Holder: held")
				}
				if l, err := swap.Acquire(home, api.SwapHolder{What: "upgrade"}); err == nil {
					l.Release()
					t.Error("Acquire took it")
				}
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("blocked on the lock path")
			}
		})
	}
}
