package vmhost

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"os"
	"slices"
	"strings"
	"syscall"
	"time"
)

// A running Tart box's rules follow this Mac's addresses. Its block rules
// (softnetrules.go) name every address the Mac holds, and a Mac can gain one
// while a box runs (a new DHCP lease on a Mac with a public address, an alias
// added by hand). So the box's supervisor, which lives exactly as long as the
// box (the deadman guard ends the VM when it goes) and not as long as the
// daemon, holds Softnet's control channel: tart passes it to Softnet
// (--net-softnet-control-fd), and Softnet replaces a running box's allow and
// block lists whole on softnet.policy.set, clearing the flows it tracks, so
// a connection already open to a newly blocked address is judged again on
// its next packet. Every second the supervisor reads the Mac's addresses and
// sends the box's rules again when they lack one. A Tart older than the
// option (tartSoftnetControl) boots the box with its boot-time rules alone,
// and the box's status says so for its life.
//
// A box's rules only grow: an address the Mac drops stays blocked for the
// box's life (it is no longer the Mac's, so a box only loses whoever holds it
// next), so an address that goes and comes back is never open. IPv6 needs
// nothing: Softnet passes only IPv4 and ARP from a VM, and hostBlockAddrs
// skips it. When an address cannot be read or Softnet does not take the rules,
// the box keeps the rules it has, its record says why (the status answer's
// "isolation"), and the next second tries again. When Softnet has closed the
// channel the rules can no longer change: that is said for the rest of the
// box's life. A box is never stopped for any of these, since its job would
// die with it.

// softnetControlFD is where tart finds Softnet's control channel: fd 3 is
// the deadman guard's.
const softnetControlFD = 4

// softnetWatchEvery is how often a box's supervisor reads this Mac's
// addresses; softnetReplyWait how long Softnet has to answer a change. Tests
// shorten them.
var (
	softnetWatchEvery = time.Second
	softnetReplyWait  = 5 * time.Second
)

// softnetPublicRetry is how long a box's watcher waits to ask for this Mac's
// public address again after no one could say it: the sources were given
// publicAddrWait each time, and every box's watcher asks.
const softnetPublicRetry = time.Minute

// errSoftnetGone is Softnet's end of the control channel closed: no rule of
// the box can change again.
var errSoftnetGone = errors.New("Softnet closed the box's control channel")

// softnetControl is the supervisor's end of one box's Softnet control
// channel, and the addresses Softnet blocks one by one for that box: the
// boot's, then each set Softnet took.
type softnetControl struct {
	conn  net.Conn
	in    *bufio.Reader
	id    uint64
	block []netip.Addr
}

// newSoftnetControl makes a box's control channel for a boot that blocks
// block: the supervisor's end, and tart's, to hand it at softnetControlFD.
func newSoftnetControl(block []netip.Addr) (*softnetControl, *os.File, error) {
	syscall.ForkLock.RLock() // no child started meanwhile inherits either end
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, fmt.Errorf("cannot make the box's Softnet control channel: %w", err)
	}
	ours := os.NewFile(uintptr(fds[0]), "softnet-control")
	theirs := os.NewFile(uintptr(fds[1]), "softnet-control-tart")
	conn, err := net.FileConn(ours)
	ours.Close()
	if err != nil {
		theirs.Close()
		return nil, nil, fmt.Errorf("cannot make the box's Softnet control channel: %w", err)
	}
	return &softnetControl{conn: conn, in: bufio.NewReader(conn), block: slices.Clone(block)}, theirs, nil
}

func (c *softnetControl) close() { c.conn.Close() }

// set has Softnet replace the box's rules with ones that block block, and
// waits for its answer.
func (c *softnetControl) set(block []netip.Addr) error {
	c.id++
	req, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": c.id, "method": "softnet.policy.set",
		"params": map[string][]string{
			"allow": strings.Split(SoftnetAllowRules(), ","),
			"block": strings.Split(softnetBlockRulesOf(block), ","),
		}})
	if err != nil {
		return err
	}
	if err := c.conn.SetDeadline(time.Now().Add(softnetReplyWait)); err != nil {
		return controlErr(err)
	}
	if _, err := c.conn.Write(append(req, '\n')); err != nil {
		return controlErr(err)
	}
	for {
		line, err := c.in.ReadBytes('\n')
		if err != nil {
			return controlErr(err)
		}
		var rep struct {
			ID     *uint64         `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  *struct {
				Code    int    `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.Unmarshal(line, &rep); err != nil {
			return fmt.Errorf("Softnet answered what is not JSON-RPC: %.200q", line)
		}
		if rep.ID != nil && *rep.ID < c.id {
			continue // a set that timed out answered late
		}
		if rep.Error != nil {
			return fmt.Errorf("Softnet refused the rules: %.200s (code %d)", rep.Error.Message, rep.Error.Code)
		}
		if rep.ID == nil || *rep.ID != c.id || len(rep.Result) == 0 {
			return fmt.Errorf("Softnet answered another request: %.200q", line)
		}
		c.block = slices.Clone(block)
		return nil
	}
}

