package vmhost

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	kitconfig "github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/protocol"
)

const (
	name          = "tart"
	version       = "0.1.0"
	costUnit      = "slot_min"
	defaultTTL    = 600
	flagSupervise = "--supervise"
	// flagMeasure re-executes the driver, detached, to measure the volumes of
	// a box whose supervisor died (volume.go), outside the state lock.
	flagMeasure = "--measure"
)

// Main is potluck-driver-tart (and zm-run-tart, its old name): one SPEC 11 envelope on stdin, one answer on stdout,
// exit 0; or, re-executed by acquire, a run's supervisor; or the owner's `host set` (hostset.go).
func Main(argv []string) int {
	kitconfig.PrefixFromEnv()
	if len(argv) == 3 && argv[0] == flagSupervise {
		return supervise(argv[1], argv[2])
	}
	if len(argv) == 3 && argv[0] == flagMeasure {
		return measureLeft(argv[1], argv[2])
	}
	if len(argv) == 2 && argv[0] == flagShelfFill {
		return shelfFiller(argv[1], os.Stdin, os.Stderr)
	}
	if len(argv) == 3 && argv[0] == flagHold {
		return hold(argv[1], argv[2])
	}
	if len(argv) == 3 && argv[0] == flagCloudHVVM { // cloudhv_mon.go: one VM's monitor
		return cloudhvMonitor(argv[1], argv[2])
	}
	if len(argv) >= 3 && argv[0] == flagCloudHVExec { // one command in a cloud-hypervisor guest
		return cloudhvExec(argv[1], argv[2:], cloudhvPipes)
	}
	if len(argv) >= 3 && argv[0] == flagCloudHVTTY { // the same, on a terminal
		return cloudhvExec(argv[1], argv[2:], cloudhvOnTerminal)
	}
	if len(argv) > 0 && argv[0] == flagCloudHVNet { // cloudhv_net.go: the root helper
		return cloudhvNetHelper(argv[1:])
	}
	if len(argv) > 0 && argv[0] == "host" { // hostset.go: the owner's override
		return hostCmd(argv[1:], os.Stdin, os.Stdout, os.Stderr)
	}
	if code, done := usageOnly(argv, os.Stdin, os.Stdout, os.Stderr); done {
		return code
	}
	in, _ := io.ReadAll(os.Stdin)
	var req struct {
		Verb   string            `json:"verb"`
		ID     string            `json:"id"`
		Args   json.RawMessage   `json:"args"`
		Config map[string]string `json:"config"`
	}
	var res any
	err := json.Unmarshal(in, &req)
	if err != nil {
		err = refuse("bad_request", "invalid request: %v", err)
	} else {
		res, err = dispatch(req.Verb, req.ID, req.Args, req.Config)
	}
	out := map[string]any{"ok": true, "result": res}
	if err != nil {
		var e refusal
		if !errors.As(err, &e) {
			e = refusal{code: "internal", msg: err.Error()}
		}
		ee := map[string]any{"code": e.code, "message": e.msg}
		if e.data != nil {
			ee["data"] = e.data
		}
		out = map[string]any{"ok": false, "error": ee}
	}
	_ = json.NewEncoder(os.Stdout).Encode(out)
	return 0
}

type drv struct {
	cfg           config
	st            store
	vm            vmLayer
	budget        hostBudget
	budgetLoaded  bool
	nativeRuntime bool
	engine        *dockerIdentity
	budgetErr     error
	began         time.Time // when this verb's call began
}

// free counts the open slots for guests of os (room's count).
func (d *drv) free(os string) (int, error) {
	n, _, err := d.room(os)
	return n, err
}

