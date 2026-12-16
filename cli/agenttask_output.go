package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
)

// taskOutput remembers disk errors while output following continues, so the
// task's commits can still be collected and its box released.
type taskOutput struct {
	path    string
	file    *os.File
	err     error
	dropped int64
}

func openTaskOutput(path string) (*taskOutput, error) {
	if path == "" {
		return nil, nil
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, fmt.Errorf("--stdout-file: %w", err)
	}
	return &taskOutput{path: path, file: f}, nil
}

func (w *taskOutput) Write(p []byte) (int, error) {
	if w.err == nil {
		n, err := w.file.Write(p)
		if err == nil && n != len(p) {
			err = io.ErrShortWrite
		}
		w.err = err
	}
	return len(p), nil
}

// discard closes the file of a task that never started, and removes it so
// that the same path can be used again. Only this run's own empty file goes:
// the wait can be long, and the path may by then hold something else.
func (w *taskOutput) discard() {
	own, err := w.file.Stat()
	_ = w.file.Close()
	if err != nil || own.Size() != 0 {
		return
	}
	if at, err := os.Lstat(w.path); err == nil && os.SameFile(own, at) {
		_ = os.Remove(w.path)
	}
}

func (w *taskOutput) close() error {
	if err := w.file.Close(); w.err == nil {
		w.err = err
	}
	if w.dropped > 0 {
		w.err = errors.Join(w.err, fmt.Errorf("%d stdout bytes were no longer retained by the box; capture is incomplete", w.dropped))
	}
	if w.err != nil {
		return fmt.Errorf("--stdout-file: %w", w.err)
	}
	return nil
}
