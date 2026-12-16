package boxport_test

import (
	"bytes"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/sengirunners/potluck/boxport"
	"github.com/sengirunners/potluck/protocol"
)

// here runs a box's command on this machine.
func here(in io.Reader, out, errout io.Writer, argv ...string) *exec.Cmd {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Stdin, cmd.Stdout = in, out
	return cmd
}

// A program started while a stream's two ends are being made inherits
// neither: a copy in any program but the relay keeps the stream from ending.
func TestStreamPairEndsAreNotInherited(t *testing.T) {
	if _, err := os.Stat("/proc/self/fd"); err != nil {
		t.Skip("lists a child's open files in /proc")
	}
	sockets := func() (int, string) {
		out, err := exec.Command("sh", "-c", "ls -l /proc/$$/fd").Output()
		if err != nil {
			t.Fatal(err)
		}
		return strings.Count(string(out), "socket:"), string(out)
	}
	before, _ := sockets() // what a program started from here has open with no stream made
	stop := make(chan struct{})
	var making sync.WaitGroup
	for i := 0; i < 8; i++ {
		making.Add(1)
		go func() {
			defer making.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				if mine, theirs, err := boxport.StreamPair(); err == nil {
					mine.Close()
					theirs.Close()
				}
			}
		}()
	}
	defer making.Wait()
	defer close(stop)
	for i := 0; i < 400; i++ {
		if n, out := sockets(); n > before {
			t.Fatalf("program %d started with a stream's socket open:\n%s", i+1, out)
		}
	}
}

// streamTo starts a relay to port and answers the caller's end, before its
// ready byte.
func streamTo(t *testing.T, port int) net.Conn {
	t.Helper()
	return streamWith(t, port, here)
}

// streamWith is streamTo with the relay started by command.
func streamWith(t *testing.T, port int, command boxport.Command) net.Conn {
	t.Helper()
	mine, theirs, err := boxport.StreamPair()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mine.Close() })
	err = boxport.Stream(port, theirs, command)
	theirs.Close()
	if err != nil {
		t.Fatal(err)
	}
	return mine
}

func listen(t *testing.T) (net.Listener, int) {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	return l, l.Addr().(*net.TCPAddr).Port
}

// Both directions move at once: the peer writes all it has before it reads,
// more than the kernel holds for the two ends, while the caller is writing.
// The peer's close is the stream's end, after every byte it wrote.
func TestStreamCarriesBothWaysAtOnce(t *testing.T) {
	t.Parallel()
	l, port := listen(t)
	payload := bytes.Repeat([]byte{0, 255, 10, 128, 13, 26, 4}, 3<<20) // 21 MiB, with bytes a text channel would change
	peer := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			peer <- err
			return
		}
		defer c.Close()
		if _, err := c.Write(payload); err != nil {
			peer <- err
			return
		}
		got := make([]byte, len(payload))
		if _, err := io.ReadFull(c, got); err != nil {
			peer <- err
			return
		}
		if !bytes.Equal(got, payload) {
			peer <- io.ErrUnexpectedEOF
			return
		}
		_, err = c.Write([]byte("bye"))
		peer <- err
	}()
	c := streamTo(t, port)
	if err := boxport.StreamReady(c, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(60 * time.Second))
	wrote := make(chan error, 1)
	go func() { _, err := c.Write(payload); wrote <- err }()
	got := make([]byte, len(payload))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("read while writing: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatal("the port's bytes arrived changed")
	}
	if err := <-wrote; err != nil {
		t.Fatalf("write while reading: %v", err)
	}
	if err := <-peer; err != nil {
		t.Fatalf("peer: %v", err)
	}
	rest, err := io.ReadAll(c)
	if err != nil || string(rest) != "bye" {
		t.Fatalf("after the peer closed: read %q, %v; want its last bytes and the end", rest, err)
	}
}

