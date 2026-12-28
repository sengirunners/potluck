package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/config"
)

// The reference driver reports an exit, then the collection exec fails.
// A transport failure can sound just like a lost box. Only status can tell.
func testAgentCollectionFailure(t *testing.T, m *machine, args []string) {
	for _, tc := range []struct {
		name, state string
		keep        bool
		exit        int
	}{
		{"lost", "lost", false, 0},
		{"reclaimed", "reclaimed", false, 0},
		{"failed agent", "lost", false, 3},
		{"explicit keep", "lost", true, 0},
		{"recoverable", "ready", false, 0},
		{"status unavailable", "", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const reason = "the box was killed: out of memory (limit 8192 MB)"
			var handlePath string
			var probes, releases int
			daemon := m.dm.SocketHandler()
			c := client.WithHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set(api.HeaderProtocol, api.Protocol)
				p := r.URL.Path
				if strings.HasSuffix(p, "/output") {
					handlePath = strings.TrimSuffix(p, "/output")
				}
				if handlePath != "" {
					switch p {
					case handlePath + "/exec":
						api.WriteError(w, api.Errorf(api.CodeConflict, "%s", reason))
						return
					case handlePath:
						probes++
						if end, ok := r.Context().Deadline(); !ok || time.Until(end) > 3*time.Second {
							t.Error("status probe missing short deadline")
						}
						if tc.state == "" {
							api.WriteError(w, api.Errorf(api.CodeUnavailable, "host unreachable"))
						} else {
							parts := strings.Split(p, "/")
							handle := "box:" + parts[len(parts)-3] + "/" + parts[len(parts)-1]
							api.WriteJSON(w, 200, computeapi.RunTargetHandle{Handle: handle, State: tc.state, WhyCode: "out_of_memory", LimitMB: 8192})
						}
						return
					case handlePath + "/release":
						releases++
					}
				}
				daemon.ServeHTTP(w, r)
			}))
			c.Project, c.ProjectFrom = "trial", "flag"
			var out, stderr bytes.Buffer
			prompt := "fixture-input"
			if tc.exit != 0 {
				prompt += " fail"
			}
			root := &cobra.Command{Use: "example", SilenceErrors: true, SilenceUsage: true}
			root.AddCommand(Commands(Host{Prefix: "example", Client: func() (*client.Client, *config.Config, error) { return c, &config.Config{}, nil },
				JSON: func() bool { return true }, Stdin: strings.NewReader(prompt), Stdout: &out, Stderr: &stderr})...)
			flags := append(args, "--timeout", "2m")
			if tc.keep {
				flags = append(flags, "--keep")
			}
			root.SetArgs(flags)
			err := root.ExecuteContext(context.Background())
			var r agentTaskResultJSON
			if json.Unmarshal(out.Bytes(), &r) != nil || err == nil || r.Ref != "" || r.Commits != 0 || !strings.Contains(r.Error, reason) {
				t.Fatalf("expected collection failure: %v %s %s", err, out.String(), stderr.String())
			}
			if r.Kept {
				defer m.ok(t, "sandbox", "rm", sandboxID(r.Handle))
			}
			if code, _, ok := ExitCode(err); !ok || code != max(1, tc.exit) || r.Exit == nil || *r.Exit != tc.exit || r.ErrorCode != api.CodeConflict {
				t.Fatalf("code=%d err=%v result=%+v", code, err, r)
			}
			lost := tc.state == "lost" || tc.state == "reclaimed"
			release := lost && !tc.keep
			if probes < 1 || lost && probes != 1 || r.Kept == release || r.Released != release || (releases == 1) != release || releases > 1 {
				t.Fatalf("probes=%d releases=%d: %+v %s", probes, releases, r, stderr.String())
			}
			if lost {
				if r.State != "lost" || r.Lost == nil || r.Lost.State != tc.state || r.Lost.Code != "out_of_memory" || r.Lost.LimitMB != 8192 {
					t.Fatalf("state %s, lost %+v", r.State, r.Lost)
				}
				for _, hint := range []string{"sandbox exec", "sandbox cp", "sandbox extend", "work is not lost"} {
					if strings.Contains(r.Error+stderr.String(), hint) {
						t.Fatalf("suggested %s for lost box", hint)
					}
				}
			} else if r.State == "lost" || r.Lost != nil || !strings.Contains(r.Error, "example sandbox cp ") {
				t.Fatalf("potentially recoverable work: %+v", r)
			}
		})
	}
}
