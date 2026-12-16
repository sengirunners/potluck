package runtarget_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/conformance/refdriver"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/kit/server"
	"github.com/sengirunners/potluck/runtarget"
	"github.com/sengirunners/potluck/wiring"
)

// streamRig is a daemon with one box binding, "box", on a reference driver,
// whose boxes' ports are this machine's loopback ports. Its members call it
// over a real connection, which a port stream takes over.
type streamRig struct {
	ctx     context.Context
	svc     *runtarget.Service
	owner   *client.Client // the machine's owner, called in-process
	url     string         // where the members' daemon listens
	socket  string         // where the same daemon listens as its socket does: every caller is the machine's owner
	handler http.Handler   // the same daemon, for a call made in-process
}

func newStreamRig(t *testing.T) *streamRig { t.Helper(); return newStreamRigBug(t, "") }

// newStreamRigBug is newStreamRig over a reference driver with bug switched on.
func newStreamRigBug(t *testing.T, bug string) *streamRig {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	cfg, err := config.LoadFrom(home)
	if err != nil {
		t.Fatal(err)
	}
	cfg.Human, cfg.Machine = "judy", "mini"
	dm, err := server.New(context.Background(), cfg, nil, wiring.Compute)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { dm.Close() })
	fix, _ := filepath.EvalSymlinks(t.TempDir())
	state := filepath.Join(fix, "state")
	driver, err := refdriver.Install(fix, state, bug)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { refdriver.KillAll(state) })
	rig := &streamRig{ctx: context.Background(), owner: client.WithHandler(dm.SocketHandler())}
	for _, m := range dm.Modules() {
		if s, ok := m.(*runtarget.Service); ok {
			s.SetLookPath(func(string) (string, error) { return driver, nil })
			rig.svc = s
		}
	}
	rig.owner.Project, rig.owner.ProjectFrom = "acme", "flag"
	if _, err := rig.owner.CreateProject(rig.ctx, api.NewProjectRequest{Slug: "acme"}); err != nil {
		t.Fatal(err)
	}
	if _, err := computeclient.BindRunTarget(rig.ctx, rig.owner, computeapi.BindRunTargetRequest{Target: computeapi.RunTarget{Name: "box", Driver: "ref", Kind: "box", Isolation: "ephemeral", Images: []string{refPin}}}); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(dm.Handler)
	t.Cleanup(srv.Close)
	sock := httptest.NewServer(dm.SocketHandler())
	t.Cleanup(sock.Close)
	rig.url, rig.socket, rig.handler = srv.URL, sock.URL, dm.Handler
	return rig
}

// member is a new member of the project and its token.
func (rig *streamRig) member(t *testing.T, as string) (*client.Client, api.MintTokenResponse) {
	t.Helper()
	return rig.memberFor(t, as, 0)
}

// memberFor is member whose token ends after ttl seconds (0: never).
func (rig *streamRig) memberFor(t *testing.T, as string, ttl int64) (*client.Client, api.MintTokenResponse) {
	t.Helper()
	tok, err := rig.owner.MintToken(rig.ctx, api.MintTokenRequest{As: as, Project: "acme", Role: "member", TTLSeconds: ttl})
	if err != nil {
		t.Fatal(err)
	}
	tr := &http.Transport{}
	t.Cleanup(tr.CloseIdleConnections)
	c := client.NewRemote(rig.url, &http.Client{Transport: tr})
	c.Token, c.Project, c.ProjectFrom = tok.Secret, "acme", "flag"
	return c, tok
}

// box is a new box of c's and its id.
func (rig *streamRig) box(t *testing.T, c *client.Client, request string, ttl int) string {
	t.Helper()
	h, err := computeclient.AcquireRunTarget(rig.ctx, c, "box", computeapi.AcquireRunTargetRequest{RequestID: request, TTLS: ttl})
	if err != nil {
		t.Fatal(err)
	}
	return idOf(h.Handle)
}

func streamPath(id string, port int) string {
	return "/v0/run_targets/box/handles/" + id + "/port/" + strconv.Itoa(port)
}

// isStream reports whether c is a port stream, not a connection of port
// calls: a stream has no deadlines.
func isStream(c net.Conn) bool { return errors.Is(c.SetDeadline(time.Time{}), errors.ErrUnsupported) }

