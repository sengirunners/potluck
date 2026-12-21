package boxport

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"syscall"
	"time"

	"github.com/sengirunners/potluck/protocol"
)

// A port stream (protocol.VerbStream) is one socket pair. The caller keeps
// one end and gives the driver the other; the driver hands that end to a
// relay it starts inside the box, which outlives the driver's call.

// StreamPair makes a stream's two ends: mine is the caller's, and theirs is
// the one a driver started with StreamEnv(3) and theirs as its first extra
// file is given. The caller closes theirs once the driver has answered.
func StreamPair() (mine net.Conn, theirs *os.File, err error) {
	// No program started meanwhile inherits either end: a start waits for
	// the fork lock, and both ends are closed on exec before it is let go.
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, err
	}
	f := os.NewFile(uintptr(fds[0]), "port stream")
	theirs = os.NewFile(uintptr(fds[1]), "port stream")
	mine, err = net.FileConn(f)
	f.Close() // FileConn holds its own copy
	if err != nil {
		theirs.Close()
		return nil, nil, err
	}
	return mine, theirs, nil
}

// StreamEnv is the environment entry that tells a driver its end of the
// stream is its file descriptor fd.
func StreamEnv(fd int) string { return protocol.StreamFDEnv + "=" + strconv.Itoa(fd) }

// StreamSocket is the driver's end of the stream its caller gave it. No
// program the driver starts after this call inherits it, but the one it is
// handed to: a copy left open anywhere else would keep the stream from
// ending. So a driver calls it before it starts anything, and once: the
// variable is the driver's alone, and is gone after.
func StreamSocket() (*os.File, error) {
	fd, err := strconv.Atoi(os.Getenv(protocol.StreamFDEnv))
	os.Unsetenv(protocol.StreamFDEnv)
	if err != nil || fd < 3 {
		return nil, fmt.Errorf("%s names no file descriptor", protocol.StreamFDEnv)
	}
	syscall.CloseOnExec(fd)
	f := os.NewFile(uintptr(fd), "port stream")
	if st, err := f.Stat(); err != nil || st.Mode()&os.ModeSocket == 0 {
		f.Close()
		return nil, fmt.Errorf("%s names file descriptor %d, which is not a socket", protocol.StreamFDEnv, fd)
	}
	return f, nil
}

// errNoPort is a stream that ended before its ready byte.
var errNoPort = errors.New("sandbox port is unavailable")

// StreamReady waits, for within at most, until the driver's side of c says
// it is connected to the port (protocol.StreamReady).
func StreamReady(c net.Conn, within time.Duration) error {
	_ = c.SetReadDeadline(time.Now().Add(within))
	defer c.SetReadDeadline(time.Time{})
	b := make([]byte, 1)
	if n, _ := c.Read(b); n != 1 || b[0] != protocol.StreamReady {
		return errNoPort
	}
	return nil
}

// Stream starts the relay between sock and the box's own port, and returns
// when it runs: command runs argv inside the box with its input and output
// on the files it is given. The relay is no part of the driver's process
// group, so it lives on after the driver's call; it ends when either end of
// the stream does, or the box.
func Stream(port int, sock *os.File, command Command) error {
	cmd := command(sock, sock, nil, "perl", "-e", streamScript, strconv.Itoa(port))
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{}
	}
	cmd.SysProcAttr.Setsid, cmd.SysProcAttr.Setpgid = true, false
	if err := cmd.Start(); err != nil {
		return err
	}
	return cmd.Process.Release()
}

// streamScript is the relay inside the box: its input and output are the
// stream, argument 1 the port. It gives the port 20 s to take its connection
// and writes the ready byte once it has (Perl's timed connect says yes on
// macOS to one that timed out, so it asks for the peer). A peer that sent
// bytes and reset the connection at once is gone by then, but its bytes can
// still be read: those make the port ready too, and follow the ready byte.
// That read never waits, as a connection that timed out has none. The relay
// then carries each direction in a process of its own, so one that stands
// still does not hold the other. When the stream's input ends, what it carried
// is the port's, the port is told no more comes, and the port's peer has 10 s
// to end its side. Perl runs a signal's handler only between its own steps,
// so the signal of that end (the carrying process's exit) can come just as
// the relay starts a wait on the port and stay unhandled for as long as the
// wait lasts: the relay waits on the port at most a second at a time, so the
// 10 s start within a second of the end. When the peer ends, the relay does.
// The process that carries the input ends too once the other is gone. A peer
// that stopped reading while the caller's bytes wait for it holds the relay
// until it reads again, ends its side or the box ends: the end of the input
// is behind those bytes.
const streamScript = `
use strict; use warnings; use IO::Socket::INET; use IO::Select;
my $s = IO::Socket::INET->new(PeerAddr=>'127.0.0.1', PeerPort=>$ARGV[0], Proto=>'tcp', Timeout=>20) or exit 1;
my $first = "";
if (!defined getpeername($s)) { $s->blocking(0); sysread($s,$first,65536) or exit 1; $s->blocking(1) }
binmode(STDIN); binmode(STDOUT);
sub put { my($fh,$b)=@_; my $o=0; my $n=length $b; while($o<$n){ my $w=syswrite($fh,$b,$n-$o,$o); if(!defined $w){ next if $!{EINTR}; return 0 } $o+=$w } 1 }
put(\*STDOUT,"1$first") or exit 1;
my $me = $$;
$SIG{CHLD} = sub { alarm 10 };
my $pid = fork(); exit 1 unless defined $pid;
if (!$pid) {
  $SIG{CHLD} = 'DEFAULT';
  my $sel = IO::Select->new(\*STDIN);
  while (1) {
    unless ($sel->can_read(5)) { exit 0 if getppid()!=$me; next }
    my $n = sysread(STDIN, my $b, 65536); last unless $n;
    put($s,$b) or exit 1;
  }
  shutdown($s,1); exit 0;
}
my $port = IO::Select->new($s);
while (1) { next unless $port->can_read(1); my $n = sysread($s, my $b, 65536); if(!defined $n){ next if $!{EINTR}; last } last unless $n; put(\*STDOUT,$b) or last }
kill 'KILL', $pid; waitpid($pid,0); exit 0;
`
