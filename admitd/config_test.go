package admitd

import (
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/hostguard"
)

// The example in ParseConfig's comment is a config, and every value of it
// arrives.
func TestDocumentedConfig(t *testing.T) {
	src, err := os.ReadFile("config.go")
	if err != nil {
		t.Fatal(err)
	}
	_, doc, _ := strings.Cut(string(src), "//	[listen]")
	doc, _, _ = strings.Cut("//	[listen]"+doc, "\nfunc ParseConfig")
	got := mustConfig(t, regexp.MustCompile(`(?m)^//\t?`).ReplaceAllString(doc, ""))
	want := Config{
		Listen:    Listen{Addr: "127.0.0.1:9000", TokenFile: "/etc/admission/lease-token"},
		LeaseFile: "/var/lib/admission/leases.json", ListWait: 3 * time.Second, LookEvery: 3 * time.Second,
		ReadingsMaxAge: 10 * time.Second,
		Guards: hostguard.Config{Memory: &hostguard.Limit{Close: 69.5, Reopen: 64.5}, CPUPressure: &hostguard.Limit{Close: 39.95, Reopen: 24.95},
			CPUPressureBusy: &hostguard.Limit{Close: 59.5, Reopen: 49.5},
			Net:             &hostguard.NetLimit{Interface: "eth0", Limit: hostguard.Limit{Close: 199.5, Reopen: 149.5}}, Window: 20 * time.Second},
		Tenants: []Tenant{{Name: "the CI pool", TokenFile: "/etc/admission/ci-token", MaxAge: 10 * time.Second}},
		Boxes: Boxes{ShareMemPct: 40, ShareVCPUPct: 40, Reserve: Amount{8192, 4}, GapMiB: 1024, Protected: 1, SparedBy: []hostguard.Name{"net"},
			UsageMaxAge: 20 * time.Second, TTLMax: 1800 * time.Second, Retry: 20 * time.Second},
		Reclaim: &Reclaim{Every: 10 * time.Second, Cooldown: 300 * time.Second},
		Pacing:  &Pacing{AdmitPct: 60, PerBoxMbit: 30, Ramp: 60 * time.Second, HoldBoxMbit: 90},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got  %+v\nwant %+v", got, want)
	}
}