// serve listens on a loopback port and gives each connection to each.
func serve(t *testing.T, each func(net.Conn)) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() { defer c.Close(); each(c) }()
		}
	}()
	return l.Addr().(*net.TCPAddr).Port
}

func echo(c net.Conn) { _, _ = io.Copy(c, c) }

// hold keeps every connection open until the test ends.
func hold(t *testing.T) func(net.Conn) {
	done := make(chan struct{})
	t.Cleanup(func() { close(done) })
	return func(net.Conn) { <-done }
}

// endsWithin reads c's end: it comes within d, with no byte before it.
func endsWithin(c io.Reader, d time.Duration) error {
	got := make(chan error, 1)
	go func() {
		n, err := c.Read(make([]byte, 16))
		if n > 0 {
			err = errors.New("the stream sent bytes")
		} else if err == nil {
			err = errors.New("an empty read")
		}
		got <- err
	}()
	select {
	case err := <-got:
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) {
			return nil
		}
		return err
	case <-time.After(d):
		return errors.New("still open after " + d.String())
	}
}

// roundTrip sends b through c, whose port echoes, and reads it back while it
// is being sent.
func roundTrip(t *testing.T, c net.Conn, b []byte) {
	t.Helper()
	wrote := make(chan error, 1)
	go func() { _, err := c.Write(b); wrote <- err }()
	got := make([]byte, len(b))
	if _, err := io.ReadFull(c, got); err != nil {
		t.Fatalf("read: %v", err)
	}
	if err := <-wrote; err != nil {
		t.Fatalf("write: %v", err)
	}
	if !bytes.Equal(got, b) {
		t.Fatal("the bytes came back changed")
	}
}

// A sandbox's holder gets one connection to a port of its sandbox, and
// nobody else does; the port's own bytes move both ways on it for as long as
// the lease stands.
func TestPortStream(t *testing.T) {
	rig := newStreamRig(t)
	rig.svc.SetStreamCheck(100 * time.Millisecond)
	ana, anaToken := rig.member(t, "ana")
	bo, _ := rig.member(t, "bo")
	id := rig.box(t, ana, "streams", 120)
	port := serve(t, echo)

	if _, err := bo.Upgrade(rig.ctx, streamPath(id, port), computeapi.PortStreamProtocol); code(err) != api.CodeForbidden {
		t.Fatalf("another member's stream to the box: %v, want forbidden", err)
	}
	if c, err := computeclient.DialRunTargetPort(rig.ctx, bo, "box", id, port); err == nil {
		c.Close()
		t.Fatal("another member dialed the box's port")
	}
	for _, p := range []int{0, 65536} {
		if _, err := ana.Upgrade(rig.ctx, streamPath(id, p), computeapi.PortStreamProtocol); code(err) != api.CodeBadRequest {
			t.Fatalf("port %d: %v, want bad_request", p, err)
		}
	}
	if err := ana.Do(rig.ctx, "GET", streamPath(id, port), nil, nil); code(err) != api.CodeNotImplemented {
		t.Fatalf("asked without Upgrade: %v, want not_implemented", err)
	}
	if _, err := ana.Upgrade(rig.ctx, streamPath(id, port), "something-else"); code(err) != api.CodeNotImplemented {
		t.Fatalf("asked with another protocol: %v, want not_implemented", err)
	}

	c, err := computeclient.DialRunTargetPort(rig.ctx, ana, "box", id, port)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if !isStream(c) {
		t.Fatal("the holder's connection is one of port calls, not a port stream")
	}
	payload := bytes.Repeat([]byte{0, 255, 10, 128, 13}, 1<<20)
	roundTrip(t, c, payload)
	time.Sleep(5 * 100 * time.Millisecond) // five checks of a holder whose lease stands
	roundTrip(t, c, payload[:1000])

	// The connection is its dial's: it ends when the dial's context does.
	dialCtx, cancel := context.WithCancel(rig.ctx)
	mine, err := computeclient.DialRunTargetPort(dialCtx, ana, "box", id, serve(t, hold(t)))
	if err != nil {
		t.Fatal(err)
	}
	defer mine.Close()
	cancel()
	if err := endsWithin(mine, 5*time.Second); err != nil {
		t.Fatalf("after its dial's context ended the stream: %v", err)
	}

	// A port nothing listens on: the client's end of an open connection, so
	// that nothing else takes it. A port only bound would do on Linux, but
	// macOS leaves a dial to one unanswered for seconds instead of refusing.
	// The client's end is bound before it connects: Linux lets a later
	// connect reuse a port its own connect picked, so the box's dial could take
	// it as its source and connect to itself; a port taken by bind is never
	// reused that way.
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	bound := net.Dialer{LocalAddr: &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)}}
	held, err := bound.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	silent := held.LocalAddr().(*net.TCPAddr).Port
	// Such a stream holds no place of its sandbox's once it is refused. The
	// collector is off for the count: it closes a socket nobody closed.
	gc := debug.SetGCPercent(-1)
	defer debug.SetGCPercent(gc)
	for i := 0; i < runtarget.StreamsPerBox+1; i++ {
		if _, err := computeclient.DialRunTargetPort(rig.ctx, ana, "box", id, silent); code(err) != api.CodeUnavailable {
			t.Fatalf("a port nothing listens on: %v, want unavailable", err)
		}
	}
	after, err := computeclient.DialRunTargetPort(rig.ctx, ana, "box", id, port)
	if err != nil {
		t.Fatalf("a stream after %d that were refused: %v", runtarget.StreamsPerBox+1, err)
	}
	defer after.Close()
	roundTrip(t, after, payload[:1000])

	// A caller with no connection to take over is told so before the box is
	// asked for anything (the silent port would answer unavailable), and uses
	// port calls.
	inproc := client.WithHandler(rig.handler)
	inproc.Token, inproc.Project, inproc.ProjectFrom = anaToken.Secret, "acme", "flag"
	for _, p := range []int{port, silent} {
		if _, err := inproc.Upgrade(rig.ctx, streamPath(id, p), computeapi.PortStreamProtocol); code(err) != api.CodeNotImplemented {
			t.Fatalf("a stream asked for in-process: %v, want not_implemented", err)
		}
	}
	paged, err := computeclient.DialRunTargetPort(rig.ctx, inproc, "box", id, port)
	if err != nil {
		t.Fatal(err)
	}
	defer paged.Close()
	if isStream(paged) {
		t.Fatal("a caller with no connection to take over got a port stream")
	}
	roundTrip(t, paged, payload[:100000])
}

