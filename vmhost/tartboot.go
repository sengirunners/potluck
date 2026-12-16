package vmhost

import (
	"context"
	"net/netip"
	"os/exec"
	"regexp"
	"time"

	kitconfig "github.com/sengirunners/potluck/kit/config"
)

// TartBootArguments is the production headless boot policy; preflight checks
// that the selected Tart understands each option before pulling an image,
// and refuses a Tart that lacks one. An isolated boot carries this Mac's
// block rules now (SoftnetBlockRules), and fails when they cannot be made.
func TartBootArguments(isolated bool) ([]string, error) {
	a, _, err := tartBootArguments(isolated)
	return a, err
}

// tartBootArguments is TartBootArguments with the addresses an isolated
// boot's rules block one by one, where the box's rule watcher starts from
// (softnetwatch.go).
func tartBootArguments(isolated bool) ([]string, []netip.Addr, error) {
	a := []string{"--no-graphics", "--no-audio", "--no-clipboard"}
	if !isolated {
		return a, nil, nil
	}
	block, err := softnetBlockAddrs()
	if err != nil {
		return nil, nil, err
	}
	return append(a, softnetArgs(softnetBlockRulesOf(block))...), block, nil
}

// TartProbeArguments is an isolated boot's arguments for preflight to check
// against what the selected Tart takes: TartBootArguments(true) with
// SoftnetProbeRules, so reading a Tart's options asks the internet nothing.
func TartProbeArguments() ([]string, error) {
	block, err := SoftnetProbeRules()
	if err != nil {
		return nil, err
	}
	a, _ := TartBootArguments(false)
	return append(a, softnetArgs(block)...), nil
}

// TartHardening is a boot option a box gets whenever the host's Tart knows
// it, and boots without on an older Tart, which preflight warns about (never
// refuses): a Mac that lends with an older Tart keeps lending.
type TartHardening struct {
	Flag  string
	Since string // the first Tart release that knows Flag
	// Without is what a box keeps when Tart does not know Flag, in plain words.
	Without string
	// Softnet is an option only an isolated boot passes, with a value that
	// boot makes (vm.go); hardening leaves it out.
	Softnet bool
}

// TartHardeningArguments are the hardening options, in boot order.
//
// --no-usb-accessories: Tart's "USB accessories" are a virtual USB keyboard
// and a virtual USB pointing device that Tart creates itself
// (Sources/tart/Platform/Darwin.swift and Linux.swift, keyboards and
// pointingDevices; Sources/tart/VM.swift, configureInputDevices, at Tart
// 2.38.0 through 2.41.1). Their input comes only from Tart's own window or
// VNC, which a box never has (--no-graphics, no --vnc). Tart attaches no other
// USB device (its disks are virtio) and Apple's Virtualization framework has no
// way to hand a host USB device to a guest, so none of the Mac's own USB
// devices reach a box with or without the flag; it is passed to drop the two
// virtual USB devices too. A macOS guest keeps Tart's Mac keyboard and
// trackpad, which are not USB.
//
// --net-softnet-control-fd: the channel the box's supervisor changes its
// Softnet rules through while it runs (softnetwatch.go). A box booted without
// it keeps its boot-time rules, so an address this Mac gains while it runs is
// open to it until it boots again; its status says so under isolation.
func TartHardeningArguments() []TartHardening {
	return []TartHardening{{
		Flag:    "--no-usb-accessories",
		Since:   "2.38.0",
		Without: "Tart's own virtual USB keyboard and pointer, which no one can type into on a box with no window (none of this Mac's USB devices reach a box either way)",
	}, tartSoftnetControl}
}

// tartSoftnetControl is the option tart hands Softnet a box's control
// channel with (softnetwatch.go).
var tartSoftnetControl = TartHardening{
	Flag:    "--net-softnet-control-fd",
	Since:   "2.34.0",
	Without: "their boot-time Softnet rules while they run, and an address this Mac gains then is open to them until they boot again",
	Softnet: true,
}

// TartUpdateHint says how to get a newer Tart.
func TartUpdateHint() string {
	return "run `" + kitconfig.PotluckCommand("tart install") + "` if Potluck installed it, else download the latest tart.tar.gz from https://github.com/openai/tart/releases/latest and replace tart.app in Applications with it (or the tart on your PATH; brew upgrade tart, if Homebrew installed it)"
}

// TartHelpHas reports whether `tart run --help` output lists flag.
func TartHelpHas(help, flag string) bool {
	return regexp.MustCompile(`(?:^|[\s,])` + regexp.QuoteMeta(flag) + `(?:[=\s]|$)`).MatchString(help)
}

// tartHelpTimeout bounds the boot's read of `tart run --help`.
const tartHelpTimeout = 10 * time.Second

// runHelp is this Tart's `run --help`, read at boot so a Tart updated since
// preflight is seen.
func (t tartCLI) runHelp() (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), tartHelpTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, t.bin, "run", "--help").Output()
	return string(out), err
}

// hardening is the hardening options but the Softnet ones that a Tart whose
// `run --help` is help knows. It writes nothing to the box's log: a boot
// failure's words come from that log's last lines (diagnoseBoot), and the
// preflight warning already names what is missing.
func hardening(help string) []string {
	var a []string
	for _, h := range TartHardeningArguments() {
		if !h.Softnet && TartHelpHas(help, h.Flag) {
			a = append(a, h.Flag)
		}
	}
	return a
}

// noSoftnetControl is why an isolated box booted on a Tart whose `run --help`
// is help (helpErr: it could not be read) keeps its boot-time rules.
func noSoftnetControl(help string, helpErr error) string {
	has := "has no " + tartSoftnetControl.Flag
	if helpErr != nil {
		has = "could not be asked whether it has " + tartSoftnetControl.Flag + " (" + helpErr.Error() + ")"
	}
	return "this Mac's Tart " + has + " (Tart " + tartSoftnetControl.Since + " or newer), so this box keeps its boot-time " +
		"Softnet rules: an address this Mac gained since it booted is open to it until it ends; for the boxes that boot " +
		"after, " + TartUpdateHint()
}