// room counts the open slots for guests of os, and, when there are none,
// why in words a refusal gives. Live records of this state directory hold
// slots from clone to delete; for macOS, any other running macOS VM on the
// host counts too (Apple's cap is per host). A VM that naps holds no slot
// where the layer keeps nap slots for it (napper, layer.go): then the slots
// bound the VMs awake, and slots and nap slots together every live one. The
// binding's own host limits and the lender's dials (lend.go) bound the cores
// and memory the live records hold together, napping or not. Lock held.
func (d *drv) room(os string) (int, string, error) {
	budget, err := d.requestedHostBudget()
	if err != nil {
		return 0, "", err
	}
	lend, err := d.cfg.lend()
	if err != nil {
		return 0, "", err
	}
	cpuLimit, memLimit := lowest(d.cfg.HostCPULimit, lend.Cores), lowest(d.cfg.HostMemoryLimit, lend.MemoryMB)
	usedCPU, usedMemory := 0, 0
	np, _ := d.vm.(napper)
	if np != nil && np.NapSlots() <= 0 {
		np = nil
	}
	rs := d.st.all()
	if np != nil { // the count a napping box wakes by: here as there, a record that cannot be read refuses
		if rs, err = d.st.readAll(); err != nil {
			return 0, "", err
		}
	}
	for _, r := range rs {
		if !d.st.holdsSlot(r) || cpuLimit <= 0 && memLimit <= 0 {
			continue
		}
		b := r.HostBudget
		if b == nil {
			if ociKataRuntime(r.Config["oci_runtime"]) || r.Config["oci_host_profile"] != "" {
				return 0, "", fmt.Errorf("a live bounded OCI run has no immutable host allocation")
			}
			cpu, _ := strconv.Atoi(r.Config["cpu"])
			mem, _ := strconv.Atoi(r.Config["memory"])
			b = &hostBudget{cpu, mem}
		}
		// A binding's own host limits need both; a dial only what it bounds.
		bounded := d.cfg.HostCPULimit > 0 || d.cfg.HostMemoryLimit > 0
		if (bounded || cpuLimit > 0) && b.CPU <= 0 || (bounded || memLimit > 0) && b.MemoryMiB <= 0 {
			return 0, "", fmt.Errorf("a live run has no verified host allocation")
		}
		usedCPU += b.CPU
		usedMemory += b.MemoryMiB
	}
	used, awake, ours := d.st.slotUse(rs, np, os)
	if os == "darwin" {
		vs, err := d.vm.List()
		if err != nil {
			return 0, "", err
		}
		for _, v := range vs {
			if v.Running && v.Local && !ours[v.Name] {
				if o, err := d.vm.OSOf(v.Name); err == nil && o == "darwin" {
					used++
				}
			}
		}
	}
	free := max(0, d.cfg.slots(os)-used)
	why := ""
	if free == 0 {
		why = fmt.Sprintf("%s (%d in use)", protocol.NoFreeSlot(os), d.cfg.slots(os))
	}
	if np != nil {
		free, why = max(0, min(d.cfg.slots(os)-awake, d.cfg.slots(os)+np.NapSlots()-used)), ""
		if free == 0 {
			why = fmt.Sprintf("%s (%d awake of %d at once, %d boxes of %d in all)", protocol.NoFreeSlot(os), awake, d.cfg.slots(os), used, d.cfg.slots(os)+np.NapSlots())
		}
	}
	// Each limit in turn: the lender's dial names itself when it is the one
	// that leaves no room.
	for _, l := range []struct {
		limit, used, need int
		dial              bool
		what              string
	}{
		{cpuLimit, usedCPU, budget.CPU, lend.Cores > 0 && lend.Cores == cpuLimit, "cores"},
		{memLimit, usedMemory, budget.MemoryMiB, lend.MemoryMB > 0 && lend.MemoryMB == memLimit, "memory"},
	} {
		if l.limit <= 0 {
			continue
		}
		if l.need <= 0 {
			return 0, "", fmt.Errorf("missing host %s budget", map[string]string{"cores": "CPU", "memory": "memory"}[l.what])
		}
		if l.dial && l.need > l.limit { // waiting never lifts it: no slot words
			return 0, "", refuse("unavailable", "this size needs %s, and the machine's owner lends only %s now", amount(l.what, l.need), amount(l.what, l.limit))
		}
		n := max(0, (l.limit-l.used)/l.need)
		if n < free || (n == 0 && why == "") {
			free = n
			// NoFreeSlot first: waiting lifts it (computeapi FullNow).
			if n == 0 && l.dial {
				why = fmt.Sprintf("%s: the machine's owner lends %s now, and running boxes hold %s", protocol.NoFreeSlot(os), amount(l.what, l.limit), amount(l.what, l.used))
			} else if n == 0 {
				why = fmt.Sprintf("%s: this host's %s limit is reached (%s of %s in use)", protocol.NoFreeSlot(os), l.what, amount(l.what, l.used), amount(l.what, l.limit))
			}
		}
	}
	return free, why, nil
}

