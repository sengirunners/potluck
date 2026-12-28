package conformance

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

// A missing UDP capability or a failed send must not certify isolation just
// because nothing reached the host. Exercise the published guest script.
func TestMulticastProbeRequiresSuccessfulSend(t *testing.T) {
	for _, senderExit := range []int{0, 1, 2} {
		t.Run(strconv.Itoa(senderExit), func(t *testing.T) {
			bin := t.TempDir()
			stub := "#!/bin/sh\ncase \"$1\" in -h) exit 0;; -u) exit " + strconv.Itoa(senderExit) + ";; esac\nexit 99\n"
			if err := os.WriteFile(filepath.Join(bin, "nc"), []byte(stub), 0o755); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command("sh", "-c", ProbeScript, "probe", "net", "mcast", "239.255.77.77", "47123", "test-token")
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			want := 0
			if senderExit != 0 {
				want = exitUnreliable
			}
			if got := cmd.ProcessState.ExitCode(); got != want {
				t.Fatalf("sender exits %d: probe exit %d, want %d (%v): %s", senderExit, got, want, err, out)
			}
		})
	}
}

// A failed send is a skip only for a driver that says its boxes have no
// network, from a box seen to have none; one that sends is judged whatever the driver says.
func TestMulticastFromABoxWithNoNetwork(t *testing.T) {
	none, named := []string{"base64", "net:none"}, []string{"base64", "net:mynet"}
	for _, c := range []struct {
		name string
		caps *[]string
		code int
		want bool
	}{
		{"no network", &none, exitNoNetwork, true},
		{"said to have none, and has one that fails", &none, exitUnreliable, false},
		{"said to have none, and sends", &none, 0, false},
		{"a network", &named, exitNoNetwork, false},
		{"unsaid", nil, exitNoNetwork, false},
	} {
		r := &run{}
		r.desc.Capabilities = c.caps
		if got := r.noNetwork(c.code); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// Only a guest whose one interface that is up is loopback says it has no
// network; one that cannot tell says its send failed.
func TestMulticastProbeSaysWhenThereIsNoNetwork(t *testing.T) {
	const head = "Inter-|   Receive\n face |bytes\n"
	for _, c := range []struct {
		name, dev, flags string // flags of tunl0; "": none to read
		want             int
	}{
		{"loopback alone", head + "    lo: 0 0\n", "", exitNoNetwork},
		{"and a device that is down", head + "    lo: 0 0\n tunl0: 0 0\n", "0x80", exitNoNetwork},
		{"and one that is up", head + "    lo: 0 0\n tunl0:12 0\n", "0x1003", exitUnreliable},
		{"and one it cannot read", head + "    lo: 0 0\n tunl0: 0 0\n", "", exitUnreliable},
		{"no list to read", "", "", exitUnreliable},
	} {
		t.Run(c.name, func(t *testing.T) {
			bin, root := t.TempDir(), t.TempDir()
			if err := os.WriteFile(filepath.Join(bin, "nc"), []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
				t.Fatal(err)
			}
			dev := filepath.Join(root, "dev")
			if c.dev != "" {
				if err := os.WriteFile(dev, []byte(c.dev), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if c.flags != "" {
				if err := os.MkdirAll(filepath.Join(root, "tunl0"), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(root, "tunl0", "flags"), []byte(c.flags+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			script := strings.NewReplacer("/proc/net/dev", dev, "/sys/class/net", root).Replace(ProbeScript)
			cmd := exec.Command("sh", "-c", script, "probe", "net", "mcast", "239.255.77.77", "47123", "test-token")
			cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, _ := cmd.CombinedOutput()
			if got := cmd.ProcessState.ExitCode(); got != c.want {
				t.Errorf("exit %d, want %d: %s", got, c.want, out)
			}
		})
	}
}