// controlErr is err from the control channel, errSoftnetGone when Softnet's
// end is closed.
func controlErr(err error) error {
	if errors.Is(err, io.EOF) || errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, net.ErrClosed) {
		return fmt.Errorf("%w (%v)", errSoftnetGone, err)
	}
	return fmt.Errorf("Softnet did not answer: %w", err)
}

// softnetHeld is an isolated Tart boot's held pipe (the deadman guard's
// stdin) with the box's control channel, which the supervisor holds as long.
type softnetHeld struct {
	io.WriteCloser
	ctl *softnetControl // nil: this Tart could not be handed one
	// fixed is, with no ctl, why the box's rules cannot follow this Mac's
	// addresses (noSoftnetControl).
	fixed string
}

// rulesWatch keeps one box's rules up with this Mac's addresses.
type rulesWatch struct {
	ctl  *softnetControl
	seen []netip.Prefix // the Mac's addresses when the public address was last read for them; nil before
	gone string         // why the rules can no longer change ("": they can)
	now  func() time.Time
	// pubFailed is when the public address was last asked for and not known,
	// pubWhy why; it is not asked again until softnetPublicRetry has passed.
	pubFailed time.Time
	pubWhy    string
}

func newRulesWatch(ctl *softnetControl) *rulesWatch { return &rulesWatch{ctl: ctl, now: time.Now} }

// tick reads this Mac's addresses and has Softnet block any the box's rules
// lack. It answers why the box may still reach an address of this Mac (""
// when it may reach none); a panic in it is that answer too, and the next
// tick runs as any other.
func (w *rulesWatch) tick(ctx context.Context) (why string) {
	if w.gone != "" {
		return w.gone
	}
	defer func() {
		if p := recover(); p != nil {
			why = fmt.Sprintf("the box's rule watcher failed (%v) and runs again in %s; until then the box keeps the rules it has", p, softnetWatchEvery)
		}
	}()
	as, err := HostAddresses()
	if err != nil {
		return fmt.Sprintf("%v; the box keeps the rules it has, which block every address this Mac had until then, and the read is tried again in %s", err, softnetWatchEvery)
	}
	if why := w.add(hostBlockAddrs(as)); why != "" {
		return why
	}
	if slices.Equal(as, w.seen) {
		return ""
	}
	// The Mac's addresses changed: the network the internet sees it from
	// may have too. Its own are blocked above, before this asks.
	if at := w.now(); !w.pubFailed.IsZero() && !at.Before(w.pubFailed) && at.Sub(w.pubFailed) < softnetPublicRetry {
		return w.pubWhy
	}
	pub, err := publicBlock(ctx)
	if err != nil {
		w.pubFailed = w.now()
		w.pubWhy = fmt.Sprintf("this Mac's addresses changed and %v; its own addresses are blocked, and the public address is asked again in %s", err, softnetPublicRetry)
		return w.pubWhy
	}
	w.pubFailed = time.Time{}
	if why := w.add(blockAddrsFor(nil, pub)); why != "" {
		return why
	}
	w.seen = as
	return ""
}

// add has Softnet block as besides what the box's rules block, when any of
// as is new. It answers why it could not ("": it did, or nothing was new).
func (w *rulesWatch) add(as []netip.Addr) string {
	want := sortedAddrs(append(slices.Clone(w.ctl.block), as...))
	if len(want) == len(w.ctl.block) { // a box's rules only grow: no more is nothing new
		return ""
	}
	err := w.ctl.set(want)
	switch {
	case errors.Is(err, errSoftnetGone):
		w.gone = fmt.Sprintf("%v: this box's rules can no longer change, so an address this Mac gained since it booted is open to it until it ends (it is not stopped, its job would die)", err)
		return w.gone
	case err != nil:
		return fmt.Sprintf("an address this Mac gained is not yet blocked for this box: %v; tried again in %s", err, softnetWatchEvery)
	}
	return ""
}

// keepRules runs the box's rule watcher until the VM exits, when its boot
// held a Softnet control channel. Each change of why the box may reach an
// address of this Mac goes to its log and its record (reportRules).
func (s *sup) keepRules(exited <-chan struct{}) {
	h, ok := s.held.(softnetHeld)
	if !ok {
		return
	}
	if h.ctl == nil {
		s.reportRules(h.fixed) // for the box's life: nothing can change its rules
		return
	}
	w := newRulesWatch(h.ctl)
	t := time.NewTicker(softnetWatchEvery)
	defer t.Stop()
	last := ""
	for {
		if why := w.tick(context.Background()); why != last {
			s.reportRules(why)
			last = why
		}
		select {
		case <-exited:
			return
		case <-t.C:
		}
	}
}

// reportRules records why this box may reach an address of this Mac (""
// when it no longer may) in its log and on its record.
func (s *sup) reportRules(why string) {
	line := why
	if line == "" {
		line = "the box's Softnet rules block every address this Mac has again"
	}
	fmt.Fprintln(s.log, "potluck-driver-tart: "+line)
	_, _ = s.st.update(s.id, func(r *record) error {
		if r.Starts == s.starts {
			r.Rules = why
		}
		return nil
	})
}