// holdsSlot says whether a record's guest still holds one of its host's
// slots: its VM may still run (up), or its bounded host parent still has
// processes.
func (s store) holdsSlot(r record) bool {
	if r.up() || r.HostBudget == nil {
		return r.up()
	}
	name := hostParentName(s.dir, r.VM, r.Starts)
	return !(&ownedHostParent{path: filepath.Join(hostCgroupRoot, "potluck.slice", name)}).empty()
}

// slotUse counts the guests of os among rs, a state directory's records.
// live: those that hold a slot or a nap slot (holdsSlot). awake: those that
// hold a slot. Without np the two are the same. With it (a layer with nap
// slots) a guest that gave its slot up for a nap is not awake, and one whose
// hypervisor still runs after its record ended is. A guest still starting
// holds its slot through a nap: the steps of its start are not to be refused.
// vms names the live ones. Lock held.
func (s store) slotUse(rs []record, np napper, os string) (live, awake int, vms map[string]bool) {
	vms = map[string]bool{}
	for _, r := range rs {
		if r.OS != os {
			continue
		}
		holds, up, gaveUp := s.holdsSlot(r), false, false
		if np != nil {
			up, gaveUp = np.Slot(r.VM, r.Config)
		}
		if holds {
			live++
			vms[r.VM] = true
		}
		if up || holds && (!gaveUp || r.State == stStarting) {
			awake++
		}
	}
	return live, awake, vms
}

// lowest is the stricter of two limits, where 0 is none.
func lowest(a, b int) int {
	switch {
	case a <= 0:
		return b
	case b <= 0:
		return a
	}
	return min(a, b)
}

// amount is n cores, or n MiB of memory, in words.
func amount(what string, n int) string {
	if what == "cores" {
		if n == 1 {
			return "1 core"
		}
		return fmt.Sprintf("%d cores", n)
	}
	if n%1024 == 0 {
		return fmt.Sprintf("%d GB of memory", n/1024)
	}
	return fmt.Sprintf("%.1f GB of memory", float64(n)/1024)
}