// roomWithin opens a stream by path, asking again for as long as its limit
// is reached, for at most d.
func roomWithin(rig *streamRig, c *client.Client, path string, d time.Duration) (io.ReadWriteCloser, error) {
	for by := time.Now().Add(d); ; time.Sleep(50 * time.Millisecond) {
		s, err := c.Upgrade(rig.ctx, path, computeapi.PortStreamProtocol)
		if err == nil || code(err) != api.CodeUnavailable || time.Now().After(by) {
			return s, err
		}
	}
}

// One sandbox has at most StreamsPerBox streams, and one that ended makes
// room for the next. A stream counts until the box's side of it is gone: at
// once when the port's program ends its side with the caller's, and after
// the 10 s the relay gives a program that keeps its side open.
func TestPortStreamLimit(t *testing.T) {
	rig := newStreamRig(t)
	ana, _ := rig.member(t, "ana")
	id, other := rig.box(t, ana, "many", 120), rig.box(t, ana, "other", 120)
	held, echoed := serve(t, hold(t)), serve(t, echo)
	var open []io.Closer
	defer func() {
		for _, c := range open {
			c.Close()
		}
	}()
	for i := 0; i < runtarget.StreamsPerBox; i++ {
		port := held
		if i == 0 {
			port = echoed
		}
		c, err := ana.Upgrade(rig.ctx, streamPath(id, port), computeapi.PortStreamProtocol)
		if err != nil {
			t.Fatalf("stream %d: %v", i+1, err)
		}
		open = append(open, c)
	}
	if _, err := ana.Upgrade(rig.ctx, streamPath(id, held), computeapi.PortStreamProtocol); code(err) != api.CodeUnavailable {
		t.Fatalf("stream %d: %v, want unavailable", runtarget.StreamsPerBox+1, err)
	}
	c, err := ana.Upgrade(rig.ctx, streamPath(other, held), computeapi.PortStreamProtocol)
	if err != nil {
		t.Fatalf("another sandbox's stream while this one is full: %v", err)
	}
	open = append(open, c)

	open[0].Close() // its port's program ends with it
	c, err = roomWithin(rig, ana, streamPath(id, held), 5*time.Second)
	if err != nil {
		t.Fatalf("a stream after one whose port ended with it was closed: %v", err)
	}
	open = append(open, c)

	open[1].Close() // its port's program keeps its side open: the relay lives on
	if c, err := roomWithin(rig, ana, streamPath(id, held), 3*time.Second); err == nil {
		c.Close()
		t.Fatal("a closed stream gave its place away while its relay was still in the box")
	} else if code(err) != api.CodeUnavailable {
		t.Fatalf("a stream while a closed one's relay lives: %v, want unavailable", err)
	}
	c, err = roomWithin(rig, ana, streamPath(id, held), 30*time.Second)
	if err != nil {
		t.Fatalf("a stream after the closed one's relay ended: %v", err)
	}
	open = append(open, c)
}

