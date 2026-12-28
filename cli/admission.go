package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/sengirunners/potluck/admissionapi"
	"github.com/sengirunners/potluck/admitd"
	"github.com/sengirunners/potluck/kit/api/textclean"
	"github.com/sengirunners/potluck/vmhost"
)

// admissionHost is the machine an admission controller runs on (a test hook).
var admissionHost = func() admitd.Host {
	return admitd.Host{Root: os.DirFS("/"), Cgroups: os.DirFS("/sys/fs/cgroup"), Engine: vmhost.DockerClient("docker")}
}

func (a *app) admissionCmd() *cobra.Command {
	c := &cobra.Command{Use: "admission", Short: "Share a Linux host between its sandboxes and its other work (docs/admission-controller.md)",
		Long: `An admission controller runs on a Linux host that lends sandboxes beside other
work, such as a CI pool. Every sandbox asks it for a lease before it starts,
and it gives none while the host is busy or the other work needs the room.
See docs/admission-controller.md.`}
	c.AddCommand(a.admissionServeCmd(), a.admissionCheckCmd(), a.admissionStatusCmd(), a.admissionSimulateCmd())
	return c
}

func admissionConfigFlag(c *cobra.Command, to *string) {
	c.Flags().StringVar(to, "config", "", "the controller's config file (required)")
	_ = c.MarkFlagRequired("config")
}

func (a *app) admissionServeCmd() *cobra.Command {
	var config string
	c := &cobra.Command{Use: "serve --config FILE", Short: "Run this host's admission controller until it is stopped", Args: cobra.NoArgs,
		Long: `Runs this host's admission controller in the foreground, for a service manager
to start as root. It says what it does on stderr.

A changed config or token file is taken within a few seconds, or at once on
SIGHUP. One that does not load changes nothing: the last good one stays, and
no new lease is given until it is fixed. SIGTERM stops the controller and ends
no lease: the next one started with this config has them.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			// The program ends a command's context on SIGHUP too, which here
			// means reload.
			ctx, stop := signal.NotifyContext(context.WithoutCancel(cmd.Context()), os.Interrupt, syscall.SIGTERM)
			defer stop()
			reload := make(chan os.Signal, 1)
			signal.Notify(reload, syscall.SIGHUP)
			defer signal.Stop(reload)

			var mu sync.Mutex
			logf := func(format string, args ...any) {
				mu.Lock()
				defer mu.Unlock()
				fmt.Fprintln(a.host.Stderr, a.name()+":", oneLine(fmt.Sprintf(format, args...)))
			}
			ctl, err := admitd.OpenOn(admissionHost(), config, logf)
			if err != nil {
				return err
			}
			l, err := net.Listen("tcp", ctl.Addr())
			if err != nil {
				ctl.Close()
				return err
			}
			logf("the admission controller answers on http://%s", l.Addr())
			if err := ctl.Serve(ctx, l, reload); err != nil {
				return err
			}
			logf("the admission controller stopped; its leases stay in its lease file")
			return nil
		}}
	admissionConfigFlag(c, &config)
	return c
}

func (a *app) admissionCheckCmd() *cobra.Command {
	var config string
	var fileOnly bool
	c := &cobra.Command{Use: "check --config FILE", Short: "Say what would keep an admission controller from working with this config", Args: cobra.NoArgs,
		Long: `Checks a config, its token files, its lease file, this host's size, every
guard's reading and the Docker engine, and prints one line for each problem
(exit 1 when there is any). It changes nothing and may run beside the
controller. Run it as the user the controller runs as.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var found []string
			if fileOnly {
				_, found = admitd.CheckFile(config)
			} else {
				found = admitd.Check(admissionHost(), config)
			}
			switch {
			case a.asJSON():
				if err := a.printJSON(map[string]any{"ok": len(found) == 0, "problems": append([]string{}, found...)}); err != nil {
					return err
				}
			case len(found) == 0 && fileOnly:
				a.say("%s is a valid config; the host it is for was not looked at", config)
			case len(found) == 0:
				a.say("an admission controller can run here with %s", config)
			}
			if len(found) == 0 {
				return nil
			}
			if !a.asJSON() {
				for _, p := range found {
					a.say("%s", oneLine(p))
				}
			}
			return exitSilently(1)
		}}
	admissionConfigFlag(c, &config)
	c.Flags().BoolVar(&fileOnly, "file-only", false, "check the config file alone, on a machine that is not the host")
	return c
}

