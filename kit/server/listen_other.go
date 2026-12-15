//go:build !linux

package server

import (
	"net"
	"sync"
	"syscall"
)

var umaskMu sync.Mutex

// listenPrivate binds a Unix socket at path under umask 0177 (a socket's mode
// can't be set before bind here). The umask is the process's: the lock keeps
// two listens from restoring each other's 0177 for good; a file another
// goroutine creates in the window still gets it (Linux has no window).
func listenPrivate(path string) (net.Listener, error) {
	umaskMu.Lock()
	defer umaskMu.Unlock()
	old := syscall.Umask(0o177)
	defer syscall.Umask(old)
	return net.Listen("unix", path)
}
