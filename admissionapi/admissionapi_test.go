package admissionapi

import (
	"encoding/json"
	"reflect"
	"testing"
	"time"
)

// TestJSON pins every message's exact bytes, both ways: controllers and
// clients in other languages read them.
func TestJSON(t *testing.T) {
	at := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	for _, c := range []struct {
		v    any
		want string
	}{
		{LeaseRequest{VCPU: 2, MemoryMiB: 4096, Holder: "zm:t/r", TTLS: 120}, `{"holder":"zm:t/r","memory_mib":4096,"ttl_s":120,"vcpu":2}`},
		{Grant{"L1", at}, `{"lease":"L1","expires_at":"2030-01-02T03:04:05Z"}`},
		{Refusal{"full", 30}, `{"reason":"full","retry_s":30}`},
		{Refusal{Reason: "full"}, `{"reason":"full","retry_s":0}`},
		{RenewRequest{120}, `{"ttl_s":120}`},
		{Renewal{at}, `{"expires_at":"2030-01-02T03:04:05Z"}`},
	} {
		b, err := json.Marshal(c.v)
		if err != nil || string(b) != c.want {
			t.Errorf("%T: %s %v, want %s", c.v, b, err, c.want)
		}
		back := reflect.New(reflect.TypeOf(c.v))
		if err := json.Unmarshal([]byte(c.want), back.Interface()); err != nil || back.Elem().Interface() != c.v {
			t.Errorf("%T read back: %+v %v", c.v, back.Elem(), err)
		}
	}
}

func TestPaths(t *testing.T) {
	if got := LeasePath("a/b c"); got != "/leases/a%2Fb%20c" {
		t.Error(got)
	}
	if got := RenewPath("L1"); got != "/leases/L1/renew" {
		t.Error(got)
	}
}

func TestStatuses(t *testing.T) {
	for _, c := range []struct {
		status                                 int
		granted, noRoom, renewed, gone, relsed bool
	}{
		{status: 200, granted: true, renewed: true, relsed: true},
		{status: 201, granted: true},
		{status: 204, relsed: true},
		{status: 302},
		{status: 400},
		{status: 401},
		{status: 404, gone: true, relsed: true},
		{status: 409, noRoom: true},
		{status: 410, gone: true, relsed: true},
		{status: 500},
		{status: 503},
	} {
		got := [5]bool{Granted(c.status), NoRoom(c.status), Renewed(c.status), Gone(c.status), Released(c.status)}
		if want := [5]bool{c.granted, c.noRoom, c.renewed, c.gone, c.relsed}; got != want {
			t.Errorf("%d: granted, no room, renewed, gone, released = %v, want %v", c.status, got, want)
		}
	}
}
