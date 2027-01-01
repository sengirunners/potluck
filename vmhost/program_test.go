package vmhost

import (
	"os"
	"path/filepath"
	"syscall"
)

// writeProgram writes a fake program a test runs, as os.WriteFile would, in
// a way Linux never answers "text file busy" (ETXTBSY) for, on either side:
//
//   - It writes a new file and renames it over path. Opening a file for
//     writing fails while a process is executing it (a supervisor's child
//     still starting the old fake CLI, say); a rename never does, and that
//     process keeps the old text.
//   - It holds syscall.ForkLock for reading while the new file is open for
//     writing, so no process another goroutine or parallel test starts
//     meanwhile inherits the write handle. Such a child holds it until its
//     own exec, and until then an exec of path fails.
//
// Every program a vmhost test writes and then runs goes through here.
func writeProgram(path string, body []byte, mode os.FileMode) error {
	syscall.ForkLock.RLock()
	f, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".*")
	if err != nil {
		syscall.ForkLock.RUnlock()
		return err
	}
	_, err = f.Write(body)
	if err == nil {
		err = f.Chmod(mode)
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	syscall.ForkLock.RUnlock()
	if err == nil {
		err = os.Rename(f.Name(), path)
	}
	if err != nil {
		_ = os.Remove(f.Name())
	}
	return err
}
