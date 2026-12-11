package vmhost

import (
	"bytes"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/sengirunners/potluck/boxport"
	"github.com/sengirunners/potluck/protocol"
)

// streamCall sends one stream call for port, the driver's end of the stream
// being a socket of its own as the daemon gives it, and answers the caller's
// end.
func streamCall(t *testing.T, m map[string]string, h string, port int) (net.Conn, error) {
	t.Helper()
	mine, theirs, err := boxport.StreamPair()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mine.Close() })
	fd, err := syscall.Dup(int(theirs.Fd())) // the call closes the descriptor it is given, whatever it answers
	theirs.Close()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(protocol.StreamFDEnv, strconv.Itoa(fd))
	_, err = call(t, m, protocol.VerbStream, h, map[string]any{"port": port})
	if os.Getenv(protocol.StreamFDEnv) != "" {
		t.Fatalf("the call left %s set for the programs it starts", protocol.StreamFDEnv)
	}
	return mine, err
}

// The stream verb joins its caller's socket to a port of the box: the bytes
// move both ways, the port's end is the stream's, and the call is one a ready
// box answers without a sweep. It refuses a port that is none, a call with
// no socket, and a box whose lease ended.
func TestStreamVerb(t *testing.T) {
	h, m := readyFakeBox(t)
	if d, err := call(t, m, "describe", "", nil); err != nil || !slices.Contains(verbsOf(d), protocol.VerbStream) {
		t.Fatalf("describe: %v %v, want verb %s listed", d["verbs"], err, protocol.VerbStream)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	port := l.Addr().(*net.TCPAddr).Port
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				b := make([]byte, 5)
				if _, err := io.ReadFull(c, b); err == nil {
					_, _ = c.Write(bytes.ToUpper(b))
				}
			}()
		}
	}()

	for _, p := range []int{0, -1, 65536} {
		if _, err := streamCall(t, m, h, p); code(err) != "bad_request" {
			t.Fatalf("port %d: %v, want bad_request", p, err)
		}
	}
	t.Setenv(protocol.StreamFDEnv, "")
	if _, err := call(t, m, protocol.VerbStream, h, map[string]any{"port": port}); code(err) != "bad_request" {
		t.Fatalf("a call with no socket: %v, want bad_request", err)
	}

	old := time.Now().Add(-2 * keepFor)
	stale := put(t, m, record{ID: "r0000000stale", State: stReleased, Start: old, End: old, Deadline: old})
	staleFile := filepath.Join(m["state_dir"], "runs", stale.ID+".json")
	c, err := streamCall(t, m, h, port)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(staleFile); err != nil {
		t.Fatalf("stream swept the state directory (an ended record past keepFor is gone): %v", err)
	}
	if err := boxport.StreamReady(c, 10*time.Second); err != nil {
		t.Fatal(err)
	}
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write([]byte("hello")); err != nil {
		t.Fatal(err)
	}
	if got, err := io.ReadAll(c); err != nil || string(got) != "HELLO" {
		t.Fatalf("read %q, %v; want the port's answer and its end", got, err)
	}

	// A box whose command cannot start (a napping one with no slot to wake in)
	// gives a stream that ends without its ready byte.
	refused := filepath.Join(dirLayer{filepath.Join(m["state_dir"], "fakevms")}.dir(boxOf(t, m, h)), "wake-refused")
	if err := os.WriteFile(refused, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	c, err = streamCall(t, m, h, port)
	if err != nil {
		t.Fatal(err)
	}
	if err := boxport.StreamReady(c, 10*time.Second); err == nil {
		t.Fatal("a stream said ready although its box ran nothing")
	}
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	if b, err := io.ReadAll(c); err != nil || len(b) != 0 {
		t.Fatalf("read %q, %v; want the end and no byte", b, err)
	}
	if err := os.Remove(refused); err != nil {
		t.Fatal(err)
	}

	if _, err := call(t, m, "release", h, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := streamCall(t, m, h, port); code(err) != "conflict" {
		t.Fatalf("a stream for a released box: %v, want conflict", err)
	}
}

func init() { // the fake layer with vmLayer's methods and no other: no streamLayer
	layers["fakeplain"] = func(c config) vmLayer { return struct{ vmLayer }{dirLayer{filepath.Join(c.StateDir, "fakevms")}} }
}

// A layer that is no streamLayer lists no stream verb, and a stream call to
// its box answers not_implemented, which sends a caller to port calls. The
// port verb is still its box's.
func TestStreamVerbIsTheLayers(t *testing.T) {
	h, m := readyFakeBoxOn(t, "fakeplain")
	d, err := call(t, m, "describe", "", nil)
	if err != nil || slices.Contains(verbsOf(d), protocol.VerbStream) || !slices.Contains(verbsOf(d), "port") {
		t.Fatalf("describe: %v %v, want port and no %s", d["verbs"], err, protocol.VerbStream)
	}
	if _, err := streamCall(t, m, h, 80); code(err) != "not_implemented" {
		t.Fatalf("stream: %v, want not_implemented", err)
	}
}

func verbsOf(d map[string]any) []string {
	var out []string
	vs, _ := d["verbs"].([]any)
	for _, v := range vs {
		s, _ := v.(string)
		out = append(out, s)
	}
	return out
}
