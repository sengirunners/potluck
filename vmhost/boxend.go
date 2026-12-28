package vmhost

import (
	"fmt"
	"syscall"

	"github.com/sengirunners/potluck/protocol"
)

// endReader is a layer that can read how a VM it made ended (OCI: the
// container's state and its cgroup's memory events, oci_end.go). boxEnd is
// the one place that turns it into a cause; the supervisor records it with the
// box, and exec answers its words, so every caller says the same thing.
type endReader interface {
	EndOf(vm string) (vmEnd, error)
}

// vmEnd is what a layer read of a VM's state.
type vmEnd struct {
	Running bool
	Exit    int  // the VM's own exit (a container's first process), when not running
	OOM     bool // a kill for memory was recorded in the VM: of its first process, or of a child it outlived
	Counted bool // the host's own cgroup counted that kill, so it was not a guest kernel's
	HostOOM bool // that kill was for the host's memory, not the VM's own limit; set only when it is known
	LimitMB int  // its memory limit; 0: none, or unknown
}

// cause is why a record ended or stopped: the words, and for a caller that
// acts on them a code (protocol.EndOutOfMemory, ...) and the box's memory
// limit when it was read. They are set together, so a code never outlives its
// words.
type cause struct {
	Why     string
	WhyCode string `json:",omitempty"`
	LimitMB int    `json:",omitempty"`
}

// because is a cause in words alone.
func because(why string) cause { return cause{Why: why} }

// boxEnd says why vm ended, when its layer can read it and it ended for a
// cause worth naming: a kill for memory, or a signal. A VM that still runs,
// one that stopped with a plain exit (a container never started, a runtime
// that refused it), or a layer that cannot say answers named false, and the
// caller keeps its own words.
func boxEnd(l vmLayer, vm string) (why cause, named bool) {
	er, ok := l.(endReader)
	if !ok {
		return cause{}, false
	}
	e, err := er.EndOf(vm)
	if err != nil || e.Running {
		return cause{}, false
	}
	words := e.words()
	if words == "" {
		return cause{}, false
	}
	return cause{Why: words, WhyCode: e.code(), LimitMB: e.LimitMB}, true
}

// sigkillExit is a process's exit when SIGKILL ended it.
const sigkillExit = 128 + int(syscall.SIGKILL)

// runscKilledExit is a gVisor container's exit when its sandbox was killed.
const runscKilledExit = 128

// kataKilledExit is a Kata container's exit when its whole VM was killed: its
// shim could not wait for it. It is an ordinary exit for anything else, so
// only a kill the host's cgroup counted gives it a meaning.
const kataKilledExit = 255

// oomEnded says a recorded kill for memory is what ended the VM. OOM alone
// does not: a VM that outlived a killed child ends later with its own exit.
func (e vmEnd) oomEnded() bool {
	return e.OOM && (e.Exit == sigkillExit || e.Exit == runscKilledExit || e.Counted && e.Exit == kataKilledExit)
}

// words is the cause of an ended VM, "" for a plain exit.
func (e vmEnd) words() string {
	limit := ""
	if e.LimitMB > 0 {
		limit = fmt.Sprintf(" (limit %d MB)", e.LimitMB)
	}
	switch {
	case e.oomEnded() && e.HostOOM:
		return fmt.Sprintf("the box was killed (exit %d): its host ran out of memory, not the box%s", e.Exit, limit)
	case e.oomEnded():
		return "the box was killed: out of memory" + limit
	case e.Exit == sigkillExit && e.LimitMB > 0:
		return fmt.Sprintf("the box was killed (SIGKILL, exit %d): most likely out of memory%s, though its runtime did not record it as that", e.Exit, limit)
	case e.Exit > 128 && e.Exit < 128+65:
		return fmt.Sprintf("the box was killed by signal %d (exit %d)", e.Exit-128, e.Exit)
	}
	return ""
}

// code is words' code: memory only when a kill at the box's limit was
// recorded and ended it, whatever words says is likely. A kill for the host's
// memory is not one: a larger box would not have been spared.
func (e vmEnd) code() string {
	if e.oomEnded() && !e.HostOOM {
		return protocol.EndOutOfMemory
	}
	return protocol.EndSignal
}