func (d *drv) describe() map[string]any {
	os, err := d.vm.OSOf(d.cfg.Image)
	verbs := []string{"describe", "acquire", "status", "release", "list", "renew", protocol.VerbProgress, protocol.VerbCancel} // progress.go
	if d.cfg.Kind == "box" {
		verbs = append(verbs, "exec", "spawn", "output", "signal", "port") // procs.go, port.go
		if d.streams() {
			verbs = append(verbs, protocol.VerbStream) // stream.go
		}
		if d.ptyVerbs() {
			verbs = append(verbs, "input") // pty.go
		}
		if d.persists() {
			verbs = append(verbs, "stop", "start") // persist.go
		}
		if boxSecretsServed(os) {
			verbs = append(verbs, "secrets") // secrets.go
		}
	}
	out := map[string]any{"potluck": "potluck/1", "zm": "zm/v0", "name": name, "kind": d.cfg.Kind, "version": version,
		"verbs":     verbs,
		"available": true, "isolation": d.cfg.isolation(), "credentials": false,
		"cost": map[string]any{"unit": costUnit, "amount": 0}, "reports_spend": true,
		"ttl_max_s": d.cfg.TTLMax, "network": d.cfg.netName()}
	why := ""
	if err != nil {
		why = err.Error()
	} else {
		var free int
		full := ""
		_ = d.st.locked(func() error {
			free, full, err = d.room(os)
			n, _ := d.warmLive() // an acquire takes a warm box, or its slot (warm.go)
			free += n
			return err
		})
		out["slots"] = map[string]any{"os": os, "total": d.cfg.slots(os), "free": free}
		if d.cfg.Kind == "box" {
			out["size"] = map[string]any{"name": d.cfg.Size, "os": os, "cpu": d.cfg.CPU, "memory_mb": d.cfg.Memory}
		}
		switch {
		case err != nil:
			why = err.Error()
		case free == 0:
			why = full
		}
	}
	h := d.cfg.host() // hostmode.go
	out["host"] = d.hostDescribe(h)
	if why == "" {
		why = h.refusal()
	}
	caps := []string{"clean-checkout", "net:" + strings.Fields(d.cfg.netName())[0], protocol.CapAcquireProgress} // progress.go
	if d.cfg.Kind == "box" && d.cfg.JITRunnerDir != "" {
		// jit_guard: the runner stops a job the broker would not serve
		caps = append(caps, "github-jit", "github-jit-guard", protocol.CapJITGuardPrivate)
		if boxSecretsServed(os) {
			// jit_guard.run: the hook holds the job for the door's ready
			// marker, a box secret, so only where box secrets are served.
			caps = append(caps, protocol.CapJITGuardRun)
			// jit_guard.run's re-guard: a job of another run held for the
			// broker's re-guard marker (jitLaunch).
			caps = append(caps, protocol.CapJITGuardReguard)
		}
	}
	if d.cfg.Kind == "box" {
		caps = append(caps, "base64")             // exec's encoding (exec.go): every box serves it
		caps = append(caps, protocol.CapHostLend) // room and the disk floor read the dials at every acquire (lend.go)
		if boxSecretsServed(os) {
			// exec's secrets and the secrets verb (exec.go, secrets.go): only
			// where the guest has a memory filesystem to put them in.
			caps = append(caps, "secrets", "box-secrets")
		}
		if d.ptyVerbs() {
			caps = append(caps, "pty") // spawn's pty (pty.go)
		}
	}
	if d.cfg.Kind == "box" && vmLayers[d.cfg.VM] {
		caps = append(caps, protocol.CapVM) // a guest kernel of each box's own (an OCI runtime may be gVisor: unlisted)
	}
	if d.cfg.Kind == "box" && d.cfg.VM == "oci" {
		caps = append(caps, "net-off") // acquire's net (jobNet): off makes the box with network none
		if d.cfg.Root {
			caps = append(caps, "root") // sudo works in the box (oci_root.go)
		}
		if d.cfg.Docker {
			caps = append(caps, "docker") // rootless docker run works in the box
		}
	}
	if d.cfg.Kind == "box" && d.cfg.VM == "cloudhv" && d.cfg.Root {
		// cloudhv.go parseCloudhvRoot: the guest's own root, in a VM of the
		// box's own whose fence is on the host.
		caps = append(caps, protocol.CapRoot, protocol.CapRootVM)
		if d.cfg.Docker {
			caps = append(caps, protocol.CapDocker) // the image's Docker, up before the box is ready
		}
	}
	if d.cfg.Kind == "box" && d.cfg.tartRoot() {
		// Tart root=on (oci_root.go parseTartRoot): the image's sudo, kept by
		// the owner's word, on a macOS guest only.
		switch {
		case err != nil: // why says the image is missing
		case os == tartRootOS:
			caps = append(caps, "root")
		case why == "":
			why = "root=on is for macOS images on tart: this image is " + os + ", whose root would hold NET_ADMIN and NET_RAW in the VM"
		}
	}
	if d.persists() {
		caps = append(caps, "persist") // acquire's persist, verbs stop and start (persist.go)
		out["disks"] = d.disks()
	}
	if d.volumes() {
		caps = append(caps, "volumes", protocol.CapVolumesSeal, protocol.CapVolumesKeep) // acquire's volumes (volume.go), mode build and release's seal (volume_seal.go) and keep (volume_keep.go)
		out["volumes"] = d.volDescribe()
	}
	if s, ok := d.shelfDescribe(); ok {
		out["shelf"] = s             // shelf.go
		caps = append(caps, "shelf") // every box handed out from now on has it read-only (cacheArgs; warm.go replaces warm boxes without it)
	}
	if d.cfg.Kind == "box" && d.cfg.Warm > 0 {
		out["warm"] = d.warmDescribe() // warm.go
	}
	if d.databaseSupported() {
		caps = append(caps, protocol.CapDatabase)
	}
	if d.cfg.JITRunnerDir != "" {
		if rs := d.st.runnerStatuses(d.cfg.runnerImages()); len(rs) > 0 {
			out["runners"] = rs // runner_status.go: one per image
		}
	}
	if os != "" {
		caps = append(caps, "os:"+os)
	}
	out["capabilities"] = caps
	if why != "" {
		out["available"], out["why"] = false, why
	}
	return out
}

var (
	scriptRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)
	commitRe = regexp.MustCompile(`^[0-9a-f]{40}([0-9a-f]{24})?$`)
	handleRe = regexp.MustCompile(`^(db|run|box):([^/]*)/(.*)$`)
	idRe     = regexp.MustCompile(`^r[0-9a-f]{12}$`)
)

// spend is r's time so far: to its End, else to the instant it was read
// under the lock (store.stamp), never to a later time.Now(): an end stamped
// after the read is then never earlier than what the read answered.
func (d *drv) spend(r record) map[string]any {
	end := r.End
	if end.IsZero() {
		end = r.asOf
	}
	return map[string]any{"unit": costUnit, "amount": float64(r.upMs(end)) / 60000}
}

