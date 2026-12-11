package vmhost

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Which layer, on which network, keeps a box from this machine's public
// address: the oci layer only on Potluck's own networks.
func TestBlocksPublicAddress(t *testing.T) {
	for _, c := range []struct {
		vm, network string
		blocks      bool
	}{
		{"tart", "", true}, {"cloudhv", "", true}, {"", "", true}, {"something-new", "", true},
		{"incus", "", false}, {"incus", "potluck-box", false},
		{"oci", "potluck-box", true}, {"oci", "zm-box", true},
		{"oci", "mine", false}, {"oci", "", false}, {"oci", "none", false},
	} {
		if got := BlocksPublicAddress(c.vm, c.network); got != c.blocks {
			t.Errorf("BlocksPublicAddress(%q, %q) = %v, want %v", c.vm, c.network, got, c.blocks)
		}
	}
}

// publicUnitHost makes the public units' files those named in installed, a
// systemctl that answers state for each of them, and fast waits.
func publicUnitHost(t *testing.T, state string, installed ...string) (stamps string) {
	t.Helper()
	oldUnits, oldStamps, oldWait := ociPublicUnitDir, ociPublicStampDir, ociPublicWait
	t.Cleanup(func() { ociPublicUnitDir, ociPublicStampDir, ociPublicWait = oldUnits, oldStamps, oldWait })
	ociPublicUnitDir, ociPublicStampDir, ociPublicWait = t.TempDir(), t.TempDir(), 300*time.Millisecond
	for _, u := range installed {
		if err := os.WriteFile(filepath.Join(ociPublicUnitDir, u), []byte("[Unit]\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	bin := t.TempDir()
	script := "#!/bin/sh\necho " + state + "\n[ " + state + " = active ]\n"
	if err := os.WriteFile(filepath.Join(bin, "systemctl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	return ociPublicStampDir
}

// A box starts on Potluck's network only once the network's public unit has
// loaded the address the internet sees this machine at now; an owner's
// network, and one set up before the unit existed, start boxes as before.
func TestOCIPublicReady(t *testing.T) {
	fakePublicAddrs(t, nil, "198.51.100.9", "203.0.113.7")
	stamps := publicUnitHost(t, "inactive")
	for _, n := range []string{"mine", "potluck-box", "zm-box"} {
		if err := ociPublicReady(n); err != nil {
			t.Errorf("%s with no public unit installed: %v", n, err)
		}
	}

	publicUnitHost(t, "inactive", "potluck-box-public.service")
	if err := ociPublicReady("potluck-box"); err == nil || !strings.Contains(err.Error(), "potluck-box-public.service is \"inactive\"") {
		t.Errorf("its public unit installed and not running: %v", err)
	}
	if err := ociPublicReady("zm-box"); err != nil {
		t.Errorf("zm-box goes by its own unit, not installed here: %v", err)
	}

	stamps = publicUnitHost(t, "active", "potluck-box-public.service", "zm-box-public.service")
	if err := ociPublicReady("potluck-box"); err == nil || !strings.Contains(err.Error(), "203.0.113.7 is not among what potluck-box-public.service has loaded") {
		t.Errorf("nothing loaded: %v", err)
	}
	// Loaded, the address seen before but not now among it: what counts is
	// where the router is now.
	if err := os.WriteFile(filepath.Join(stamps, "potluck-box"), []byte("198.51.100.9\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ociPublicReady("potluck-box"); err == nil || !strings.Contains(err.Error(), "203.0.113.7") {
		t.Errorf("an older address loaded, not the current one: %v", err)
	}
	if err := os.WriteFile(filepath.Join(stamps, "potluck-box"), []byte("198.51.100.9\n203.0.113.7\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := ociPublicReady("potluck-box"); err != nil {
		t.Errorf("loaded: %v", err)
	}
	// Each network by its own unit's file.
	if err := ociPublicReady("zm-box"); err == nil {
		t.Error("zm-box started a box on what potluck-box's unit loaded")
	}
	// The unit reads the kept file each second: a box waits for it.
	go func() {
		time.Sleep(100 * time.Millisecond)
		_ = os.WriteFile(filepath.Join(stamps, "zm-box"), []byte("203.0.113.7\n"), 0o644)
	}()
	if err := ociPublicReady("zm-box"); err != nil {
		t.Errorf("loaded while the box waited: %v", err)
	}
	// The address not known: no box.
	fakePublicAddrs(t, errNoPublic)
	if err := ociPublicReady("potluck-box"); err == nil || !strings.Contains(err.Error(), "not known") {
		t.Errorf("the public address unknown: %v", err)
	}
	fakePublicAddrs(t, nil)
	if err := ociPublicReady("potluck-box"); err == nil {
		t.Error("no public address at all: a box started")
	}
}

// The public unit's script loads what the driver keeps: the file
// publicAddresses writes is one it takes, address for address.
func TestOCIPublicScriptTakesTheKeptFile(t *testing.T) {
	for _, b := range []string{"sh", "awk", "head", "paste", "mktemp"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("no %s here", b)
		}
	}
	script, err := os.ReadFile(filepath.Join("..", "hostprobe", "boxpublic.sh"))
	if err != nil {
		t.Fatal(err)
	}
	var asked atomic.Int32
	body := "198.51.100.9"
	sources := []string{publicSource(t, &body, &asked)}
	kept := filepath.Join(t.TempDir(), "potluck", "public-addresses.json")
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	if _, err := publicAddresses(context.Background(), kept, sources, "192.168.1.20", now); err != nil {
		t.Fatal(err)
	}
	body = "203.0.113.7"
	if _, err := publicAddresses(context.Background(), kept, sources, "192.168.1.20", now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	fakes := map[string]string{
		"nft":     "#!/bin/sh\n[ \"$1\" = -f ] && cat >>\"$NFT_LOG\"\n",
		"timeout": "#!/bin/sh\nshift\nexec \"$@\"\n",
		"setpriv": "#!/bin/sh\nwhile [ \"$1\" != -- ]; do shift; done\nshift\nexec \"$@\"\n",
	}
	for name, body := range fakes {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	stamp := filepath.Join(dir, "run", "potluck-box")
	cmd := exec.Command("sh", "-c", string(script), "potluck-box-public", "potluck-box", "br-potluckbox", "potluck_box_public", kept, stamp, "1000:1000", "--once")
	cmd.Env = []string{"PATH=" + bin + ":/usr/bin:/bin", "NFT_LOG=" + filepath.Join(dir, "nft.log")}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("the script on the kept file: %v: %s", err, out)
	}
	if b, err := os.ReadFile(stamp); err != nil || string(b) != "198.51.100.9\n203.0.113.7\n" {
		t.Fatalf("loaded %q (%v), want both kept addresses", b, err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, "nft.log")); !strings.Contains(string(b), "add element ip potluck_box_public public { 198.51.100.9,203.0.113.7 }") {
		t.Fatalf("nft was given:\n%s", b)
	}
}

// The file the public unit is made to read is the one the daemon's driver
// keeps: under HOME's .cache, whatever XDG_CACHE_HOME says, since the daemon
// hands the driver HOME alone.
func TestPublicAddrFileIsTheDaemonsDrivers(t *testing.T) {
	t.Setenv("HOME", "/home/lender")
	t.Setenv("XDG_CACHE_HOME", "/elsewhere")
	if f, err := PublicAddrFile(); err != nil || f != "/home/lender/.cache/potluck/public-addresses.json" {
		t.Fatalf("PublicAddrFile() = %q, %v", f, err)
	}
	for _, home := range []string{"", "relative"} {
		t.Setenv("HOME", home)
		if f, err := PublicAddrFile(); err == nil {
			t.Errorf("HOME %q: %q", home, f)
		}
	}
}
