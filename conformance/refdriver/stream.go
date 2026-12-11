package refdriver

// A box's port streams (SPEC 20 "Sandbox port streams"): the stream verb
// over boxport, with a Bug switch for each way a driver can get it wrong.
// The box's ports are this machine's loopback ports, and the relay is a
// program of this machine; it ends when the port's peer does, which a box's
// end kills with the box's other processes.

import (
	"encoding/json"
	"io"
	"os/exec"
	"syscall"

	"github.com/sengirunners/potluck/boxport"
	"github.com/sengirunners/potluck/protocol"
)

// brokenRelays are the relays of the bugs that carry a stream wrongly; each
// takes the place of boxport's own.
var brokenRelays = map[string]string{
	// Carries only the direction that has bytes first.
	"stream-half-duplex": `use strict;use warnings;use IO::Socket::INET;use IO::Select;my$s=IO::Socket::INET->new(PeerAddr=>'127.0.0.1',PeerPort=>$ARGV[0],Proto=>'tcp') or exit 1;binmode(STDIN);binmode(STDOUT);syswrite(STDOUT,"1");my@r=IO::Select->new(\*STDIN,$s)->can_read;my($from,$to)=fileno($r[0])==fileno(STDIN)?(\*STDIN,$s):($s,\*STDOUT);while(1){my$n=sysread($from,my$b,65536);last unless$n;my$o=0;while($o<$n){my$w=syswrite($to,$b,$n-$o,$o);exit 1 unless$w;$o+=$w}}`,
	// Never tells the port that the caller's end closed.
	"stream-keeps-port": `use strict;use warnings;use IO::Socket::INET;my$s=IO::Socket::INET->new(PeerAddr=>'127.0.0.1',PeerPort=>$ARGV[0],Proto=>'tcp') or exit 1;binmode(STDIN);binmode(STDOUT);syswrite(STDOUT,"1");my$pid=fork();exit 1 unless defined$pid;my($from,$to)=$pid?($s,\*STDOUT):(\*STDIN,$s);while(1){my$n=sysread($from,my$b,65536);last unless$n;my$o=0;while($o<$n){my$w=syswrite($to,$b,$n-$o,$o);exit 1 unless$w;$o+=$w}}if(!$pid){sleep 40;exit 0}kill 'KILL',$pid;`,
	// Tells the port that the caller's end closed, and then stays for as long as the port does.
	"stream-stays": `use strict;use warnings;use IO::Socket::INET;my$s=IO::Socket::INET->new(PeerAddr=>'127.0.0.1',PeerPort=>$ARGV[0],Proto=>'tcp') or exit 1;binmode(STDIN);binmode(STDOUT);syswrite(STDOUT,"1");my$pid=fork();exit 1 unless defined$pid;my($from,$to)=$pid?($s,\*STDOUT):(\*STDIN,$s);while(1){my$n=sysread($from,my$b,65536);last unless$n;my$o=0;while($o<$n){my$w=syswrite($to,$b,$n-$o,$o);exit 1 unless$w;$o+=$w}}if(!$pid){shutdown($s,1);exit 0}kill 'KILL',$pid;`,
	// Says ready before it has the port.
	"stream-ready-early": `use strict;use warnings;use IO::Socket::INET;binmode(STDOUT);syswrite(STDOUT,"1");my$s=IO::Socket::INET->new(PeerAddr=>'127.0.0.1',PeerPort=>$ARGV[0],Proto=>'tcp') or exit 1;`,
}

func (d *drv) stream(req request) (any, error) {
	var a protocol.StreamRequest
	if json.Unmarshal(req.Args, &a) != nil || a.Port < 1 || a.Port > 65535 {
		if d.is("stream-any-port") {
			return struct{}{}, nil
		}
		return nil, refuse("bad_request", "stream needs a port in 1..65535")
	}
	sock, err := boxport.StreamSocket()
	if err != nil {
		if d.is("stream-no-socket") {
			return struct{}{}, nil
		}
		return nil, refuse("bad_request", "stream needs its caller's socket: %v", err)
	}
	defer sock.Close()
	if _, err := d.readyBox(req.ID); err != nil {
		if d.is("stream-after-release") {
			return struct{}{}, nil
		}
		return nil, err
	}
	if d.is("stream-socket-leaked") { // a program that is no part of the box keeps a copy of the socket
		leak := exec.Command("sleep", "40")
		leak.Stdin, leak.SysProcAttr = sock, &syscall.SysProcAttr{Setsid: true}
		if err := leak.Start(); err != nil {
			return nil, err
		}
		_ = leak.Process.Release()
	}
	err = boxport.Stream(a.Port, sock, func(in io.Reader, out, _ io.Writer, argv ...string) *exec.Cmd {
		if relay, ok := brokenRelays[d.bug]; ok {
			argv[2] = relay // perl -e <relay> <port>
		}
		cmd := exec.Command(argv[0], argv[1:]...)
		cmd.Stdin, cmd.Stdout = in, out
		return cmd
	})
	if err != nil {
		return nil, refuse("unavailable", "sandbox port stream failed: %v", err)
	}
	return struct{}{}, nil
}