// supervisorNeverStarted is whether r is a record no supervisor ever got
// going for, bootTimeout seconds (and the acquire's 15 s of grace) after
// it began: the sweep ends it, and the job list counts it as ended (Jobs),
// both as endNeverStarted leaves it.
func (r record) supervisorNeverStarted(bootTimeout int, now time.Time) bool {
	return r.State == stStarting && r.Starts == 0 && !r.Answered && r.Supervisor == 0 && now.Sub(r.Start) > time.Duration(bootTimeout+15)*time.Second
}

// upMs is how many milliseconds r was up from its start to end: for a
// persistent box only its time up, since a stopped box is not billed
// (persist.go). The spend and the lender's job list (jobs.go) both count it.
func (r record) upMs(end time.Time) int64 {
	if !r.Persist {
		return end.Sub(r.Start).Milliseconds()
	}
	ms := r.RanMs
	if !r.Seg.IsZero() && end.After(r.Seg) { // as stoppedAt counts it
		ms += end.Sub(r.Seg).Milliseconds()
	}
	return ms
}

func (d *drv) answer(r record) map[string]any {
	ttl := int(r.Deadline.Sub(r.RunStart).Seconds() + 0.5)
	out := map[string]any{"handle": r.Handle, "expires_at": r.wireDeadline().Format(time.RFC3339Nano), "ttl_s": ttl,
		"commit": r.Commit, "log": r.Log, "spend": d.spend(r)}
	if r.Kind == "box" {
		delete(out, "log")
		if r.Commit == "" {
			delete(out, "commit")
		}
		out["size"], out["image_digest"] = d.cfg.Size, r.Digest
		out["net"] = d.cfg.boxNet(r)
		if r.Database != nil {
			out["database"] = r.Database
		}
		if len(r.Volumes) > 0 {
			out["volumes"] = volAnswer(r) // volume.go
		}
	}
	return out
}

// find loads a handle of this binding: SPEC 20's bad_request and not_found.
func (d *drv) find(handle string) (record, error) {
	m := handleRe.FindStringSubmatch(handle)
	if m == nil || m[1] != d.cfg.Kind || m[2] != d.cfg.Target || m[3] == "" {
		return record{}, refuse("bad_request", "%q is not a handle of this binding", handle)
	}
	if !idRe.MatchString(m[3]) {
		return record{}, refuse("not_found", "no %s", handle)
	}
	r, err := d.st.read(m[3])
	if err != nil || r.Target != d.cfg.Target || r.State == stFailed || r.Warm {
		return record{}, refuse("not_found", "no %s", handle)
	}
	d.vm = r.bindLayer(d.vm)
	return r, nil
}

func (d *drv) status(handle string) (any, error) {
	r, err := d.find(handle)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"handle": r.Handle, "state": r.wireState(), "commit": r.Commit,
		"expires_at": r.wireDeadline().Format(time.RFC3339Nano), "spend": d.spend(r)}
	if r.Commit == "" {
		delete(out, "commit")
	}
	if r.unsaid() { // how it ended is said with its end
		return out, nil
	}
	if r.Exit != nil {
		out["exit"] = *r.Exit
	}
	if why := r.jobWhy(); why != "" { // kept by the pool and shown to its admins: redacted, as the job list's
		out["why"] = why
	}
	if r.WhyCode != "" {
		out["why_code"] = r.WhyCode
		if r.LimitMB > 0 {
			out["limit_mb"] = r.LimitMB
		}
	}
	if r.Rules != "" && r.live() {
		out["isolation"] = r.Rules // softnetwatch.go
	}
	return out, nil
}

func (d *drv) list() any {
	es := []map[string]any{}
	for _, r := range d.st.all() {
		if r.Target == d.cfg.Target && r.State != stFailed && !r.Warm { // a warm box is nobody's handle (warm.go)
			es = append(es, map[string]any{"handle": r.Handle, "request_id": r.Key, "state": r.wireState(),
				"expires_at": r.wireDeadline().Format(time.RFC3339Nano)})
		}
	}
	return map[string]any{"handles": es}
}

