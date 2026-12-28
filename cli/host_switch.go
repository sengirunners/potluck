package cli

import (
	"cmp"
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/hostmem"
	"github.com/sengirunners/potluck/hostprobe"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/menubar"
	"github.com/sengirunners/potluck/protocol"
	"github.com/sengirunners/potluck/vmhost"
)

// The host switch from the potluck command: what this machine lends and
// whether it takes new work (potluck host status, which the macOS menu bar
// item reads with --json), and setting it (potluck host set, the same code
// as potluck-driver-tart host set). Neither starts the daemon.

func (a *app) hostStatusCmd() *cobra.Command {
	var probe bool
	cmd := &cobra.Command{
		Use:   "status",
		Short: "How many of this machine's cores are lent and in use, and whether it takes new work (the menu bar item's facts)",
		Long: `Status reads the sizes this machine shares (with pools it joined, and in
pools it runs) from the daemon, each with the sandboxes running on it, and the
host switch (` + a.cmd("host set") + `). On a host that shares its room through an
admission controller (--admission-url), it also says when the controller
refused a sandbox for lack of room, and why, until its retry time. Lent cores are, per driver state directory,
its slots times its largest size's cores. Then the setup checklist: the last
host run's stages (preflight, images, validation, join, usable capacity),
when this machine may lend, and on a Mac the menu bar item and the daily
update, with the one thing to do next. With --json it prints the menu
the macOS menu bar item draws, and the checklist (docs/menubar.md). It never
starts the daemon; while the daemon does not answer, it counts the jobs the
drivers' state directories show running, which go on without it.

--probe adds, on a Mac, what a Mac needs before a host run can work: Apple
silicon, macOS 13 or newer and virtualization; Tart; Softnet; and the free
disk where Tart keeps images. Reading them runs Tart and Softnet, so plain
status leaves them out.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			home := ""
			if cfg, err := a.loadClient(); err == nil {
				home = cfg.Home
				noteMenuSeen(home)
			}
			// Read beside the daemon's answers: each has its own deadline, and
			// the menu bar app's ask has one for both.
			var mac chan hostprobe.MacParts
			if probe && setupGOOS == "darwin" {
				mac = make(chan hostprobe.MacParts, 1)
				go func() { mac <- probeMac(cmd.Context(), home) }()
			}
			f := a.hostFacts(cmd.Context())
			if mac != nil {
				m := <-mac
				f.Setup.Mac = &m
				if len(m.Tart.Problems) > 0 && tartInstallWorks(m) {
					f.Setup.TartInstall = a.cmd("tart install")
				}
			}
			st := menubar.Build(f)
			if a.asJSON() {
				return a.printJSON(st)
			}
			m := st.Menu
			lines := []string{m.Title}
			for _, s := range []string{m.Detail, m.Note, m.Cores, m.Memory} {
				if s != "" {
					lines = append(lines, s)
				}
			}
			for _, d := range m.Dials {
				lines = append(lines, d.Label)
			}
			sw := fmt.Sprintf("host switch: %s (%s)", st.Mode, st.State)
			if st.Refused != nil && st.State == protocol.HostAccepting {
				sw += "; the host's admission controller refuses new work now (above)"
			}
			lines = append(lines, sw)
			lines = append(lines, st.Stuck...)
			lines = append(lines, st.NotCounted...)
			lines = append(lines, st.ImagesBehind...)
			lines = append(lines, st.Followed...)
			a.say("%s", strings.Join(lines, "\n"))
			a.printSetup(st.Setup)
			return nil
		},
	}
	cmd.Flags().BoolVar(&probe, "probe", false, "on a Mac, also check Apple silicon, macOS, virtualization, Tart, Softnet and disk (runs Tart and Softnet)")
	return cmd
}

func (a *app) hostSetCmd() *cobra.Command {
	var forD, until, deadline string
	cmd := &cobra.Command{
		Use:   "set <open|drain|closed|auto> [--for 2h | --until 23:00] [--deadline 30m]",
		Short: "Set this machine's host switch: open, drain (wind down), closed (stop now) or auto (your rules)",
		Long: `Set writes the host switch every size on this machine obeys, the same as
potluck-driver-tart host set: open (take work whatever the schedule says),
drain (no new work; running work finishes, and is cut at the deadline),
closed (no new work; running work ends now) or auto (the sizes' own rules).
--for and --until return it to auto then; --deadline is a drain's.`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			mode := args[0]
			if mode == "close" { // the menu's and lend's word for it
				mode = protocol.HostClosed
			}
			o, err := hostSet(mode, forD, until, deadline)
			if err != nil {
				return err
			}
			if a.asJSON() {
				return a.printJSON(o)
			}
			line := o.Summary()
			a.say("%s", line)
			return nil
		},
	}
	cmd.Flags().StringVar(&forD, "for", "", "return to auto after this long (30m, 2h)")
	cmd.Flags().StringVar(&until, "until", "", "return to auto at this local HH:MM or RFC 3339 time")
	cmd.Flags().StringVar(&deadline, "deadline", "", "a drain's: how long running work has before it is cut")
	return cmd
}