// fullPort is a loopback port that takes no connection and refuses none: its
// queue of connections nobody accepted is full, so a connect to it waits
// until the one that connects gives up.
func fullPort(t *testing.T) int {
	t.Helper()
	fd, err := syscall.Socket(syscall.AF_INET, syscall.SOCK_STREAM, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { syscall.Close(fd) })
	syscall.CloseOnExec(fd)
	if err := syscall.Bind(fd, &syscall.SockaddrInet4{Addr: [4]byte{127, 0, 0, 1}}); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Listen(fd, 0); err != nil {
		t.Fatal(err)
	}
	sa, _ := syscall.Getsockname(fd)
	addr := "127.0.0.1:" + strconv.Itoa(sa.(*syscall.SockaddrInet4).Port)
	for i := 0; i < 3; i++ {
		if c, err := net.DialTimeout("tcp", addr, 300*time.Millisecond); err == nil {
			t.Cleanup(func() { c.Close() })
		}
	}
	if c, err := net.DialTimeout("tcp", addr, time.Second); err == nil {
		c.Close()
		t.Skip("this machine takes connections past a full queue")
	}
	return sa.(*syscall.SockaddrInet4).Port
}

// A caller that leaves while the port has not taken the connection gets no
// stream, and its stream counts until the relay has given up on the port,
// which it does 20 s after it began.
func TestPortStreamCallerLeftBeforeReady(t *testing.T) {
	rig := newStreamRig(t)
	ana, _ := rig.member(t, "ana")
	id := rig.box(t, ana, "left", 120)
	full, echoed := fullPort(t), serve(t, echo)
	left := make(chan error, runtarget.StreamsPerBox)
	for i := 0; i < runtarget.StreamsPerBox; i++ {
		go func() {
			ctx, cancel := context.WithTimeout(rig.ctx, 5*time.Second)
			defer cancel()
			c, err := ana.Upgrade(ctx, streamPath(id, full), computeapi.PortStreamProtocol)
			if err == nil {
				c.Close()
			}
			left <- err
		}()
	}
	for i := 0; i < runtarget.StreamsPerBox; i++ {
		if err := <-left; err == nil {
			t.Fatal("a stream to a port that takes no connection opened")
		}
	}
	if c, err := ana.Upgrade(rig.ctx, streamPath(id, echoed), computeapi.PortStreamProtocol); err == nil {
		c.Close()
		t.Fatal("callers that left gave their places away while their relays were still in the box")
	} else if code(err) != api.CodeUnavailable {
		t.Fatalf("a stream while the relays of callers that left live: %v, want unavailable", err)
	}
	c, err := roomWithin(rig, ana, streamPath(id, echoed), 45*time.Second)
	if err != nil {
		t.Fatalf("a stream after the relays of callers that left gave up: %v", err)
	}
	c.Close()
}

// The daemon has at most its own number of streams open, whichever sandboxes
// they are of, and one that ended makes room for the next.
func TestPortStreamDaemonLimit(t *testing.T) {
	rig := newStreamRig(t)
	rig.svc.SetStreamsPerDaemon(3)
	ana, _ := rig.member(t, "ana")
	ids := []string{rig.box(t, ana, "one", 120), rig.box(t, ana, "two", 120), rig.box(t, ana, "three", 120)}
	held, echoed := serve(t, hold(t)), serve(t, echo)
	var open []io.Closer
	defer func() {
		for _, c := range open {
			c.Close()
		}
	}()
	for i, id := range []string{ids[0], ids[0], ids[1]} {
		port := held
		if i == 0 {
			port = echoed
		}
		c, err := ana.Upgrade(rig.ctx, streamPath(id, port), computeapi.PortStreamProtocol)
		if err != nil {
			t.Fatalf("stream %d: %v", len(open)+1, err)
		}
		open = append(open, c)
	}
	for _, id := range ids {
		if _, err := ana.Upgrade(rig.ctx, streamPath(id, held), computeapi.PortStreamProtocol); code(err) != api.CodeUnavailable {
			t.Fatalf("a stream past the daemon's limit: %v, want unavailable", err)
		}
	}
	open[0].Close()
	c, err := roomWithin(rig, ana, streamPath(ids[2], held), 5*time.Second)
	if err != nil {
		t.Fatalf("a stream after one was closed: %v", err)
	}
	open = append(open, c)
}

