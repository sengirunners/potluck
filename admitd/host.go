package admitd

import (
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/sengirunners/potluck/hostguard"
)

// Host is the machine a controller runs on. Its boxes are Docker containers.
type Host struct {
	Root    fs.FS        // its root directory (hostguard.NewReader)
	Cgroups fs.FS        // DockerOptions.Cgroups
	Engine  *http.Client // DockerOptions.Engine
}

func (h Host) size() (Amount, error) {
	mib, vcpu, err := hostguard.ReadSize(h.Root)
	if err != nil {
		return Amount{}, fmt.Errorf("this host's size cannot be read (an admission controller needs Linux): %w", err)
	}
	return Amount{MemoryMiB: mib, VCPU: vcpu}, nil
}

// OpenOn is Open on a host, with the config's list_wait_s.
func OpenOn(h Host, configFile string, logf func(format string, args ...any)) (*Controller, error) {
	size, err := h.size()
	if err != nil {
		return nil, err
	}
	f := readFiles(configFile)
	if f.err != nil {
		return nil, fmt.Errorf("config %s: %w", configFile, f.err)
	}
	usage, err := NewDockerUsage(DockerOptions{Engine: h.Engine, Cgroups: h.Cgroups, Wait: f.config.ListWait, Logf: logf})
	if err != nil {
		return nil, err
	}
	return Open(Options{ConfigFile: configFile, Machine: size, Root: h.Root, Usage: usage, Logf: logf})
}

// CheckFile is every reason a config file cannot be used on any host.
func CheckFile(configFile string) (Config, []string) {
	b, err := os.ReadFile(configFile)
	if err != nil {
		return Config{}, problems(err)
	}
	c, err := ParseConfig(string(b))
	return c, problems(err)
}

// Check is every reason a controller could not start on h with this config,
// or would grant nothing once it had. It takes no lock, writes nothing and
// may run beside the controller. That another program has the address is not
// among them.
func Check(h Host, configFile string) []string {
	c, out := CheckFile(configFile)
	if len(out) > 0 {
		return out
	}
	add := func(err error) { out = append(out, problems(err)...) }
	_, err := readTokens(c)
	add(err)
	add(checkLeaseFile(c.LeaseFile))
	if size, err := h.size(); err != nil {
		add(err)
	} else {
		add(c.fitsHost(size))
		if share := c.Boxes.share(size); share.MemoryMiB == 0 || share.VCPU == 0 {
			add(fmt.Errorf("[boxes]: the share of this host is %d MiB and %d vCPU, which holds no box", share.MemoryMiB, share.VCPU))
		}
	}
	if r, err := hostguard.NewReader(c.Guards, h.Root); err != nil {
		add(err)
	} else {
		now := r.Read(time.Now())
		for _, x := range []struct {
			name hostguard.Name
			on   bool
			hostguard.Reading
		}{{hostguard.Memory, c.Guards.Memory != nil, now.Memory}, {hostguard.CPUPressure, c.Guards.CPUPressure != nil, now.CPUPressure},
			{hostguard.CPU, c.Guards.CPU != nil || c.Guards.CPUPressureBusy != nil, now.CPU}, {hostguard.IOWait, c.Guards.IOWait != nil, now.IOWait},
			{hostguard.Net, c.Guards.Net != nil, now.Net}} {
			if _, err := x.Value(); x.on && err != nil && !errors.Is(err, hostguard.ErrNoRate) {
				add(fmt.Errorf("guard %q cannot be read here: %w", x.name, err))
			}
		}
	}
	usage, err := NewDockerUsage(DockerOptions{Engine: h.Engine, Cgroups: h.Cgroups, Wait: c.ListWait,
		Logf: func(format string, args ...any) { add(fmt.Errorf(format, args...)) }})
	if err != nil {
		add(err)
	} else {
		usage.Usage()
	}
	return out
}

// checkLeaseFile is why OpenStore or Save would fail, by looking only.
func checkLeaseFile(path string) error {
	dir := filepath.Dir(path)
	const writeAndEnter = 0x2 | 0x1 // access(2)'s W_OK and X_OK
	if err := syscall.Access(dir, writeAndEnter); err != nil {
		return fmt.Errorf("[leases]: %s is no directory this user can write: %w", dir, err)
	}
	b, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("[leases]: %w", err)
	}
	if _, _, err := decodeState(b); err != nil {
		return fmt.Errorf("[leases]: %s is no lease file: %w", path, err)
	}
	return nil
}

// problems is one line for each error joined in err.
func problems(err error) []string {
	if err == nil {
		return nil
	}
	return strings.Split(err.Error(), "\n")
}
