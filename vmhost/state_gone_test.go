package vmhost

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

// A supervisor that boots after the owner removed the state directory finds
// it gone: the directories it writes outside store.locked are made under the
// state directory, never with it (zm-eakh.12.47.17).
func TestStateDirGoneIsNotRecreated(t *testing.T) {
	cases := map[string]func(state string) error{
		"host runner cache": func(state string) error {
			withPin(t, "test-plat", []byte("the release"))
			_, err := hostRunner(context.Background(), state, "test-plat")
			return err
		},
		"resolv.conf": func(state string) error {
			_, err := ociCLI{bin: "podman", stateDir: state, dns: []string{"192.0.2.1"}}.resolvConf("vm1")
			return err
		},
		"cow note": func(state string) error {
			return ociCLI{bin: "podman", stateDir: state}.noteCOW("vm1", []string{"v1"})
		},
	}
	for name, run := range cases {
		t.Run(name, func(t *testing.T) {
			state := filepath.Join(t.TempDir(), "state")
			if err := run(state); err == nil {
				t.Error("a state directory that is gone: no error")
			}
			if _, err := os.Stat(state); !os.IsNotExist(err) {
				t.Errorf("the state directory was recreated (stat: %v)", err)
			}
		})
	}
}
