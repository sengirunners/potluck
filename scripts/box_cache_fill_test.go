package scripts_test

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// cacheFill is box-cache-fill.sh with stand-ins on its PATH: a container CLI that runs the fill here, with a
// temporary directory for /cache, a machine that is always x86_64, and a curl that serves files from web (by the
// address's last part; a missing one is a 404).
type cacheFill struct{ dir, cache, web string }

func newCacheFill(t *testing.T) cacheFill {
	t.Helper()
	dir := t.TempDir()
	f := cacheFill{dir, filepath.Join(dir, "cache"), filepath.Join(dir, "web")}
	for _, d := range []string{f.cache, f.web, filepath.Join(dir, "bin")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for name, body := range map[string]string{
		"docker": `#!/bin/sh
echo "$1" >> "$FILL_DIR/calls"
[ "$1" = run ] || exit 0
while [ "$1" != -euc ]; do [ "$1" = --env ] && export "$2"; shift; done
exec sh -euc "$(printf '%s\n' "$2" | sed "s#/cache#$FILL_DIR/cache#g")"
`,
		"uname": "#!/bin/sh\necho x86_64\n",
		"curl": `#!/bin/sh
out=
while [ $# -gt 0 ]; do case $1 in -o) out=$2; shift ;; https://*) url=$1 ;; esac; shift; done
[ -f "$FILL_DIR/web/${url##*/}" ] || { echo "curl: 404" >&2; exit 22; }
if [ -n "$out" ]; then cp "$FILL_DIR/web/${url##*/}" "$out"; else cat "$FILL_DIR/web/${url##*/}"; fi
`,
	} {
		if err := os.WriteFile(filepath.Join(dir, "bin", name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

func (f cacheFill) run(args ...string) (string, int) {
	c := exec.Command("sh", append([]string{"box-cache-fill.sh"}, args...)...)
	c.Env = append(os.Environ(), "FILL_DIR="+f.dir, "PATH="+filepath.Join(f.dir, "bin")+":"+os.Getenv("PATH"))
	out, _ := c.CombinedOutput()
	return string(out), c.ProcessState.ExitCode()
}

// started says whether the container CLI was called at all.
func (f cacheFill) started() bool {
	_, err := os.Stat(filepath.Join(f.dir, "calls"))
	return err == nil
}

// serve puts a .tar.gz holding one program on the web, and returns its sum.
func (f cacheFill) serve(t *testing.T, name, program string) string {
	t.Helper()
	var b bytes.Buffer
	z := gzip.NewWriter(&b)
	w := tar.NewWriter(z)
	body := "#!/bin/sh\n"
	if err := w.WriteHeader(&tar.Header{Name: program, Mode: 0o755, Size: int64(len(body))}); err != nil {
		t.Fatal(err)
	}
	for _, e := range []func() error{func() error { _, err := w.Write([]byte(body)); return err }, w.Close, z.Close} {
		if err := e(); err != nil {
			t.Fatal(err)
		}
	}
	f.write(t, name, b.String())
	return fmt.Sprintf("%x", sha256.Sum256(b.Bytes()))
}

func (f cacheFill) write(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(f.web, name), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func (f cacheFill) has(path string) bool {
	_, err := os.Lstat(filepath.Join(f.cache, "tools", path))
	return err == nil
}

func TestBoxCacheFill(t *testing.T) {
	f := newCacheFill(t)
	sum := f.serve(t, "node-v22.24.0-linux-x64.tar.gz", "node-v22.24.0-linux-x64/bin/node")
	f.write(t, "SHASUMS256.txt", strings.Repeat("0", 64)+"  node-v22.24.0-linux-arm64.tar.gz\n"+sum+"  node-v22.24.0-linux-x64.tar.gz\n")
	f.write(t, "go1.28rc1.linux-amd64.tar.gz.sha256", f.serve(t, "go1.28rc1.linux-amd64.tar.gz", "go/bin/go"))
	for _, want := range []string{"added", "cached"} {
		out, code := f.run("--node", "22.24.0", "--go", "1.28rc1")
		if code != 0 || !strings.Contains(out, "node 22.24.0: "+want) || !strings.Contains(out, "go 1.28rc1: "+want) {
			t.Fatalf("exit %d, want both %s:\n%s", code, want, out)
		}
		for _, p := range []string{"node/22.24.0/x64/bin/node", "node/22.24.0/x64.complete", "go/1.28rc1/x64/bin/go", "go/1.28rc1/x64.complete"} {
			if !f.has(p) {
				t.Errorf("%s: the cache lacks %s", want, p)
			}
		}
		if f.has("node/.fill-22.24.0-x64") || f.has("go/.fill-1.28rc1-x64") {
			t.Errorf("%s: a staging directory is left", want)
		}
	}
}

// A fill that fails says so and leaves nothing of that version behind; what the cache held stays.
func TestBoxCacheFillFailure(t *testing.T) {
	const node = "node-v22.24.0-linux-x64.tar.gz"
	for name, c := range map[string]struct {
		args    []string
		sums    string // SHASUMS256.txt; "" for none
		program string
	}{
		"no such node":   {args: []string{"--node", "22.99.0"}, sums: "x"},
		"no sums":        {args: []string{"--node", "22.24.0"}},
		"not in sums":    {args: []string{"--node", "22.24.0"}, sums: strings.Repeat("0", 64) + "  other.tar.gz\n"},
		"wrong node sum": {args: []string{"--node", "22.24.0"}, sums: strings.Repeat("0", 64) + "  " + node + "\n"},
		"short node sum": {args: []string{"--node", "22.24.0"}, sums: "00  " + node + "\n"},
		"no such go":     {args: []string{"--go", "1.99.0"}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newCacheFill(t)
			f.serve(t, node, "node-v22.24.0-linux-x64/bin/node")
			if c.sums != "" {
				f.write(t, "SHASUMS256.txt", c.sums)
			}
			kept := "node/22.24.0/arm64.complete" // the same version for another machine
			if err := os.MkdirAll(filepath.Join(f.cache, "tools/node/22.24.0"), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(f.cache, "tools", kept), nil, 0o644); err != nil {
				t.Fatal(err)
			}
			if out, code := f.run(c.args...); code == 0 {
				t.Errorf("exit 0:\n%s", out)
			}
			var left []string
			for _, tool := range []string{"node", "go"} {
				es, _ := os.ReadDir(filepath.Join(f.cache, "tools", tool))
				for _, e := range es {
					left = append(left, tool+"/"+e.Name())
				}
			}
			if len(left) != 1 || left[0] != "node/22.24.0" || !f.has(kept) || f.has("node/22.24.0/x64") {
				t.Errorf("the cache holds %v, want only what it held", left)
			}
		})
	}
}

// Arguments it cannot use are refused before any container runs: the versions become paths the fill deletes.
func TestBoxCacheFillArguments(t *testing.T) {
	for _, args := range [][]string{
		{}, {"--node"}, {"--go"}, {"--go", "1.27.5", "--node"}, {"--unknown", "x"},
		{"--node", ""}, {"--node", "../../go"}, {"--node", "22"}, {"--node", "22.24"}, {"--node", "v22.24.0"}, {"--node", "22.24.0.1"},
		{"--node", "22.24.0/.."}, {"--node", "22..0"}, {"--node", "22.24."}, {"--node", "22.24.0 23.0.0"}, {"--node", "22.24.0\n"},
		{"--go", "../node"}, {"--go", ".."}, {"--go", "1.27.5/../.."}, {"--go", "1.27.5 ../node"}, {"--go", "*"},
	} {
		f := newCacheFill(t)
		if out, code := f.run(args...); code != 2 || out == "" || f.started() {
			t.Errorf("%q: exit %d, container started %v, want 2 and none:\n%s", args, code, f.started(), out)
		}
	}
	for _, v := range []string{"1.27.5", "1.21", "1.28rc1", "1.28beta1", "1.4-bootstrap-20171003", "1.27.5 1.26.1"} {
		f := newCacheFill(t)
		if out, _ := f.run("--go", v); !f.started() {
			t.Errorf("--go %q was refused:\n%s", v, out)
		}
	}
}
