package tunnel

import (
	"bufio"
	"crypto/ed25519"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sengirunners/potluck/kit/core"
)

// untouchable is a body the door must never read.
type untouchable struct{ t *testing.T }

func (u untouchable) Read([]byte) (int, error) {
	u.t.Error("the door read a body it should have refused unread")
	return 0, io.ErrUnexpectedEOF
}

// shaped is a request whose four signing headers are well formed (a real
// key, a nonce, the given date, a signature of the right size) but signed
// by nobody: everything the door checks before the body passes or fails
// on the headers alone.
func shaped(t *testing.T, method, u string, date time.Time, token string, length int64, body io.Reader) *http.Request {
	t.Helper()
	k := ed25519.NewKeyFromSeed(make([]byte, 32))
	tr := newTransport(k, "fp", time.Second, nil)
	req := httptest.NewRequest(method, u, body)
	req.ContentLength = length
	req.Header.Set(HeaderKey, tr.keyB)
	req.Header.Set(HeaderNonce, "nonce-of-22-characters")
	req.Header.Set(HeaderDate, strconv.FormatInt(date.Unix(), 10))
	req.Header.Set(HeaderSig, b64(make([]byte, ed25519.SignatureSize)))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	return req
}

func TestDoorRefusesBeforeTheBody(t *testing.T) {
	s := newService(t)
	var seen atomic.Pointer[core.Remote]
	h := s.Handler(echo(&seen))
	now := time.Now()
	big := MaxBody + 1
	cases := []struct {
		name   string
		req    func() *http.Request
		want   int
		reason string
	}{
		{"unsigned 16 MiB POST", func() *http.Request {
			r := httptest.NewRequest("POST", "/v0/work", untouchable{t})
			r.ContentLength = MaxBody
			r.Header.Set("Authorization", "Bearer zm_tok")
			return r
		}, 401, refusedUnsigned},
		{"a short signature", func() *http.Request {
			r := shaped(t, "POST", "/v0/work", now, "zm_tok", MaxBody, untouchable{t})
			r.Header.Set(HeaderSig, b64(make([]byte, 10)))
			return r
		}, 401, refusedUnsigned},
		{"two dates", func() *http.Request {
			r := shaped(t, "POST", "/v0/work", now, "zm_tok", MaxBody, untouchable{t})
			r.Header.Add(HeaderDate, "1")
			return r
		}, 401, refusedUnsigned},
		{"a stale date", func() *http.Request {
			return shaped(t, "POST", "/v0/work", now.Add(-10*time.Minute), "zm_tok", MaxBody, untouchable{t})
		}, 400, refusedSkew},
		{"a date that is not a number", func() *http.Request {
			r := shaped(t, "POST", "/v0/work", now, "zm_tok", MaxBody, untouchable{t})
			r.Header.Set(HeaderDate, "soon")
			return r
		}, 400, refusedSkew},
		{"no token on a member's route", func() *http.Request {
			return shaped(t, "POST", "/v0/work", now, "", MaxBody, untouchable{t})
		}, 401, refusedNoToken},
		{"a token call over the cap", func() *http.Request {
			return shaped(t, "POST", "/v0/work", now, "zm_tok", big, untouchable{t})
		}, 413, refusedTooLarge},
		{"a tokenless call over 64 KiB", func() *http.Request {
			return shaped(t, "POST", "/v0/invites/redeem", now, "", MaxTokenlessBody+1, untouchable{t})
		}, 413, refusedTooLarge},
		{"a tokenless body over 64 KiB with no length", func() *http.Request {
			return shaped(t, "POST", "/v0/invites/redeem", now, "", -1, strings.NewReader(strings.Repeat("a", int(MaxTokenlessBody)+1)))
		}, 413, refusedTooLarge},
		{"a forged signature", func() *http.Request {
			return shaped(t, "POST", "/v0/work", now, "zm_tok", 2, strings.NewReader("{}"))
		}, 401, refusedSignature},
	}
	want := map[string]int64{}
	for _, tc := range cases {
		seen.Store(nil)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, tc.req())
		if rec.Code != tc.want || seen.Load() != nil {
			t.Errorf("%s: %d %s (reached the handler: %v), want %d", tc.name, rec.Code, rec.Body, seen.Load() != nil, tc.want)
		}
		want[tc.reason]++
		if got := s.Status().Refused; fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s: refused %v, want %v", tc.name, got, want)
		}
	}
}

func TestDoorCutsATrickledBody(t *testing.T) {
	old := ReadTimeout
	ReadTimeout = 300 * time.Millisecond
	t.Cleanup(func() { ReadTimeout = old })
	s, srv, seen := home(t)
	conn, err := net.Dial("tcp", srv.Listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	req := shaped(t, "POST", "/v0/work", time.Now(), "zm_tok", 1000, nil)
	fmt.Fprintf(conn, "POST /v0/work HTTP/1.1\r\nHost: x\r\nContent-Length: 1000\r\n")
	for k, vs := range req.Header {
		for _, v := range vs {
			fmt.Fprintf(conn, "%s: %s\r\n", k, v)
		}
	}
	fmt.Fprint(conn, "\r\n")
	stop := make(chan struct{})
	defer close(stop)
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(50 * time.Millisecond):
				if _, err := conn.Write([]byte("a")); err != nil {
					return
				}
			}
		}
	}()
	_ = conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	start := time.Now()
	resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
	if err != nil {
		t.Fatalf("no answer to a trickled body: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != 400 || time.Since(start) > 5*time.Second || seen.Load() != nil {
		t.Fatalf("trickled body: %d after %s (reached the handler: %v)", resp.StatusCode, time.Since(start), seen.Load() != nil)
	}
	if n := s.Status().Refused[refusedBody]; n != 1 {
		t.Fatalf("refused body = %d, want 1", n)
	}
}

func TestSignedBodyUpToTheCapPasses(t *testing.T) {
	h, srv, _ := home(t)
	fp, _ := h.Fingerprint()
	_, c := member(t, fp)
	body := strings.Repeat("a", int(MaxBody))
	resp, answer, err := do(t, c, "POST", srv.URL+"/v0/work", "zm_tok", body)
	if err != nil {
		t.Fatal(err)
	}
	// echo answers the body back: over a MiB, so the answer goes in parts.
	if resp.StatusCode != 201 || !strings.Contains(answer, `"body":"`+body+`"`) {
		t.Fatalf("signed %d bytes: %d (%d bytes back)", MaxBody, resp.StatusCode, len(answer))
	}
	if got := h.Status().Refused; got != nil {
		t.Fatalf("refused %v for a signed request", got)
	}
}
