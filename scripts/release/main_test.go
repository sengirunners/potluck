package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// Every program a Mac release ships compiles for the Mac, cross-compiled as the release does it. The tests that pack
// a release for a Mac use stand-in programs, so on a Linux runner this is the one that shows a Mac compile break.
// go build with several packages compiles them, writes nothing and does not link; a link failure with no cgo and
// no linkname in the tree is not a case this guards.
func TestReleaseProgramsCompileForTheMac(t *testing.T) {
	if testing.Short() {
		t.Skip("compiles the Mac programs")
	}
	root, err := filepath.Abs("../..")
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"build", "-trimpath", "-buildvcs=false"}
	for _, c := range commandsFor("darwin", "arm64") {
		args = append(args, module+"/cmd/"+c)
	}
	cmd := exec.Command("go", args...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "GOOS=darwin", "GOARCH=arm64", "CGO_ENABLED=0")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("a Mac program does not compile: %v\n%s", err, out)
	}
}