// A port nothing listens on gives no ready byte: the stream just ends.
func TestStreamNotReadyWithoutAListener(t *testing.T) {
	t.Parallel()
	s, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0) // bound and never listening: no other program takes the port
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(s)
	syscall.CloseOnExec(s)
	if err := syscall.Bind(s, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	sa, err := syscall.Getsockname(s)
	if err != nil {
		t.Fatal(err)
	}
	c := streamTo(t, sa.(*syscall.SockaddrInet4).Port)
	if err := boxport.StreamReady(c, 10*time.Second); err == nil {
		t.Fatal("ready with nothing listening")
	}
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	if b, err := io.ReadAll(c); err != nil || len(b) != 0 {
		t.Fatalf("read %q, %v; want the end and no byte", b, err)
	}
}

// slowPeername makes the relay's Perl stop where it asks for the port's peer:
// it makes the file reached, and goes on once the file reset is there.
const slowPeername = `package SlowPeername;
BEGIN {
  *CORE::GLOBAL::getpeername = sub (*) {
    open(my $f, '>', "$ENV{SLOW_DIR}/reached") or die; close $f;
    for (1..1000) { last if -e "$ENV{SLOW_DIR}/reset"; select(undef,undef,undef,0.01) }
    return CORE::getpeername($_[0]);
  };
}
1;
`

// A peer that answers and resets the connection before the relay asks for it
// still gets its bytes to the caller; one that resets without a byte is no
// ready port.
func TestStreamDeliversWhatAPeerSentBeforeItsReset(t *testing.T) {
	t.Parallel()
	for _, sent := range []string{"bye", ""} {
		t.Run("sent "+strconv.Quote(sent), func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "SlowPeername.pm"), []byte(slowPeername), 0o600); err != nil {
				t.Fatal(err)
			}
			l, port := listen(t)
			c := streamWith(t, port, func(in io.Reader, out, errout io.Writer, argv ...string) *exec.Cmd {
				argv = append([]string{argv[0], "-I" + dir, "-MSlowPeername"}, argv[1:]...)
				cmd := here(in, out, errout, argv...)
				cmd.Env = append(os.Environ(), "SLOW_DIR="+dir)
				return cmd
			})
			peer, err := l.Accept()
			if err != nil {
				t.Fatal(err)
			}
			defer peer.Close()
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
				if _, err := os.Stat(filepath.Join(dir, "reached")); err == nil {
					break
				} else if time.Now().After(deadline) {
					t.Fatal("the relay never asked for the port's peer")
				}
			}
			if _, err := io.WriteString(peer, sent); err != nil {
				t.Fatal(err)
			}
			if err := peer.(*net.TCPConn).SetLinger(0); err != nil { // its close resets the connection
				t.Fatal(err)
			}
			peer.Close()
			if err := os.WriteFile(filepath.Join(dir, "reset"), nil, 0o600); err != nil {
				t.Fatal(err)
			}

			if err := boxport.StreamReady(c, 10*time.Second); (err == nil) != (sent != "") {
				t.Fatalf("ready: %v", err)
			}
			_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
			if b, err := io.ReadAll(c); err != nil || string(b) != sent {
				t.Fatalf("read %q, %v; want %q and the end", b, err, sent)
			}
		})
	}
}

// A ready byte that does not come in time is not ready either.
func TestStreamReadyWaitsNoLongerThanAsked(t *testing.T) {
	t.Parallel()
	mine, theirs, err := boxport.StreamPair()
	if err != nil {
		t.Fatal(err)
	}
	defer mine.Close()
	defer theirs.Close()
	start := time.Now()
	if err := boxport.StreamReady(mine, 200*time.Millisecond); err == nil {
		t.Fatal("ready on a silent stream")
	}
	if took := time.Since(start); took > 5*time.Second {
		t.Fatalf("waited %s for 200 ms", took)
	}
	if _, err := theirs.Write([]byte{'0'}); err != nil {
		t.Fatal(err)
	}
	if err := boxport.StreamReady(mine, 5*time.Second); err == nil {
		t.Fatal("ready on a byte that is not the ready byte")
	}
	if _, err := theirs.Write([]byte{protocol.StreamReady}); err != nil {
		t.Fatal(err)
	}
	if err := boxport.StreamReady(mine, 5*time.Second); err != nil {
		t.Fatalf("not ready on the ready byte: %v", err)
	}
}

