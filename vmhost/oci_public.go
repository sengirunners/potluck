package vmhost

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// The router in front of a machine answers at the machine's public address
// (publicaddr.go), and the iptables rules that filter Potluck's oci network
// name neither it nor anything that covers it. On that network a root unit
// of its own (hostprobe boxpublic.go: potluck-box-public.service, or
// zm-box-public.service on a machine set up under zm) keeps an nftables set
// of the addresses and drops what a box sends to them. It runs no Potluck:
// it reads the addresses from the file this driver keeps them in
// (PublicAddrFile), checks each, loads them and writes what it loaded to a
// file of its own (ociPublicStampDir/<network>), which anyone can read.
//
// So before a box starts on such a network the driver learns the address as
// the Tart and cloudhv layers do (PublicAddresses) and waits for the unit to
// have loaded it: unknown, or not loaded in time, no box starts there (it
// fails closed). A machine whose network was set up before the unit existed
// starts boxes as it did, kept from what its filter names and not from this
// address: doctor says so and prints the root line that adds the unit.

// ociBoxPublic is the public unit of each of Potluck's own networks.
var ociBoxPublic = map[string]string{
	"potluck-box": "potluck-box-public.service",
	"zm-box":      "zm-box-public.service",
}

var (
	// ociPublicUnitDir is where the public unit's file is when it is
	// installed. Tests swap it.
	ociPublicUnitDir = "/etc/systemd/system"
	// ociPublicStampDir holds, per network, the addresses its unit has loaded,
	// one a line. Tests swap it.
	ociPublicStampDir = "/run/potluck-box-public"
	// ociPublicWait is how long a box waits for the unit to load the address
	// it learned (the unit reads the kept file each second).
	ociPublicWait = 5 * time.Second
)

// ociPublicReady says whether a box may start on network, as far as this
// machine's public address goes: an owner's network, or one of Potluck's set
// up before its public unit existed, as before; else the unit must be active
// and have loaded every address the internet sees this machine at now.
// Tests swap it.
var ociPublicReady = func(network string) error {
	unit, own := ociBoxPublic[network]
	if !own {
		return nil
	}
	if _, err := os.Stat(filepath.Join(ociPublicUnitDir, unit)); errors.Is(err, fs.ErrNotExist) {
		return nil // set up before the unit: doctor says so, with the root line
	}
	out, _ := exec.Command("systemctl", "is-active", unit).Output()
	if s := strings.TrimSpace(string(out)); s != "active" {
		return fmt.Errorf("oci_network %s: %s is %q, not active, so a box there could reach the router in front of this machine at its public address: potluck host doctor says why", network, unit, s)
	}
	pub, err := PublicAddresses(context.Background())
	if err != nil {
		return fmt.Errorf("oci_network %s: %v", network, err)
	}
	return ociPublicLoaded(network, unit, pub.Current, ociPublicWait)
}

// ociPublicLoaded waits up to wait for network's unit to list every address
// of want as loaded. An empty want is never loaded: nothing says where the
// router is.
func ociPublicLoaded(network, unit string, want []netip.Addr, wait time.Duration) error {
	stamp := filepath.Join(ociPublicStampDir, network)
	deadline := time.Now().Add(wait)
	for {
		b, _ := os.ReadFile(stamp)
		have := strings.Fields(string(b))
		missing := slices.DeleteFunc(publicAddrStrings(want), func(a string) bool { return slices.Contains(have, a) })
		if len(want) > 0 && len(missing) == 0 {
			return nil
		}
		if !time.Now().Before(deadline) {
			what := "this machine's public address is not known"
			if len(missing) > 0 {
				what = "this machine's public address " + strings.Join(missing, ", ") + " is not among what " + unit + " has loaded (" + stamp + ")"
			}
			return fmt.Errorf("oci_network %s: %s, so a box there could reach the router in front of this machine: potluck host doctor says why", network, what)
		}
		time.Sleep(100 * time.Millisecond)
	}
}
