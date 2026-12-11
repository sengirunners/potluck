package conformance

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"time"

	"github.com/sengirunners/potluck/boxport"
	"github.com/sengirunners/potluck/protocol"
)

// A box's port streams (SPEC 20 "Sandbox port streams"): the stream verb,
// called as the daemon calls it, with one end of a socket pair as the
// driver's file descriptor 3.

const (
	streamArguments = "stream refuses invalid ports and a call without a socket"
	streamDuplex    = "stream carries binary data both ways at once, and the port sees the caller's end"
	streamReady     = "stream says ready only once the port took the connection"
	streamLetGo     = "stream ends after its caller's end, though the port stays open"
	streamBox       = "stream ends when its box does"
	streamLease     = "stream refuses an ended lease"

	// streamStep is how long one step of a stream may stand still: a page to
	// arrive, a ready byte, an end to show.
	streamStep = 15 * time.Second
	// streamPages is how many 64 KiB pages the exchange carries each way: more
	// than two ends' kernel queues hold, so a relay that carries one direction
	// at a time stops.
	streamPages = 256
)

// streamPeer listens, prints its port, and takes one connection. It reads a
// seed byte, writes streamPages pages before it reads one, then reads the
// same pages back up to the connection's end.
const streamPeer = `use strict;use warnings;use IO::Socket::INET;$|=1;my$l=IO::Socket::INET->new(LocalAddr=>'127.0.0.1',LocalPort=>0,Listen=>1,Proto=>'tcp') or die;print $l->sockport."\n";my$c=$l->accept() or die;alarm 100;my$seed='';sysread($c,$seed,1)==1&&$seed eq'S' or die;print "seed-read\n";my$b=pack('C*',0,255,128,42)x16384;for(1..256){my$o=0;while($o<length$b){my$n=syswrite($c,$b,length($b)-$o,$o);die unless$n;$o+=$n}}my$bb=$b.$b;my$got=0;while(1){my$n=sysread($c,my$p,65536);die unless defined$n;last unless$n;die 'changed upload' unless$p eq substr($bb,$got%4,$n);$got+=$n}die 'short upload' unless$got==256*65536;print "upload-ok\n";`

// streamNoListener holds a port nothing listens on: bound, so no other
// program of the box takes it, and never listening.
const streamNoListener = `use strict;use warnings;use Socket;$|=1;socket(my$s,AF_INET,SOCK_STREAM,0) or die;bind($s,sockaddr_in(0,INADDR_LOOPBACK)) or die;my($p)=sockaddr_in(getsockname($s));print "$p\n";sleep 100;`

// streamHolder takes one connection, greets it, and keeps it open.
const streamHolder = `use strict;use warnings;use IO::Socket::INET;$|=1;my$l=IO::Socket::INET->new(LocalAddr=>'127.0.0.1',LocalPort=>0,Listen=>1,Proto=>'tcp') or die;print $l->sockport."\n";my$c=$l->accept() or die;syswrite($c,"held\n");sleep 100;`

// streamCall sends one stream call. sock, when not nil, is the driver's end
// of the stream, given as the daemon gives it.
func (r *run) streamCall(h string, port int, sock *os.File) (*protocol.Error, error) {
	raw, _ := json.Marshal(protocol.StreamRequest{Port: port})
	env := r.env
	if sock != nil {
		env = append(slices.Clone(r.env), boxport.StreamEnv(3))
	}
	stdout, exit, err := r.exchangeWith(protocol.VerbStream, envelope(protocol.VerbStream, h, raw, r.cfg), env, sock)
	if err != nil {
		return nil, err
	}
	return decode(protocol.VerbStream, stdout, exit, nil)
}

// streamStart sends a stream call with a new socket pair and answers the
// caller's end, which the caller closes. The driver's end is closed here, so
// the stream ends when the driver's side lets go of it.
func (r *run) streamStart(h string, port int) (net.Conn, *protocol.Error, error) {
	mine, theirs, err := boxport.StreamPair()
	if err != nil {
		return nil, nil, err
	}
	e, err := r.streamCall(h, port, theirs)
	theirs.Close()
	return mine, e, err
}

