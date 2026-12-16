package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/hostprobe"
	"github.com/sengirunners/potluck/hostsetup"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/menubar"
)

// On a machine that runs a pool, the pool's list holds member machines'
// sizes too. host stop removes this machine's only: a list read off the wire
// keeps the machine serving a view in the view's Host, not the RunTarget's.
func TestHostStopLeavesOtherMachinesSizes(t *testing.T) {
	dir, err := os.MkdirTemp("/tmp", "pl") // a unix socket path is short
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	sock := filepath.Join(dir, "d.sock")
	d := &imagesDaemon{pools: map[string][]computeapi.RunTargetView{"p": {
		{RunTarget: computeapi.RunTarget{Name: "mini-c2m4", Kind: "box"}, Host: "mini"},
		{RunTarget: computeapi.RunTarget{Name: "far-c2m4@m2", Kind: "box", Host: "m2", HostBinding: "far-c2m4"}, Host: "m2"},
	}}}
	d.serve(t, sock)
	removed, err := hostStop(context.Background(), client.NewUnix(sock), "", false, io.Discard, "potluck")
	want := []string{"mini-c2m4 in p"}
	if err != nil || !slices.Equal(removed, want) || !slices.Equal(d.unbound, want) {
		t.Fatalf("removed %v, unbound %v, err %v; want %v", removed, d.unbound, err, want)
	}
}

// Two pools with a size of one name: pause and resume name it once.
func TestSharedSizesNamesEachOnce(t *testing.T) {
	box := func(name string) computeapi.RunTargetView {
		return computeapi.RunTargetView{RunTarget: computeapi.RunTarget{Name: name, Kind: "box"}}
	}
	got := sharedSizes(menubar.Facts{Targets: []computeapi.RunTargetView{box("c2"), box("c1"), box("c2"), box("c1")}})
	if want := []string{"c1", "c2"}; !slices.Equal(got, want) {
		t.Fatalf("sizes %v, want %v", got, want)
	}
}

// A mounting program names the pool flag as it likes; an invite given through
// it is no flag of the command that
// runs the setup again (the record would hold "<invite code>" for it).
func TestSetupRecordDropsTheFlagThatGaveTheInvite(t *testing.T) {
	const invite = "potluck:not-a-real-invite"
	home := t.TempDir()
	root := &cobra.Command{Use: "supper"}
	root.PersistentFlags().StringP("project", "P", "", "")
	host := &cobra.Command{Use: "host", RunE: func(cmd *cobra.Command, _ []string) error {
		a := programApp(Program{}, nil, io.Discard, io.Discard)
		a.startSetup(cmd, &hostprobe.ShareOptions{}, home, invite, false)
		return nil
	}}
	root.AddCommand(host)
	root.SetArgs([]string{"host", "-P", invite})
	if err := root.Execute(); err != nil {
		t.Fatal(err)
	}
	r, err := hostsetup.Read(home)
	if err != nil || r == nil {
		t.Fatalf("no record: %v", err)
	}
	if want := []string{"host"}; !slices.Equal(r.AgainArgs, want) || !r.NeedsInvite || strings.Contains(r.Again, "--project") {
		t.Fatalf("again %q, args %q, needs_invite %v", r.Again, r.AgainArgs, r.NeedsInvite)
	}
}