// What the caller wrote before it ended its side reaches the port, followed
// by the end of the port's input. A port that then stays open and silent is
// let go after about 10 s.
func TestStreamCallerEndDeliversThenCuts(t *testing.T) {
	t.Parallel()
	l, port := listen(t)
	payload := bytes.Repeat([]byte("upload "), 300000)
	peer := make(chan error, 1)
	hold := make(chan struct{})
	defer close(hold)
	go func() {
		c, err := l.Accept()
		if err != nil {
			peer <- err
			return
		}
		defer c.Close()
		got, err := io.ReadAll(c) // to the end of input: the caller's end
		if err == nil && !bytes.Equal(got, payload) {
			err = io.ErrUnexpectedEOF
		}
		peer <- err
		<-hold // open and silent
	}()
	c := streamTo(t, port)
	if err := boxport.StreamReady(c, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := c.(*net.UnixConn).CloseWrite(); err != nil {
		t.Fatal(err)
	}
	if err := <-peer; err != nil {
		t.Fatalf("peer: %v", err)
	}
	start := time.Now()
	_ = c.SetReadDeadline(start.Add(40 * time.Second))
	if b, err := io.ReadAll(c); err != nil || len(b) != 0 {
		t.Fatalf("read %q, %v; want the end", b, err)
	}
	if held := time.Since(start); held < 5*time.Second || held > 30*time.Second {
		t.Fatalf("the relay held a silent port %s after the caller's end; want about 10 s", held)
	}
}

// A caller that closes its end altogether ends the relay as soon as the
// port has something for it.
func TestStreamCallerCloseEndsTheRelay(t *testing.T) {
	t.Parallel()
	l, port := listen(t)
	peer := make(chan error, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			peer <- err
			return
		}
		defer c.Close()
		if _, err := io.ReadAll(c); err != nil {
			peer <- err
			return
		}
		_ = c.SetWriteDeadline(time.Now().Add(8 * time.Second))
		for err == nil { // the relay is gone when the port's writes fail
			time.Sleep(50 * time.Millisecond)
			_, err = c.Write([]byte("late"))
		}
		if os.IsTimeout(err) {
			peer <- err
			return
		}
		peer <- nil
	}()
	c := streamTo(t, port)
	if err := boxport.StreamReady(c, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	c.Close()
	if err := <-peer; err != nil {
		t.Fatalf("the relay was still taking the port's bytes 8 s after the caller closed: %v", err)
	}
}

// The driver's socket is the file descriptor its environment names, and
// nothing else.
func TestStreamSocketIsTheNamedSocket(t *testing.T) {
	for _, v := range []string{"", "x", "0", "2", "-4"} {
		t.Setenv(protocol.StreamFDEnv, v)
		if f, err := boxport.StreamSocket(); err == nil {
			f.Close()
			t.Fatalf("%s=%q gave a socket", protocol.StreamFDEnv, v)
		}
	}
	file, err := syscall.Open(os.DevNull, syscall.O_RDONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(protocol.StreamFDEnv, strconv.Itoa(file))
	if f, err := boxport.StreamSocket(); err == nil {
		f.Close()
		t.Fatal("a file that is no socket was taken")
	}
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer syscall.Close(fds[1])
	if got := boxport.StreamEnv(fds[0]); got != protocol.StreamFDEnv+"="+strconv.Itoa(fds[0]) {
		t.Fatalf("StreamEnv = %q", got)
	}
	t.Setenv(protocol.StreamFDEnv, strconv.Itoa(fds[0]))
	f, err := boxport.StreamSocket()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	// No program started from here inherits it: a copy left open would keep
	// the stream from ending.
	flags, _, errno := syscall.Syscall(syscall.SYS_FCNTL, f.Fd(), syscall.F_GETFD, 0)
	if errno != 0 || flags&syscall.FD_CLOEXEC == 0 {
		t.Fatalf("the socket is inherited by other programs (flags %d, %v)", flags, errno)
	}
}