// streamOpen is a stream to port that said ready.
func (r *run) streamOpen(h string, port int) (net.Conn, error) {
	conn, e, err := r.streamStart(h, port)
	if err == nil {
		if err = must(e, nil); err == nil {
			if err = boxport.StreamReady(conn, 2*streamStep); err != nil {
				err = fmt.Errorf("no ready byte from a listening port: %w", err)
			}
		}
	}
	if err != nil {
		if conn != nil {
			conn.Close()
		}
		return nil, err
	}
	return conn, nil
}

// streamEnded reads conn's end: no byte more, and the end within streamStep.
func streamEnded(conn net.Conn) error { return streamEndedWithin(conn, streamStep) }

// streamEndedWithin reads conn's end: no byte more, and the end within d.
func streamEndedWithin(conn net.Conn, d time.Duration) error {
	_ = conn.SetReadDeadline(time.Now().Add(d))
	b := make([]byte, 64)
	switch n, err := conn.Read(b); {
	case n > 0:
		return fmt.Errorf("sent %q", b[:n])
	case errors.Is(err, os.ErrDeadlineExceeded):
		return fmt.Errorf("still open after %s", d)
	case err != io.EOF:
		return fmt.Errorf("broke off: %v", err)
	}
	return nil
}

func (r *run) streams() {
	if !r.has(protocol.VerbStream) {
		r.skip("port streams", "describe lists no stream verb")
		return
	}
	h, err := r.acquireAny(r.longTTL())
	if err != nil {
		r.add(streamArguments, err)
		return
	}
	defer r.endHeld(h)
	r.add(streamArguments, r.streamRefusals(h.Handle))
	if !r.has(verbSpawn) || !r.has(verbOutput) {
		for _, name := range []string{streamDuplex, streamReady, streamLetGo, streamBox} {
			r.skip(name, "probe needs spawn and output")
		}
	} else {
		r.add(streamDuplex, r.streamExchange(h.Handle))
		r.add(streamReady, r.streamUnanswered(h.Handle))
		r.add(streamLetGo, r.streamLeftOpen(h.Handle))
		held, err := r.streamHeld(h.Handle)
		if err == nil {
			defer held.Close()
		}
		r.endHeld(h)
		if err == nil {
			if err = streamEnded(held); err != nil {
				err = fmt.Errorf("after its box ended the stream %w", err)
			}
		}
		r.add(streamBox, err)
	}
	r.endHeld(h)
	conn, e, err := r.streamStart(h.Handle, 1)
	if conn != nil {
		conn.Close()
	}
	r.add(streamLease, wantCode(e, err, protocol.CodeConflict))
}

// streamHeld is a stream to a new port of h whose program greets and then
// keeps the connection open and silent, with the greeting read.
func (r *run) streamHeld(h string) (net.Conn, error) {
	_, port, _, err := r.portProbe(h, streamHolder, 120)
	if err != nil {
		return nil, err
	}
	conn, err := r.streamOpen(h, port)
	if err != nil {
		return nil, err
	}
	_ = conn.SetReadDeadline(time.Now().Add(streamStep))
	if greeting := make([]byte, 5); !readsAll(conn, greeting) || string(greeting) != "held\n" {
		conn.Close()
		return nil, fmt.Errorf("the port's greeting did not arrive")
	}
	return conn, nil
}

