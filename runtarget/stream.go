package runtarget

import (
	"fmt"
	"io"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sengirunners/potluck/boxport"
	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/protocol"
)

// A port stream is one connection from a sandbox's holder to a TCP port
// inside the sandbox (protocol.VerbStream): the request's own connection,
// after an HTTP Upgrade, carries the port's bytes both ways. It is what the
// port channel is (port_sessions.go) without a call per page. A binding
// another machine serves, a driver without the verb and a connection that
// cannot be taken over answer not_implemented, and the caller uses port
// calls.

const (
	// streamCheck is how often a stream's caller is checked again. The checks
	// are the ones its opening passed: who the caller is, then holder,
	// binding, lease and deadline. A stream ends at the first that fails.
	streamCheck = 5 * time.Second
	// streamReadyWait is how long the box is given to connect to the port:
	// a napping box wakes first.
	streamReadyWait = 30 * time.Second
	// streamsPerBox is how many streams one sandbox may have. Each is a
	// process on this machine and a relay in the box, and keeps a napping
	// box awake.
	streamsPerBox = 32
	// streamsPerDaemon is how many streams this daemon has at most, for every
	// sandbox together.
	streamsPerDaemon = 1024
	// streamLeaveWait is how long the end of a stream waits for the box's
	// side to be gone before it goes on without it: a relay that had nothing
	// to carry is gone by then, so a stream that is refused has no place
	// left when its caller reads the refusal.
	streamLeaveWait = 20 * time.Millisecond
)

// portStreams counts the streams that hold a place: each sandbox's, and all
// of them. A stream holds its place until the box's side of it is gone: the
// relay in the box, and what runs it on this machine, count for as long as
// they live, whether the caller's side is still there or not.
type portStreams struct {
	mu    sync.Mutex
	open  map[string]int // project, a zero byte, handle
	all   int
	check time.Duration // streamCheck when 0
	most  int           // streamsPerDaemon when 0
}

// checkEvery is how often an open stream's caller is checked again.
func (p *portStreams) checkEvery() time.Duration {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.check > 0 {
		return p.check
	}
	return streamCheck
}

// streamPlace is one stream's place in the counts. It is given back once,
// however often that is asked for.
type streamPlace struct {
	of   *portStreams
	key  string
	back sync.Once
}

// take gives key's sandbox a place, or says which limit is reached.
func (p *portStreams) take(key string) (*streamPlace, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	most := streamsPerDaemon
	if p.most > 0 {
		most = p.most
	}
	switch {
	case p.open[key] >= streamsPerBox:
		return nil, api.Errorf(api.CodeUnavailable, "the sandbox has %d port streams open or ending, the most one may", streamsPerBox)
	case p.all >= most:
		return nil, api.Errorf(api.CodeUnavailable, "this machine has %d port streams open or ending, the most it carries", most)
	}
	if p.open == nil {
		p.open = map[string]int{}
	}
	p.open[key]++
	p.all++
	return &streamPlace{of: p, key: key}, nil
}

func (pl *streamPlace) done() {
	pl.back.Do(func() {
		p := pl.of
		p.mu.Lock()
		defer p.mu.Unlock()
		p.all--
		if p.open[pl.key]--; p.open[pl.key] <= 0 {
			delete(p.open, pl.key)
		}
	})
}

// leave ends this machine's side of the stream and gives the place back once
// the box's side is gone: box, when not nil, is told no more comes and read
// to its end, which is when the last program that holds the other end has
// ended. reading, when not nil, is a read of box still under way, which is
// waited for first.
func (pl *streamPlace) leave(box net.Conn, reading <-chan error) {
	if box == nil {
		pl.done()
		return
	}
	if half, ok := box.(interface{ CloseWrite() error }); !ok || half.CloseWrite() != nil {
		box.Close() // no way to wait for the other end
		pl.done()
		return
	}
	gone := make(chan struct{})
	go func() {
		defer close(gone)
		defer pl.done()
		defer box.Close()
		if reading != nil {
			<-reading
		}
		_ = box.SetReadDeadline(time.Time{})
		_, _ = io.Copy(io.Discard, box)
	}()
	select {
	case <-gone:
	case <-time.After(streamLeaveWait):
	}
}

// asNow is r with its caller worked out again, as a new request with the
// same credential would be: a token that expired or was revoked, an identity
// that was removed and a grant that was taken away since r was let in are
// refused here, or by the checks its answer is given to.
func (s *Service) asNow(r *http.Request) (*http.Request, error) {
	ctx := s.d.Authenticate(r)
	if err := core.AuthErr(ctx); err != nil {
		return nil, err
	}
	if core.SubjectOf(ctx) == nil {
		return nil, api.Errorf(api.CodeUnauthenticated, "no caller")
	}
	return r.WithContext(ctx), nil
}