// release ends a box (or run). With seal (volumes-seal), a box that is
// ready and not past its deadline has its build volumes sealed (pruned to
// keep first, when it names any: volume_keep.go), any other release deletes
// them; either way before it answers (volume_seal.go). It succeeds once the
// VM is gone; until then it is unavailable, and asking again is safe
// (ending.go). The box's end, and so its spend, is the first request's. It is
// recorded before the sweep, which asks the VM layer and may hang: from then
// on the box ends whether or not this verb answers.
func (d *drv) release(handle string, raw json.RawMessage) (any, error) {
	r, err := d.find(handle)
	if err != nil {
		return nil, err
	}
	var a struct {
		Seal bool     `json:"seal"`
		Keep []string `json:"keep"`
	}
	if len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &a); err != nil {
			return nil, refuse("bad_request", "bad args: %v", err)
		}
	}
	if a.Keep != nil {
		if !a.Seal {
			return nil, refuse("bad_request", "keep is for a release with seal")
		}
		if err := protocol.KeepPathsOK(a.Keep); err != nil {
			return nil, refuse("bad_request", "%v", err)
		}
	}
	out := map[string]any{"released": false}
	first, runPID := false, 0
	end := func(r *record) error {
		switch {
		case r.live(), r.State == stStopped: // a stopped box's kept disk goes too
			first, runPID = true, r.RunPID
			now := time.Now().UTC()
			// Past its deadline the box has expired, even before its supervisor saw it: never sealed.
			r.Seal = a.Seal && r.State == stReady && !now.After(r.Deadline) && r.builds()
			if r.Seal {
				r.Keep = a.Keep
			}
			r.ends(stReleased, now, r.cause)
		case r.State == stEnded:
			out["exit"] = *r.Exit
		}
		return nil
	}
	// A box whose supervisor died, or whose kept disk's time is up, has ended
	// already: the sweep says when and how, then release finds it so.
	if alive(r.Supervisor) || r.State == stStopped && time.Now().Before(r.Deadline) {
		if r, err = d.st.update(r.ID, end); err != nil {
			return nil, err
		}
	}
	if err := d.prepare("release"); err != nil {
		return nil, err
	}
	if !first {
		r, err = d.st.update(r.ID, end)
		if errors.Is(err, os.ErrNotExist) { // so old that the sweep above forgot it
			return nil, refuse("not_found", "no %s", handle)
		}
		if err != nil {
			return nil, err
		}
	}
	if first { // while it still runs (shelf_queue.go)
		collectShelfWants(d.cfg, d.vm, r, io.Discard, shelfWantsEndFor)
	}
	if r.Ending { // the supervisor sees the state too; ending it here makes release synchronous
		if err := d.waitGone(r.ID, runPID, d.began.Add(releaseFor)); err != nil {
			return nil, refuse("unavailable", "%s has ended, but its VM is not deleted yet (%s): %s keeps trying; release it again in a moment", r.Handle, endWhy(err), kitconfig.Program)
		}
		out["released"] = r.State == stReleased
	}
	if r.Ending || r.Seal { // a repeat too: the first may have answered before the box was gone
		d.endBuilds(r) // volume_seal.go: sealed or deleted before the answer
	}
	out["spend"] = d.spend(r)
	return out, nil
}

func (d *drv) renew(handle string, raw json.RawMessage) (any, error) {
	r, err := d.find(handle)
	if err != nil {
		return nil, err
	}
	var a struct {
		TTL int `json:"ttl_s"`
	}
	_ = json.Unmarshal(raw, &a)
	if a.TTL <= 0 {
		return nil, refuse("bad_request", "renew needs ttl_s")
	}
	var at time.Time
	_, err = d.st.update(r.ID, func(r *record) error {
		if !r.live() {
			return refuse("conflict", "%s is %s", r.Handle, r.State)
		}
		at = time.Now().UTC().Add(time.Duration(a.TTL) * time.Second)
		if at.After(r.since().Add(time.Duration(d.cfg.TTLMax) * time.Second)) {
			return refuse("bad_request", "past the lifetime cap of %d s since acquire (or start)", d.cfg.TTLMax)
		}
		r.Deadline = at
		return nil
	})
	if err != nil {
		return nil, err
	}
	return map[string]any{"expires_at": at.Format(time.RFC3339Nano)}, nil
}

// bound gives every call of d's layer that lists, deletes or inspects until by,
// all together, for as long as undo has not run: what is asked with the
// state lock held.
func (d *drv) bound(by time.Time) (undo func()) {
	was := d.vm
	if o, ok := was.(ociCLI); ok {
		o.by = by
		d.vm = o
	}
	return func() { d.vm = was }
}

