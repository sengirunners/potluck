package protocol

// Why codes: what status's why says, for a caller that must act on it
// (`why_code`, docs/protocol.md "Why a handle ended"). The set may grow: a
// reader treats a code it does not know as none.
const (
	// EndOutOfMemory: the runtime or the kernel recorded a kill for memory and
	// the box ended as killed. Never a guess from a SIGKILL, and never a kill
	// known to be for the host's memory rather than the box's limit.
	EndOutOfMemory = "out_of_memory"
	// EndSignal: the box was killed, and not for its own memory as far as
	// anything recorded.
	EndSignal = "signal"
	// EndVolumeQuota: the driver took the box back because of its volumes: a
	// cap passed, the host under its free-disk floor, or volumes it could not
	// measure.
	EndVolumeQuota = "volume_quota"
)

// CleanEnd is the one rule for a why code and memory limit a host wrote: a
// code that is not a short lowercase word is none, and a limit counts only
// with a code, when it is above zero.
func CleanEnd(code string, limitMB int) (string, int) {
	if code == "" || len(code) > 40 {
		return "", 0
	}
	for i := range len(code) {
		if c := code[i]; (c < 'a' || c > 'z') && c != '_' {
			return "", 0
		}
	}
	return code, max(limitMB, 0)
}
