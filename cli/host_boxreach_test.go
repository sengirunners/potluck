package cli

import (
	"context"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/hostprobe"
	"github.com/sengirunners/potluck/hostswap"
	"github.com/sengirunners/potluck/kit/tailnet/tailnettest"
)

// potluck doctor runs a short box on the filtered network and says what it
// found (here: the box did not run, so it could not tell; hostprobe's tests
// cover each answer); it still passes and names the next step: the check
// only reports (zm-vqjm).
func TestHostDoctorSaysWhenABoxDoesNotGetOut(t *testing.T) {
	oldDetect, oldRunner := detectHost, shareRunner
	t.Cleanup(func() { detectHost, shareRunner = oldDetect, oldRunner })
	m := startMachine(t, tailnettest.New(), "lender", "carl@example.com")
	detectHost = func(context.Context, string) hostprobe.Report {
		return hostprobe.Report{OS: "linux", Arch: "amd64", Cores: 8, RAMMB: 16 << 10, FreeDiskGB: 100, KVM: true, Swap: hostswap.Off,
			Layers: []hostprobe.Layer{{Name: "oci", Available: true, Supported: true, CLI: "docker", Runtime: "runsc", Runtimes: []string{"runsc"}, Network: hostprobe.BoxNet}}}
	}
	var ran []string
	shareRunner = runnerFunc(func(_ context.Context, name string, args ...string) (hostprobe.Result, error) {
		line := strings.Join(append([]string{name}, args...), " ")
		ran = append(ran, line)
		if strings.HasPrefix(line, "docker run ") {
			return hostprobe.Result{Exit: 125, Stderr: "docker: Error response from daemon: boom\n"}, nil
		}
		return hostprobe.Result{}, nil
	})
	out, errs, code := m.run(t, "doctor")
	if code != 0 || !strings.Contains(out, "could not tell whether a box on potluck-box reaches the internet: the short box did not run (exit 125: docker: Error response from daemon: boom)") || !strings.Contains(out, "next: potluck host") {
		t.Fatalf("exit %d, ran %q:\n%s%s", code, ran, out, errs)
	}
}