func (a *app) admissionSimulateCmd() *cobra.Command {
	var config, scenario string
	c := &cobra.Command{Use: "simulate --config FILE --scenario FILE", Short: "Play a scenario against a config and print each decision", Args: cobra.NoArgs,
		Long: `Plays readings, statements, sandbox listings and lease requests from a file
against a config, on a clock of its own, and prints each decision as one line
of JSON. It reads nothing of this machine and changes nothing. A step may say
what it expects; exit 1 when one came out otherwise. The scenario format is in
docs/admission-controller.md.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg, found := admitd.CheckFile(config)
			if len(found) > 0 {
				return fmt.Errorf("config %s: %s", config, strings.Join(found, "\n"))
			}
			f, err := os.Open(scenario)
			if err != nil {
				return err
			}
			defer f.Close()
			wrong, err := admitd.Simulate(cfg, f, a.host.Stdout)
			if err != nil {
				return fmt.Errorf("scenario %s: %w", scenario, err)
			}
			if wrong > 0 {
				return fmt.Errorf(`scenario %s: %d of its steps came out otherwise than expected (the lines with "expected")`, scenario, wrong)
			}
			return nil
		}}
	admissionConfigFlag(c, &config)
	c.Flags().StringVar(&scenario, "scenario", "", "the scenario file (required)")
	_ = c.MarkFlagRequired("scenario")
	return c
}

func (a *app) admissionStatusCmd() *cobra.Command {
	var config, url, tokenFile string
	c := &cobra.Command{Use: "status --config FILE", Short: "Show a running admission controller's guards, leases and last refusal", Args: cobra.NoArgs,
		Long: `Asks the running controller for the config in effect, its guards and their
readings, its leases, the host's other tenants, and why the last request was
refused. It finds the controller by the config file's [listen]; --url and
--token-file name it when that file cannot be read or has changed.`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if config == "" && url == "" {
				return errors.New("--config or --url says which controller")
			}
			if config != "" {
				// What is wrong elsewhere in the file is the controller's to say.
				cfg, found := admitd.CheckFile(config)
				if url == "" && cfg.Listen.Addr == "" {
					return fmt.Errorf("config %s does not say where the controller is (--url does): %s", config, strings.Join(found, "\n"))
				}
				if url == "" {
					url = "http://" + cfg.Listen.Addr
				}
				if tokenFile == "" {
					tokenFile = cfg.Listen.TokenFile
				}
			}
			s, err := admissionStatus(cmd.Context(), url, tokenFile)
			if err != nil {
				return err
			}
			if a.asJSON() {
				return a.printJSON(s)
			}
			a.sayAdmission(s)
			return nil
		}}
	c.Flags().StringVar(&config, "config", "", "the controller's config file")
	c.Flags().StringVar(&url, "url", "", "the controller's address, such as http://127.0.0.1:9000 (default: from --config)")
	c.Flags().StringVar(&tokenFile, "token-file", "", "the file with the lease token (default: from --config)")
	return c
}

func admissionStatus(ctx context.Context, url, tokenFile string) (s admitd.Status, err error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(url, "/")+admitd.StatusPath, nil)
	if err != nil {
		return s, err
	}
	if tokenFile != "" {
		token, err := admissionapi.ReadToken(tokenFile)
		if err != nil {
			return s, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	// No proxy and no redirect: the token is for this address alone.
	cl := &http.Client{Transport: &http.Transport{DisableKeepAlives: true},
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := cl.Do(req)
	if err != nil {
		return s, fmt.Errorf("no admission controller answers: %v", err)
	}
	defer resp.Body.Close()
	const most = 16 << 20
	b, err := io.ReadAll(io.LimitReader(resp.Body, most))
	if err != nil {
		return s, err
	}
	if resp.StatusCode != http.StatusOK {
		var why admissionapi.Refusal
		_ = json.Unmarshal(b, &why)
		return s, fmt.Errorf("the admission controller at %s answered %s %s", url, resp.Status, why.Reason)
	}
	if err := json.Unmarshal(b, &s); err != nil {
		return s, fmt.Errorf("the answer of %s is no admission controller's status: %w", url, err)
	}
	return s, nil
}

func (a *app) sayAdmission(s admitd.Status) {
	ago := func(t time.Time) string {
		if t.IsZero() {
			return "never"
		}
		return s.At.Sub(t).Round(time.Second).String() + " ago"
	}
	size := func(x admitd.Amount) string { return fmt.Sprintf("%d MiB, %d vCPU", x.MemoryMiB, x.VCPU) }
	number := func(v float64) string { return strconv.FormatFloat(v, 'f', -1, 64) }
	table := func(header string, rows [][]string) {
		if len(rows) == 0 {
			return
		}
		a.say("")
		tw := tabwriter.NewWriter(a.host.Stdout, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, header)
		for _, r := range rows {
			for i := range r {
				r[i] = dash(oneLine(r[i]))
			}
			fmt.Fprintln(tw, strings.Join(r, "\t"))
		}
		_ = tw.Flush()
	}

	a.say("config:     %s, read %s, sha256 %s", oneLine(s.Config.File), ago(s.Config.AppliedAt), s.Config.SHA256)
	if s.Config.Error != "" {
		a.say("NO NEW LEASES: the config as it is now is not in effect: %s", oneLine(s.Config.Error))
	}
	if s.Unsaved != "" {
		a.say("NO NEW LEASES: the lease file does not save: %s", oneLine(s.Unsaved))
	}
	a.say("host:       %s; looked at %s", size(s.Host), ago(s.LookedAt))
	a.say("sandboxes:  hold %s, may hold %s; %d running, listed %s", size(s.Boxes.Held), size(s.Boxes.Share), s.Boxes.Listed, ago(s.Boxes.ListedAt))
	if s.CooldownS > 0 {
		a.say("cooldown:   %d s more, after a guard took a lease back", s.CooldownS)
	}
	if r := s.LastRefusal; r == nil {
		a.say("refused:    nothing since the controller started")
	} else {
		a.say("refused:    %s, %s (%s): %s", ago(r.At), oneLine(r.Holder), size(r.Amount), oneLine(r.Reason))
	}

	var rows [][]string
	for _, g := range s.Guards {
		reading, note := "", g.Error
		if g.Reading != nil {
			reading = strconv.FormatFloat(*g.Reading, 'f', 1, 64)
		}
		if g.Ignored {
			note = "over its limit, but the host is not busy"
		}
		rows = append(rows, []string{string(g.Guard), g.State, reading, number(g.Close), number(g.Reopen), note})
	}
	table("GUARD\tSTATE\tREADING\tCLOSES AT\tREOPENS AT\tNOTE", rows)
	rows = nil
	for _, t := range s.Tenants {
		stated := ago(t.StatedAt)
		if !t.Fresh {
			stated += " (too old)"
		}
		pause := ""
		if t.Pause != "" {
			pause = ago(t.PausedSince) + ": " + t.Pause
		}
		rows = append(rows, []string{t.Name, stated, size(t.Held), size(t.Need), size(t.Spare), size(t.Room), pause})
	}
	table("TENANT\tSTATED\tHOLDS\tNEEDS\tSPARE\tROOM\tNO NEW BOX", rows)
	rows = nil
	for _, l := range s.Leases {
		back := ""
		if !l.WantedBackAt.IsZero() {
			back = ago(l.WantedBackAt) + ": " + l.WantedFor
		}
		rows = append(rows, []string{l.Holder, size(l.Amount), ago(l.GrantedAt), "in " + l.ExpiresAt.Sub(s.At).Round(time.Second).String(), back})
	}
	table("LEASE OF\tSIZE\tGIVEN\tEXPIRES\tWANTED BACK", rows)
}

// oneLine is s cleaned for a terminal, on one line.
func oneLine(s string) string { return strings.Join(strings.Fields(textclean.Clean(s)), " ") }