// hostNow reads the host switch file; tests stand in for it.
var hostNow = vmhost.HostNow

// hostFacts gathers what potluck host status reports: the daemon's bindings
// on this machine with their live boxes, the host switch, and the cores.
func (a *app) hostFacts(ctx context.Context) menubar.Facts {
	f := menubar.Facts{Cores: hostprobe.SystemFacts{}.Cores(), Loc: time.Local,
		Start: a.cmd("daemon --detach"), Share: a.cmd("host"), Stuck: a.recordedBoxJobs(vmhost.StuckJobs)}
	targets, running, err := a.liveBindings(ctx)
	switch {
	case !running:
		f.Daemon, f.Running = err.Error(), a.recordedBoxJobs(vmhost.RunningJobs)
		if h, herr := a.home(); herr == nil && h.Down != nil { // another program's daemon: that program is the one to start
			f.Daemon, f.Owner = othersHome(h), h.Down.Program
		}
	case err != nil:
		f.ListErr = err.Error()
	}
	f.Targets = targets
	// The host switch as the first binding that describes it reads it (its
	// policy included), with that binding's owner and drain deadline for the
	// file itself; the file says why it cannot be read, and stands in when
	// no binding says.
	owner, deadline := os.Getuid(), -1
	for _, t := range targets {
		if t.Describe == nil || t.Describe.Host == nil {
			continue
		}
		f.Host = protocol.CleanHost(t.Describe.Host)
		if n, err := strconv.Atoi(t.Config["host_owner_uid"]); err == nil {
			owner = n
		}
		if n, err := strconv.Atoi(t.Config["drain_deadline_s"]); err == nil {
			deadline = n
		}
		break
	}
	h, err := hostNow(owner, deadline)
	if err != nil || f.Host == nil {
		f.Host = &h // unreadable: no binding's older reading stands in
	}
	if err != nil {
		f.HostErr = err.Error()
	}
	// The dials as the drivers read them (the same owner), the memory now,
	// and the disk boxes live on (Tart's and the state directories are in
	// the home).
	if f.Lend, err = lendNow(owner); err != nil {
		f.LendErr = err.Error()
	}
	mem := hostmem.Local(ctx)
	f.Memory, f.MemoryMB = &mem, hostprobe.SystemFacts{}.RAMMB()
	f.DiskFreeGB = -1
	if home, err := os.UserHomeDir(); err == nil {
		if free, total, err := hostprobe.DiskGB(home); err == nil {
			f.DiskFreeGB, f.DiskTotalGB = free, total
		}
	}
	if cfg, err := a.loadClient(); err == nil {
		f.Background = hostBackground(cfg.Home)
	}
	f.Setup = a.setupFacts()
	if running {
		if pools, err := a.poolsNow(ctx); err == nil {
			f.Setup.Pools, f.Setup.PoolsRead = pools, true
		}
	}
	return f
}

