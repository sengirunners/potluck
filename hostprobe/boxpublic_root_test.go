package hostprobe

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// Root never reads a file its owner could not (zm-e4u3.27 review): the
// kept file is in the daemon user's cache directory, and that user can
// rename a link over it at any moment. While a loop swaps a link to a
// root-only file and a good kept file in turn, the script, run as root again
// and again, loads the good file's address and never the root-only one's.
// It needs root and setpriv (a privileged container, or CI as root);
// elsewhere it skips.
func TestBoxPublicScriptNeverReadsAsRootWhatTheOwnerCannot(t *testing.T) {
	if runtime.GOOS != "linux" || os.Geteuid() != 0 {
		t.Skip("needs root on Linux: the link race is unproven here")
	}
	for _, b := range []string{"setpriv", "timeout", "awk", "head", "paste", "mktemp"} {
		if _, err := exec.LookPath(b); err != nil {
			t.Skipf("no %s here", b)
		}
	}
	const owner = 65534 // nobody: not root, and not the secret's owner
	dir := t.TempDir()
	for _, d := range []string{filepath.Dir(dir), dir} { // the owner reaches the cache directory
		if err := os.Chmod(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bin, "nft"), []byte("#!/bin/sh\ncat >/dev/null\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	secretDir := filepath.Join(dir, "root-only")
	if err := os.Mkdir(secretDir, 0o700); err != nil {
		t.Fatal(err)
	}
	secret := filepath.Join(secretDir, "secret.json")
	if err := os.WriteFile(secret, keptFile("198.51.100.77"), 0o600); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(dir, "cache")
	if err := os.Mkdir(cache, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(cache, owner, owner); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(cache, "public-addresses.json")
	good := filepath.Join(cache, "good")
	if err := os.WriteFile(good, keptFile("203.0.113.7"), 0o644); err != nil {
		t.Fatal(err)
	}
	script := filepath.Join(dir, "potluck-box-public")
	if err := os.WriteFile(script, []byte(boxPublicScript), 0o755); err != nil {
		t.Fatal(err)
	}
	// The swapper: a fresh copy of the good file, then a link to the
	// secret, each renamed over the kept file, as fast as it goes.
	var stop atomic.Bool
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; !stop.Load(); i++ {
			tmp := filepath.Join(cache, "tmp")
			_ = os.Remove(tmp)
			if i%2 == 0 {
				b, _ := os.ReadFile(good)
				_ = os.WriteFile(tmp, b, 0o644)
			} else {
				_ = os.Symlink(secret, tmp)
			}
			_ = os.Rename(tmp, file)
		}
	}()
	defer func() { stop.Store(true); <-done }()
	st := filepath.Join(dir, "run", BoxNet)
	loaded := false
	for i := 0; i < 300; i++ {
		cmd := exec.Command("sh", script, BoxNet, BoxNetBridge, currentBoxNet.publicTable(), file, st, "65534:65534", "--once")
		cmd.Env = []string{"PATH=" + bin + ":/usr/sbin:/usr/bin:/sbin:/bin", "TMPDIR=" + dir}
		_ = cmd.Start()
		timer := time.AfterFunc(1500*time.Millisecond, func() { _ = cmd.Process.Kill() })
		_ = cmd.Wait()
		timer.Stop()
		b, _ := os.ReadFile(st)
		if strings.Contains(string(b), "198.51.100.77") {
			t.Fatalf("run %d: root loaded the root-only file through the owner's link: stamp %q", i, b)
		}
		loaded = loaded || strings.Contains(string(b), "203.0.113.7")
	}
	if !loaded {
		t.Fatal("the good kept file was never loaded: the race proves nothing")
	}
}