// streamLeftOpen ends the caller's side of a stream whose port stays open
// and silent, as a caller does that still reads: the stream ends all the
// same, within two steps (SPEC 20 gives the port's peer 10 s).
func (r *run) streamLeftOpen(h string) error {
	conn, err := r.streamHeld(h)
	if err != nil {
		return err
	}
	defer conn.Close()
	half, ok := conn.(interface{ CloseWrite() error })
	if !ok {
		return fmt.Errorf("the stream's end cannot be closed one way")
	}
	if err := half.CloseWrite(); err != nil {
		return err
	}
	if err := streamEndedWithin(conn, 2*streamStep); err != nil {
		return fmt.Errorf("after its caller's end, with the port left open, the stream %w", err)
	}
	return nil
}

func readsAll(c net.Conn, b []byte) bool {
	_, err := io.ReadFull(c, b)
	return err == nil
}

func (r *run) streamRefusals(h string) error {
	for _, port := range []int{0, -1, 65536} {
		conn, e, err := r.streamStart(h, port)
		if conn != nil {
			conn.Close()
		}
		if err := wantCode(e, err, protocol.CodeBadRequest); err != nil {
			return fmt.Errorf("port %d: %w", port, err)
		}
	}
	e, err := r.streamCall(h, 1, nil)
	if err := wantCode(e, err, protocol.CodeBadRequest); err != nil {
		return fmt.Errorf("without a socket: %w", err)
	}
	return nil
}

// streamExchange sends and receives streamPages pages at the same time, the
// peer writing all of its own before it reads one, then closes its end: the
// peer must read the end after exactly what was sent.
func (r *run) streamExchange(h string) error {
	pid, port, next, err := r.portProbe(h, streamPeer, 120)
	if err != nil {
		return err
	}
	conn, err := r.streamOpen(h, port)
	if err != nil {
		return err
	}
	defer conn.Close()
	if _, err := conn.Write([]byte("S")); err != nil {
		return err
	}
	if _, _, err := r.waitStdout(h, pid, next, "seed-read\n", streamStep); err != nil {
		return fmt.Errorf("port peer did not read the seed: %w", err)
	}
	page := bytes.Repeat([]byte{0, 255, 128, 42}, 16384)
	written := make(chan error, 1)
	go func() {
		var err error
		for i := 0; i < streamPages && err == nil; i++ {
			_, err = conn.Write(page)
		}
		written <- err
	}()
	got := make([]byte, len(page))
	var readErr error
	for i := 0; i < streamPages && readErr == nil; i++ {
		_ = conn.SetReadDeadline(time.Now().Add(streamStep))
		if _, readErr = io.ReadFull(conn, got); readErr == nil && !bytes.Equal(got, page) {
			readErr = fmt.Errorf("page %d arrived changed", i)
		}
	}
	if readErr != nil {
		conn.Close() // frees the writer
		<-written
		return fmt.Errorf("reading the port while writing to it: %w", readErr)
	}
	if err := <-written; err != nil {
		return fmt.Errorf("writing to the port while reading it: %w", err)
	}
	conn.Close()
	ended, err := r.waitEnd(h, pid, streamStep)
	switch {
	case err != nil:
		return fmt.Errorf("port peer did not see the stream end after the caller closed it: %w", err)
	case ended.Exit == nil || *ended.Exit != 0:
		return fmt.Errorf("port peer rejected what it was sent")
	}
	return nil
}

// streamUnanswered asks for a stream to a port nothing listens on. The call
// may answer unavailable; one that answers ok ends the stream without a
// ready byte.
func (r *run) streamUnanswered(h string) error {
	_, port, _, err := r.portProbe(h, streamNoListener, 120)
	if err != nil {
		return err
	}
	conn, e, err := r.streamStart(h, port)
	if conn != nil {
		defer conn.Close()
	}
	switch {
	case err != nil:
		return err
	case e != nil && e.Code == protocol.CodeUnavailable:
		return nil
	case e != nil:
		return fmt.Errorf("a port nothing listens on: answered %s (%s), want ok or %s", e.Code, e.Message, protocol.CodeUnavailable)
	}
	if err := streamEnded(conn); err != nil {
		return fmt.Errorf("with nothing listening on the port the stream %w", err)
	}
	return nil
}