func TestConfigRefusals(t *testing.T) {
	full := with(twoProtected, reserve, pacing)
	mustConfig(t, full)
	// Each required line, left out, is an error that names its key.
	for _, line := range []string{"max_age_s = 10\nwindow_s", "name = \"the pool\"", "interface = \"net0\"", "close = 69.5", "reopen = 64.5",
		"busy_close = 59.5", "every_s = 10", "share_mem_pct = 50", "share_vcpu_pct = 50", "usage_max_age_s = 20", "ttl_max_s = 1800",
		"look_every_s = 3", "list_wait_s = 2", "addr = \"127.0.0.1:9000\"", "file = \"/var/lib/admission/leases.json\"",
		"token_file = \"/etc/admission/pool-token\"", "retry_s = 20", "gap_mem_mib = 500", "admit_pct = 60", "per_box_mbit = 35", "ramp_s = 60", "window_s = 20"} {
		by := ""
		if strings.HasSuffix(line, "window_s") {
			by = "window_s"
		}
		key, _, _ := strings.Cut(line, " ")
		if _, err := ParseConfig(set(t, full, line, by)); err == nil || !strings.Contains(err.Error(), strings.TrimSuffix(key, "_s")) {
			t.Errorf("without %q: %v", line, err)
		}
	}
	for _, c := range []struct{ line, by, want string }{
		{"protected = 2", "protcted = 2", "unknown keys protcted"},
		{"protected = 2", `protected = "2"`, "protected must be an integer"},
		{"protected = 2", "protected = 2.5", "protected must be an integer"},
		{"protected = 2", "protected = -1", "protected must be over 0"},
		{"protected = 2", "protected = 2\nprotected = 3", "set twice"},
		{"[pacing]", "[pacng]", "unknown keys pacng"},
		{"[boxes]", "[[boxes]]", "boxes must be one [boxes] table"},
		{"[boxes]", "[box]", "[boxes] is required"},
		{"share_mem_pct = 50", "share_mem_pct = 101", "over 100"},
		{"share_mem_pct = 50", "share_mem_pct = 0", "must be over 0"},
		{"ttl_max_s = 1800", "ttl_max_s = 99999999999999", "ttl_max_s is over"},
		{"reserve_vcpu = 8", "", "a reserve needs both"},
		{"admit_pct = 60", "admit_pct = 101", "over 100"},
		{"close = 69.5", "close = 60", "reopen 64.5 is over close 60"},
		{"close = 69.5", `close = "high"`, "close must be a number"},
		{`name = "mem"`, `name = "memory"`, `"memory" is no guard`},
		{`name = "cpu"`, `name = "mem"`, "set twice"},
		{`name = "iowait"`, `name = "iowait"` + "\nbusy_close = 5", "unknown keys busy_close"},
		{`"net", "cpu"`, `"nett", "cpu"`, `spared_by names "nett"`},
		{"[[guard]]\nname = \"mem\"\nclose = 69.5\nreopen = 64.5\n", "", "a reserve needs the mem guard"},
		{"[[guard]]\nname = \"net\"\ninterface = \"net0\"\nclose = 200\nreopen = 150\n", "", "needs the net guard"},
		{"gap_mem_mib = 500", "gap_mem_mib = 0", "gap_mem_mib is required"},
		{"[[tenant]]\nname = \"the pool\"\ntoken_file = \"/etc/admission/pool-token\"\nmax_age_s = 10\n", "", "is for nothing else"},
		{"127.0.0.1:9000", "0.0.0.0:9000", "can be reached from other machines, so token_file is required"},
		{"127.0.0.1:9000", "192.0.2.7:9000", "token_file is required"},
		{"127.0.0.1:9000", "[::]:9000", "token_file is required"},
		{"127.0.0.1:9000", "localhost:9000", "is not an IP address and a port"},
		{"127.0.0.1:9000", ":9000", "is not an IP address and a port"},
		{"127.0.0.1:9000", "127.0.0.1:0", "is not an IP address and a port"},
		{"/var/lib/admission/leases.json", "leases.json", "file must be an absolute path"},
		{"list_wait_s = 2", "list_wait_s = 7", "max_age_s must be over look_every_s and list_wait_s together, 10s"},
		{"look_every_s = 3", "look_every_s = 18", "usage_max_age_s must be over"},
		{"[docker]", "[podman]", "[docker] is required"},
		{"[reclaim]", "[[tenant]]\nname = \"the pool\"\ntoken_file = \"/t\"\nmax_age_s = 1\n[reclaim]", "named twice"},
	} {
		if _, err := ParseConfig(set(t, full, c.line, c.by)); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q for %q: %v, want %q", c.by, c.line, err, c.want)
		}
	}
	for _, addr := range []string{"127.0.0.1:9000", "127.9.9.9:9000", "[::1]:9000", "[::ffff:127.0.0.1]:9000", "0.0.0.0:9000\"\ntoken_file = \"/t"} {
		mustConfig(t, set(t, full, "127.0.0.1:9000", addr))
	}
	if _, err := ParseConfig(""); err == nil {
		t.Error("an empty config loaded")
	}
}

// What is left out is off.
func TestAbsentIsOff(t *testing.T) {
	c := mustConfig(t, serving+`
[readings]
look_every_s = 3
max_age_s = 10
[boxes]
share_mem_pct = 50
share_vcpu_pct = 50
usage_max_age_s = 20
ttl_max_s = 1800
retry_s = 20
`)
	b := c.Boxes
	if len(c.guardNames()) != 0 || c.Reclaim != nil || c.Pacing != nil || c.Tenants != nil || b.Reserve.anyOver() || b.Protected != 0 || b.SparedBy != nil {
		t.Fatalf("%+v", c)
	}
	w := newWorld(t, baseConfig)
	w.core.Config = c
	w.baseMiB, w.cpu, w.net = 99*gib, 100, 1000
	w.tick()
	w.granted(w.ask("r1", 50, 20)) // the share is the only limit
	w.refused(w.ask("r2", 1, 1), "share")
}