// sweep ends what a dead supervisor left, deletes this state directory's VMs
// no live record holds, forgets old records, and sets aside a file an
// unclean shutdown left in a record's place (setAsideTorn), for as long as
// an ended record is kept.
//
// It takes the state lock itself, only to read and change records, never
// while a layer that may hang is asked what it holds or to delete a box:
// other verbs wait for that lock, a release that has its box's end to record
// among them. That is safe because a record is saved before its VM or volume
// is made: what the layer listed before the records were read, and no record
// names, is nobody's; and a deleted box never comes back, nor is its VM's name
// used again. What may live again under its name is ended under the lock: a
// kept box is powered off, since a start boots the same VM, and a named volume
// is deleted, since a later box may name it. Both together have sweepEndFor;
// the warm boxes, counted and made under the lock too, have it once more.
func (d *drv) sweep() error {
	began := time.Now()
	eerr := d.knowEngine(began.Add(sweepLookFor))
	var due []ending
	var held map[string]bool // the VMs records hold
	if err := d.st.locked(func() error { due, held = d.sweepRecords(eerr == nil); return nil }); err != nil {
		return err
	}
	for by, i := time.Now().Add(sweepEndFor), 0; i < len(due) && time.Now().Before(by); i++ {
		if !due[i].kept() {
			d.sweepEnd(due[i], by, d.st.update) // ending.go
		}
	}
	var vms []vmInfo
	var vols []string
	err := eerr
	if err == nil {
		vms, vols, err = d.look(began.Add(sweepLookFor + sweepEndFor))
	}
	by := time.Now().Add(sweepEndFor)
	unheld := func(v vmInfo) bool { return v.Local && d.st.ownVM(v.Name) && !held[v.Name] }
	if lerr := d.st.locked(func() error {
		defer d.bound(by)()
		for _, e := range due { // whatever d's own layer answers: the box may be another one's
			if e.kept() && time.Now().Before(by) {
				d.sweepEnd(e, by, d.st.change)
			}
		}
		if err != nil {
			return nil
		}
		if slices.ContainsFunc(vms, unheld) { // an orphan, or a box made since the records were read
			held = holding(d.st.all())
		}
		d.sweepVolumes(vols) // volume.go
		return nil
	}); lerr != nil {
		return lerr
	}
	if err != nil { // the layer is missing (describe says so), or does not answer: nothing more is asked of it
		var slow interface{ Timeout() bool }
		if errors.Is(err, errNoAnswer) || errors.As(err, &slow) && slow.Timeout() {
			fmt.Fprintln(os.Stderr, "potluck-driver-tart: nothing left behind is cleaned up, and no warm box made, until this answers in time:", err)
		}
		return nil
	}
	listed := map[string]bool{}
	for _, v := range vms {
		listed[v.Name] = true
		if unheld(v) && time.Now().Before(by) {
			if err := d.vm.Destroy(v.Name, 0, time.Now().Add(sweepTryFor)); err != nil { // the next sweep's
				fmt.Fprintln(os.Stderr, "potluck-driver-tart:", err)
			}
		}
	}
	undo := d.bound(by)
	if v, ok := d.vm.(volumer); ok { // cow copies whose box is gone with no Destroy to delete them (volume.go)
		v.SweepLeaks(func(vm string) bool {
			// It lists volumes only now: a box made since is in the records only now.
			return !d.st.ownVM(vm) || listed[vm] || held[vm] || slices.ContainsFunc(d.st.all(), func(r record) bool {
				return r.VM == vm && (r.holdsVM() || alive(r.Supervisor)) // a supervisor that runs may be making the box's cow copies still
			})
		})
	}
	undo()
	return d.st.locked(func() error {
		defer d.bound(time.Now().Add(sweepEndFor))()
		d.sweepShelfQueue() // shelf_queue.go
		d.fillWarm()        // warm.go
		return nil
	})
}

// knowEngine makes an OCI layer's engine known, or says why it cannot. Fresh
// metadata requests also sweep before their first acquire: it establishes
// the same verified local producer first, and never mutates a selected
// context merely because no allocation has initialized this process yet.
func (d *drv) knowEngine(by time.Time) error {
	o, ok := d.vm.(ociCLI)
	if !ok || o.engineHost != "" {
		return nil
	}
	o.by = by
	id, err := o.verifyEngine()
	if err != nil {
		return err
	}
	snapshot := id.allocation()
	o.by, o.engineHost, o.engine = time.Time{}, id.endpoint, &snapshot
	d.vm, d.engine = o, &id
	return nil
}