// poolsNow is the pools this machine is in: those it runs, and those it
// joined that have not turned it away.
func (a *app) poolsNow(ctx context.Context) (pools []menubar.Pool, err error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second) // after all else this status read: whoever asked waits
	defer cancel()
	c, err := a.readClient()
	if err != nil {
		return nil, err
	}
	local, err := c.LocalProjects(ctx)
	if err != nil {
		return nil, err
	}
	for _, p := range local {
		pools = append(pools, menubar.Pool{Slug: p.Slug, ID: p.ID})
	}
	rems, err := c.Remotes(ctx)
	if err != nil {
		return nil, err
	}
	for _, r := range rems {
		if r.State == api.RemoteOK {
			pools = append(pools, menubar.Pool{Slug: r.Project.Slug, ID: r.Project.ID, Joined: r.Joined, Fingerprint: r.Fingerprint, Machine: r.Authority,
				Lends: slices.Contains(r.Areas, HostsArea)})
		}
	}
	return pools, nil
}

// liveBindings is this machine's own bindings (servedViews), described,
// with their live handles.
func (a *app) liveBindings(ctx context.Context) ([]computeapi.RunTargetView, bool, error) {
	return a.servedViews(ctx, true)
}

// servedViews is every binding this machine serves: its machine-level ones
// and those of each pool it runs; with live, described and with their live
// handles. running says whether the daemon answered at all. It never starts
// the daemon; it goes on past a pool it cannot list and returns the first
// error, so a caller that must see every binding treats any error as
// "unknown".
func (a *app) servedViews(ctx context.Context, live bool) (out []computeapi.RunTargetView, running bool, first error) {
	c, err := a.readClient()
	if err != nil {
		return nil, false, err
	}
	return servedViewsOn(ctx, c, live)
}

// servedViewsOn is servedViews of the daemon c talks to.
func servedViewsOn(ctx context.Context, c *client.Client, live bool) (out []computeapi.RunTargetView, running bool, first error) {
	running, first = eachServed(ctx, c, live, func(_ string, v computeapi.RunTargetView) { out = append(out, v) })
	return out, running, first
}

// eachServed calls see with each binding servedViewsOn returns, in its
// order, and the slug of the pool it is in ("" for a machine-level one).
func eachServed(ctx context.Context, c *client.Client, live bool, see func(pool string, v computeapi.RunTargetView)) (running bool, first error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	h, err := c.Health(ctx)
	if err != nil {
		return false, err
	}
	hostList, poolList := computeclient.HostRunTargets, func(ctx context.Context, c *client.Client) (computeapi.RunTargetList, error) {
		return computeclient.RunTargets(ctx, c, false)
	}
	if live {
		hostList, poolList = computeclient.HostRunTargetsLive, computeclient.RunTargetsLive
	}
	if l, err := hostList(ctx, c); err != nil {
		first = err
	} else {
		for _, v := range ownViews(l, h.Machine) {
			see("", v)
		}
	}
	ps, err := c.LocalProjects(ctx)
	if err != nil {
		return true, cmp.Or(first, err)
	}
	for _, p := range ps {
		pl, err := poolList(ctx, inPool(c, p.Slug))
		if err != nil {
			first = cmp.Or(first, fmt.Errorf("pool %s: %w", p.Slug, err))
			continue
		}
		for _, v := range ownViews(pl, h.Machine) {
			see(p.Slug, v)
		}
	}
	return true, first
}

// ownViews is a list's bindings this machine (the daemon's machine name)
// serves. On the wire a view's Host is the machine serving it (it hides the
// RunTarget's own Host), and an advert of another machine's binding names
// that binding in HostBinding.
func ownViews(l computeapi.RunTargetList, machine string) []computeapi.RunTargetView {
	var out []computeapi.RunTargetView
	for _, v := range l.Targets {
		if !v.Elsewhere() && (v.Host == "" || v.Host == machine) {
			out = append(out, v)
		}
	}
	return out
}