// A joined project's daemon answers a stream itself, and refuses it: the
// machine that serves the sandbox is another, and the caller uses port calls.
func TestPortStreamRefusedForAJoinedProject(t *testing.T) {
	for _, rule := range runtarget.RelayRoutes() {
		if rule.Pattern != "GET /v0/run_targets/{target}/handles/{id}/port/{port}" {
			continue
		}
		if rule.Hook == nil || rule.Hook.Refuse == nil {
			t.Fatal("a joined project's stream is sent on to its authority")
		}
		if err := rule.Hook.Refuse(httptest.NewRequest("GET", "/v0/run_targets/box/handles/x/port/80", nil), nil, api.Remote{}); code(err) != api.CodeNotImplemented {
			t.Fatalf("a joined project's stream: %v, want not_implemented", err)
		}
		return
	}
	t.Fatal("the stream route has no row for a joined project: the proxy refuses a route it has no row for")
}

// An open stream is its holder's only while the lease stands and the holder
// is who it was: it ends within a check of the sandbox's release, of its
// deadline, and of the holder's token being revoked or running out. Nothing
// else ends it: not the checks themselves, whatever kind of identity the
// holder is. The port's peer here is no program of the box, so nothing but
// the daemon's check ends these.
func TestPortStreamEndsWithItsLease(t *testing.T) {
	rig := newStreamRig(t)
	rig.svc.SetStreamCheck(100 * time.Millisecond)
	ana, _ := rig.member(t, "ana")
	port := serve(t, hold(t))
	open := func(t *testing.T, c *client.Client, id string) io.ReadWriteCloser {
		t.Helper()
		s, err := c.Upgrade(rig.ctx, streamPath(id, port), computeapi.PortStreamProtocol)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })
		return s
	}
	t.Run("release", func(t *testing.T) {
		id := rig.box(t, ana, "released", 120)
		s := open(t, ana, id)
		if _, err := computeclient.ReleaseRunTarget(rig.ctx, ana, "box", id); err != nil {
			t.Fatal(err)
		}
		if err := endsWithin(s, 5*time.Second); err != nil {
			t.Fatalf("after its sandbox was released the stream: %v", err)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		id := rig.box(t, ana, "expires", 8)
		s := open(t, ana, id)
		if err := endsWithin(s, 16*time.Second); err != nil {
			t.Fatalf("after its sandbox's deadline the stream: %v", err)
		}
	})
	t.Run("renewed", func(t *testing.T) {
		id := rig.box(t, ana, "renewed", 10)
		echoed, err := computeclient.DialRunTargetPort(rig.ctx, ana, "box", id, serve(t, echo))
		if err != nil {
			t.Fatal(err)
		}
		defer echoed.Close()
		if _, err := computeclient.RenewRunTarget(rig.ctx, ana, "box", id, 120); err != nil {
			t.Fatal(err)
		}
		time.Sleep(11 * time.Second) // past the deadline the sandbox had when the stream was opened
		roundTrip(t, echoed, []byte("still here"))
	})
	for _, kind := range []string{api.IdentityAgent, api.IdentityMachine} {
		t.Run("checks keep the stream of "+kind, func(t *testing.T) {
			if _, err := rig.owner.AddIdentity(rig.ctx, api.NewIdentityRequest{Name: "a-" + kind, Kind: kind}); err != nil {
				t.Fatal(err)
			}
			bot, _ := rig.member(t, "a-"+kind)
			id := rig.box(t, bot, "held-by-"+kind, 120)
			echoed, err := computeclient.DialRunTargetPort(rig.ctx, bot, "box", id, serve(t, echo))
			if err != nil {
				t.Fatal(err)
			}
			defer echoed.Close()
			time.Sleep(time.Second) // ten checks
			roundTrip(t, echoed, []byte("still here"))
		})
	}
	t.Run("checks keep the stream of the machine's owner", func(t *testing.T) {
		tr := &http.Transport{}
		t.Cleanup(tr.CloseIdleConnections)
		owner := client.NewRemote(rig.socket, &http.Client{Transport: tr})
		owner.Project, owner.ProjectFrom = "acme", "flag"
		id := rig.box(t, owner, "held-by-owner", 120)
		echoed, err := computeclient.DialRunTargetPort(rig.ctx, owner, "box", id, serve(t, echo))
		if err != nil {
			t.Fatal(err)
		}
		defer echoed.Close()
		if !isStream(echoed) {
			t.Fatal("the owner's connection is one of port calls, not a port stream")
		}
		time.Sleep(time.Second) // ten checks
		roundTrip(t, echoed, []byte("still here"))
	})
	t.Run("token ran out", func(t *testing.T) {
		di, _ := rig.memberFor(t, "di", 3)
		id := rig.box(t, di, "outlived", 120)
		s := open(t, di, id)
		if err := endsWithin(s, 10*time.Second); err != nil {
			t.Fatalf("after its holder's token ran out the stream: %v", err)
		}
	})
	t.Run("token revoked", func(t *testing.T) {
		cy, tok := rig.member(t, "cy")
		id := rig.box(t, cy, "revoked", 120)
		s := open(t, cy, id)
		if _, err := rig.owner.RevokeToken(rig.ctx, tok.Token.ID); err != nil {
			t.Fatal(err)
		}
		if err := endsWithin(s, 5*time.Second); err != nil {
			t.Fatalf("after its holder's token was revoked the stream: %v", err)
		}
	})
}

