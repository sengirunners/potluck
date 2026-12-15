package server

import (
	"context"
	"net"
	"syscall"
)

// listenPrivate binds a Unix socket at path already mode 0600: Linux gives
// the socket file the unbound socket's own mode (fchmod before bind), so the
// process umask, which every goroutine shares, is never touched. Flipping it
// raced: two daemons starting in one process could leave it at 0177 for good,
// and a directory any goroutine made meanwhile lost its search bit (zm-ckww).
func listenPrivate(path string) (net.Listener, error) {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var err error
		if cerr := c.Control(func(fd uintptr) { err = syscall.Fchmod(int(fd), 0o600) }); cerr != nil {
			return cerr
		}
		return err
	}}
	return lc.Listen(context.Background(), "unix", path)
}
