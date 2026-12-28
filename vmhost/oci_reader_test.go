package vmhost

import (
	"errors"
	"net"
	"strings"
	"testing"
)

// What a reader outside the driver is told of a container is what the driver
// makes.
func TestBoxContainer(t *testing.T) {
	st := store{"/home/u/.potluck-driver-tart"}
	old, now := map[string]string{"dev.zm.run-target": "1"}, map[string]string{"dev.potluck.run-target": "1", "x": "y"}
	for _, c := range []struct {
		name   string
		labels map[string]string
		run    string
		box    bool
	}{
		{st.vmPrefixNew() + "r0123456789ab", now, "r0123456789ab", true},
		{st.vmPrefix() + "r-1", old, "r-1", true},
		{st.vmPrefixNew() + "r1", nil, "r1", true},
		{"renamed", now, "", true},
		{"renamed", old, "", true},
		{"potluck-registry", map[string]string{"x": "y"}, "", false},
		{"", nil, "", false},
	} {
		if run, box := BoxContainer(c.name, c.labels); run != c.run || box != c.box {
			t.Errorf("%q %v: %q %v", c.name, c.labels, run, box)
		}
	}
	parent := hostParentName(st.dir, "vm", 1)
	if dir, ok := OwnedHostParent(parent); !ok || dir != "potluck.slice/"+parent {
		t.Errorf("%q %v", dir, ok)
	}
	for _, name := range []string{"", "system.slice", "potluck-.slice", strings.ToUpper(parent), parent + "/..", "x" + parent[1:]} {
		if dir, ok := OwnedHostParent(name); ok {
			t.Errorf("%q is a box's own: %q", name, dir)
		}
	}
}

// DockerClient finds the engine and checks its owner at each new connection.
func TestDockerClient(t *testing.T) {
	t.Setenv("DOCKER_HOST", "tcp://192.0.2.1:2375")
	c := DockerClient("docker")
	get := func() error {
		resp, err := c.Get("http://docker/info")
		if err == nil {
			resp.Body.Close()
			c.CloseIdleConnections()
			if resp.StatusCode != 500 { // the fake has no runtimes to tell of
				t.Error(resp.Status)
			}
		}
		return err
	}
	if err := get(); err == nil || !strings.Contains(err.Error(), "must be a verified local Unix engine") {
		t.Fatal(err)
	}
	t.Setenv("DOCKER_HOST", fakeDockerEngine(t, t.TempDir()))
	if err := get(); err != nil {
		t.Fatal(err)
	}
	check := verifyDockerPeer
	t.Cleanup(func() { verifyDockerPeer = check })
	verifyDockerPeer = func(net.Conn) (dockerEngineOwner, error) {
		return dockerEngineOwner{}, errors.New("not this host's engine")
	}
	if err := get(); err == nil || !strings.Contains(err.Error(), "not this host's engine") {
		t.Fatal(err)
	}
}