func (s *Service) stream(w http.ResponseWriter, r *http.Request) {
	if !hijackable(w) { // said before the box is asked for anything
		api.WriteError(w, api.Errorf(api.CodeNotImplemented, "this connection carries no port stream"))
		return
	}
	conn, err := s.openStream(r)
	if err != nil {
		api.WriteError(w, s.daemonFault(r, err))
		return
	}
	defer conn.place.leave(conn.box, nil)
	client, buf, err := http.NewResponseController(w).Hijack()
	if err != nil {
		api.WriteError(w, api.Errorf(api.CodeNotImplemented, "this connection carries no port stream: %v", err))
		return
	}
	defer client.Close()
	_ = client.SetDeadline(time.Time{}) // the server's limits were the request's, not the stream's
	// The answer is written by hand: the connection is the stream's from here.
	h := w.Header()
	h.Set("Connection", "Upgrade")
	h.Set("Upgrade", computeapi.PortStreamProtocol)
	fmt.Fprintf(buf, "HTTP/1.1 101 Switching Protocols\r\n")
	_ = h.Write(buf)
	fmt.Fprintf(buf, "\r\n")
	if buf.Flush() != nil {
		return
	}
	ended := make(chan struct{}, 2)
	go func() { _, _ = io.Copy(conn.box, buf); ended <- struct{}{} }() // buf first: it may hold what the caller sent ahead
	go func() { _, _ = io.Copy(client, conn.box); ended <- struct{}{} }()
	check := time.NewTicker(s.streams.checkEvery())
	defer check.Stop()
	for {
		select {
		case <-ended: // either end's: the caller's connection closes, and the box is told no more comes
			return
		case <-check.C:
			now, err := s.asNow(r)
			if err == nil {
				_, _, _, err = s.portLease(now, conn.lease)
			}
			if err != nil {
				return
			}
		}
	}
}

// hijackable reports whether w's connection can be taken over, by the rule
// http.ResponseController follows.
func hijackable(w http.ResponseWriter) bool {
	for {
		switch t := w.(type) {
		case http.Hijacker:
			return true
		case interface{ Unwrap() http.ResponseWriter }:
			w = t.Unwrap()
		default:
			return false
		}
	}
}

// boxStream is a stream to the port the path names, connected: its
// sandbox's holder asked, and the box has said the port took it.
type boxStream struct {
	box   net.Conn
	place *streamPlace
	lease string
}

// openStream makes r's stream, or refuses it. A stream that took a place and
// is refused after gives it back as an ended one does.
func (s *Service) openStream(r *http.Request) (opened *boxStream, err error) {
	port, err := strconv.Atoi(r.PathValue("port"))
	if err != nil || port < 1 || port > 65535 {
		return nil, api.Errorf(api.CodeBadRequest, "a port stream needs a port in 1..65535")
	}
	if !strings.EqualFold(r.Header.Get("Upgrade"), computeapi.PortStreamProtocol) {
		return nil, api.Errorf(api.CodeNotImplemented, "a port stream is asked for with Upgrade: %s", computeapi.PortStreamProtocol)
	}
	project, b, rw, err := s.portLease(r, "")
	if err != nil {
		return nil, err
	}
	if b.Host != "" {
		return nil, api.Errorf(api.CodeNotImplemented, "%s is served by %s: a port stream is not carried between machines", b.Name, b.Host)
	}
	place, err := s.streams.take(project + "\x00" + rw.Handle)
	if err != nil {
		return nil, err
	}
	var (
		mine    net.Conn
		reading chan error
	)
	defer func() {
		if opened == nil { // refused, or a panic on the way here
			place.leave(mine, reading)
		}
	}()
	mine, theirs, err := boxport.StreamPair()
	if err != nil {
		return nil, err
	}
	defer theirs.Close() // whatever happens: a copy kept here would stand for a relay that is not there
	err = s.callHere(r.Context(), b, protocol.VerbStream, rw.Handle, protocol.StreamRequest{Port: port}, nil, verbLimit, theirs)
	theirs.Close() // the box's relay holds the only other copy
	if err != nil {
		return nil, err
	}
	reading = make(chan error, 1)
	go func() { reading <- boxport.StreamReady(mine, streamReadyWait) }()
	select {
	case err = <-reading:
		reading = nil
	case <-r.Context().Done(): // a caller that left does not wait for the box
		return nil, r.Context().Err()
	}
	if err != nil {
		return nil, api.Errorf(api.CodeUnavailable, "sandbox %s: no connection to port %d: nothing listens there, or the sandbox ran no relay", sandboxID(rw.Handle), port)
	}
	return &boxStream{box: mine, place: place, lease: capFrom(rw)}, nil
}