// A sandbox another machine serves has no port stream: its holder is told
// so, and its connection is one of port calls.
func TestPortStreamNotCarriedBetweenMachines(t *testing.T) {
	rp := newRelayPair(t)
	srv := httptest.NewServer(rp.dm.SocketHandler())
	defer srv.Close()
	tr := &http.Transport{}
	defer tr.CloseIdleConnections()
	owner := client.NewRemote(srv.URL, &http.Client{Transport: tr})
	owner.Project, owner.ProjectFrom = "acme", "flag"
	id := idOf(rp.acquire(t, "far", 120).Handle)
	port := serve(t, echo)
	ctx := context.Background()
	path := "/v0/run_targets/" + client.Seg(lent) + "/handles/" + id + "/port/" + strconv.Itoa(port)
	if _, err := owner.Upgrade(ctx, path, computeapi.PortStreamProtocol); code(err) != api.CodeNotImplemented {
		t.Fatalf("a stream to a sandbox another machine serves: %v, want not_implemented", err)
	}
	c, err := computeclient.DialRunTargetPort(ctx, owner, lent, id, port)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if isStream(c) {
		t.Fatal("a sandbox another machine serves gave a port stream")
	}
	roundTrip(t, c, bytes.Repeat([]byte("far "), 50000))
}

// A driver that has no stream verb gives no port stream: the holder is told
// so, and its connection is one of port calls.
func TestPortStreamNeedsTheDriversVerb(t *testing.T) {
	rig := newStreamRigBug(t, "box-no-stream")
	ana, _ := rig.member(t, "ana")
	id := rig.box(t, ana, "old-driver", 120)
	port := serve(t, echo)
	if _, err := ana.Upgrade(rig.ctx, streamPath(id, port), computeapi.PortStreamProtocol); code(err) != api.CodeNotImplemented {
		t.Fatalf("a stream from a driver without the verb: %v, want not_implemented", err)
	}
	c, err := computeclient.DialRunTargetPort(rig.ctx, ana, "box", id, port)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if isStream(c) {
		t.Fatal("a driver without the verb gave a port stream")
	}
	roundTrip(t, c, bytes.Repeat([]byte("paged "), 30000))
	// The refused streams held no place: the sandbox still has all of its own.
	// The collector is off for the count: it closes a socket nobody closed.
	defer debug.SetGCPercent(debug.SetGCPercent(-1))
	for i := 0; i < runtarget.StreamsPerBox+1; i++ {
		if _, err := ana.Upgrade(rig.ctx, streamPath(id, port), computeapi.PortStreamProtocol); code(err) != api.CodeNotImplemented {
			t.Fatalf("refused stream %d: %v, want not_implemented", i+1, err)
		}
	}
}
