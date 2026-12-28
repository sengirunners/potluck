package vmhost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// EndReadWait bounds the inspect EndOf makes: a wedged engine delays a lost
// box's record by no more than this. Whoever waits for that record waits
// longer.
const EndReadWait = 3 * time.Second

// EndOf reads box vm's state from the container CLI (docker, podman and
// nerdctl all answer inspect with State.Running, State.OOMKilled,
// State.ExitCode and HostConfig.Memory) and, for a box under an owned host
// parent (Kata, a bound runsc host), that cgroup's memory.events, which
// outlives the container until Destroy. A kill counted there is one for
// memory even when the runtime did not record it, and only there can a kill
// at the box's limit be told from one by a host short of memory: the
// runtime's flag is the same for both. With no kill counted the flag stands,
// since a guest kernel's own kill (Kata) never reaches the host's cgroup.
// Nothing here needs root.
func (o ociCLI) EndOf(vm string) (vmEnd, error) {
	ctx, cancel := context.WithTimeout(context.Background(), EndReadWait)
	defer cancel()
	cmd := exec.CommandContext(ctx, o.bin, "container", "inspect", vm)
	cmd.Env = dockerEngineEnv(o.engineHost)
	out, err := cmd.Output() // stdout only (boundedCommand mixes in stderr, where engines print warnings)
	if err != nil {
		return vmEnd{}, fmt.Errorf("%s container inspect %s: %v", o.bin, vm, err)
	}
	var cs []struct {
		State struct {
			Running   bool
			OOMKilled bool
			ExitCode  int
		}
		HostConfig struct{ Memory int64 }
	}
	if err := json.Unmarshal(bytes.TrimSpace(out), &cs); err != nil || len(cs) != 1 {
		return vmEnd{}, fmt.Errorf("%s container inspect %s: not one container's JSON", o.bin, vm)
	}
	c := cs[0]
	e := vmEnd{Running: c.State.Running, Exit: c.State.ExitCode, OOM: c.State.OOMKilled, LimitMB: int(c.HostConfig.Memory >> 20)}
	if o.host != nil && o.host.parent != nil {
		if atLimit, kills, ok := cgroupOOM(o.host.parent.path); ok && kills > 0 {
			e.OOM, e.Counted, e.HostOOM = true, true, atLimit == 0
		}
		if e.LimitMB == 0 {
			e.LimitMB = cgroupMemoryMaxMB(o.host.parent.path)
		}
	}
	return e, nil
}

// cgroupOOM reads cgroup dir's memory.events (cgroup v2), whose counts take in
// the cgroups below it: atLimit (oom) is how often memory ran out at a limit
// in there, kills (oom_kill) the processes in there that any OOM killer
// ended, the host's own too. So kills without atLimit are the host's. ok is
// false unless both can be read.
func cgroupOOM(dir string) (atLimit, kills int, ok bool) {
	b, err := os.ReadFile(filepath.Join(dir, "memory.events"))
	if err != nil {
		return 0, 0, false
	}
	n := map[string]int{}
	for _, l := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(strings.TrimSpace(l), " "); ok {
			if i, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
				n[k] = i
			}
		}
	}
	atLimit, hasLimit := n["oom"]
	kills, hasKills := n["oom_kill"]
	return atLimit, kills, hasLimit && hasKills
}

// cgroupMemoryMaxMB is cgroup dir's memory.max in MB: 0 for max or unreadable.
func cgroupMemoryMaxMB(dir string) int {
	b, err := os.ReadFile(filepath.Join(dir, "memory.max"))
	if err != nil {
		return 0
	}
	n, err := strconv.ParseInt(strings.TrimSpace(string(b)), 10, 64)
	if err != nil {
		return 0
	}
	return int(n >> 20)
}