// look is what the layer holds, its VMs and its named volumes, asked until by.
func (d *drv) look(by time.Time) (vms []vmInfo, vols []string, err error) {
	defer d.bound(by)()
	if vms, err = d.vm.List(); err != nil {
		return nil, nil, err
	}
	if v, ok := d.vm.(volumer); ok {
		if vols, err = v.LayerVolumes(); err != nil && !errors.Is(err, errNoAnswer) {
			vols, err = nil, nil // it answers that it cannot list them: the rest goes on
		}
	}
	return vms, vols, err
}

// sweepRecords writes down the end of every box whose supervisor is dead,
// forgets old records, and answers the records whose VM is to go now and the
// VMs records hold. When the engine is not known it only answers the first.
// Lock held.
func (d *drv) sweepRecords(known bool) (due []ending, held map[string]bool) {
	if !known {
		return dueEnds(d.st.all()), nil
	}
	rs := d.st.scan(d.st.setAsideTorn)
	due = dueEnds(rs) // ending.go
	for i := range rs {
		r := &rs[i]
		pid, ended := 0, false
		switch {
		case r.Ending: // in due already
		case r.State == stStopped && time.Now().After(r.Deadline): // the kept disk's time is up
			r.ends(stExpired, time.Now().UTC(), because("its kept disk expired"))
			ended = true
		case r.State == stStopped: // kept: never an orphan
		case r.live() && r.Persist && r.Supervisor > 0 && !alive(r.Supervisor):
			pid, ended = r.RunPID, true
			stoppedAt(r, because("its supervisor died"), d.st.lastBeat(r.ID)) // persist.go: the disk is kept, as on any stop
		case r.live() && r.Supervisor > 0 && !alive(r.Supervisor):
			// It ran until the last its files show of it (jobs.go lastSeen), not until
			// this sweep, which may come days later: read before anything here writes.
			end := d.st.lastSeen(*r)
			r.ends(stLost, end, because("its supervisor died"))
			if !r.RunStart.IsZero() && end.After(r.Deadline) { // it ran out its time, judged by when it ended, not by when this sweep came
				r.State, r.Exit, r.cause = stExpired, nil, cause{}
				if r.Kind != "box" {
					code := 124
					r.Exit = &code
				}
			}
			pid, ended = r.RunPID, true
		case r.supervisorNeverStarted(d.cfg.BootTimeout, time.Now()):
			// No supervisor ever got going: one records its own pid first thing
			// (supervise), and the driver that spawned it saves it too, so the
			// driver died between saving the record and spawning it (acquire.go).
			// The acquire gave up waiting (waitStarted) after the same time. A
			// record past starting or answered is never ended here: one written
			// before supervisors recorded their pid may have none and be held. Nor
			// is a kept box starting again (Starts): Start is its first acquire's
			// time, and its disk is the user's.
			d.st.endNeverStarted(r) // before anything here writes: its end is the last its files show of it
			pid, ended = r.RunPID, true
		case r.Warm && !r.live() && (r.State != stFailed || time.Since(r.End) > warmBackoff) && !alive(r.Supervisor):
			d.st.remove(*r) // warm.go: an ended warm box was nobody's (a failed one is kept a while: fillWarm's backoff)
		case r.live() || r.State == stFailed && alive(r.Supervisor):
		case !r.End.IsZero() && time.Since(r.End) > keepFor || r.State == stFailed && time.Since(r.Start) > time.Hour:
			d.st.remove(*r)
		}
		if ended && d.st.save(*r) == nil {
			due = append(due, ending{*r, pid})
		}
		if !r.live() {
			d.st.endProcs(r.ID) // processes end with the box
		}
	}
	d.st.sweepTorn()
	d.st.sweepProgress() // progress.go
	return due, holding(rs)
}

// holding is the VMs of the records of rs that hold theirs.
func holding(rs []record) map[string]bool {
	held := map[string]bool{}
	for _, r := range rs {
		if r.holdsVM() {
			held[r.VM] = true
		}
	}
	return held
}

// holdsVM says whether r's VM is its own still: never an orphan.
func (r record) holdsVM() bool {
	return r.up() || r.State == stStopped || r.State == stFailed && alive(r.Supervisor)
}
