package cli

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/sengirunners/potluck/hostsetup"
	"github.com/sengirunners/potluck/kit/project"
	"github.com/sengirunners/potluck/kit/tailnet/tailnettest"
)

var hostLinkRe = regexp.MustCompile(`\n  (https://potluck\.sh/join#h1\.[A-Za-z0-9_-]+)\n`)

// invite --host prints a host link first, then the host line and the
// tailnet step; --json carries it; with --image there is none. join refuses
// the link before anything is spent, and host shares with it as with the
// code, and keeps neither in its record.
func TestHostInviteLink(t *testing.T) {
	tn := tailnettest.New()
	owner := startMachine(t, tn, "owner", "owner@example.com")
	lender := soloMachineOn(t, tn, "")
	owner.ok(t, "create", "friends")

	out := owner.ok(t, "invite", "judy", "--host")
	l, line := hostLinkRe.FindStringSubmatch(out), hostCodeRe.FindStringSubmatch(out)
	if l == nil || line == nil || strings.Index(out, l[1]) > strings.Index(out, "potluck host '") ||
		!strings.Contains(out, "its page shows them how to share their machine (on a Mac, with the Potluck app)") || !strings.Contains(out, "over Tailscale") {
		t.Fatalf("invite --host:\n%s", out)
	}
	link, code := l[1], line[1]
	if kind, c, _, err := project.LinkOf(link); err != nil || kind != project.LinkHost || c != code {
		t.Fatalf("the link reads as %q %q %v, want the host line's code %q", kind, c, err, code)
	}
	var answer struct{ Code, Link string }
	if err := json.Unmarshal([]byte(owner.ok(t, "--json", "invite", "kim", "--host")), &answer); err != nil || !strings.HasPrefix(answer.Link, JoinPage+"#h1.") {
		t.Fatalf("invite --host --json: %+v %v", answer, err)
	}
	if out := owner.ok(t, "invite", "dee", "--host", "--image", refPin); strings.Contains(out, "#h1.") || !strings.Contains(out, "a link cannot carry --image") {
		t.Fatalf("invite --host --image:\n%s", out)
	}

	// join refuses the host link, says what to run, and spends nothing.
	o, e, c := lender.run(t, "join", link)
	if c != 2 || !strings.Contains(e, "which join does not do") || !strings.Contains(e, "potluck host '<the same link>'") || strings.Contains(o+e, code) || strings.Contains(o+e, link) {
		t.Fatalf("join '<host link>': exit %d\n%s%s", c, o, e)
	}
	if out := lender.ok(t, "join", code); !strings.Contains(out, "joined pool friends") {
		t.Fatalf("join '<the same code>' after the refusal:\n%s", out)
	}
}

// host takes a host link as it takes the code: in the background run the
// app starts (the invite on stdin), it shares, and neither the link nor the
// code reaches the background run's argv, its words, the setup record or
// host status.
func TestHostFromALink(t *testing.T) {
	tn := tailnettest.New()
	owner := startMachine(t, tn, "owner", "owner@example.com")
	lender := soloMachineOn(t, tn, "")
	owner.ok(t, "create", "friends")
	out := owner.ok(t, "invite", "judy", "--host")
	l, line := hostLinkRe.FindStringSubmatch(out), hostCodeRe.FindStringSubmatch(out)
	if l == nil || line == nil {
		t.Fatalf("invite --host:\n%s", out)
	}
	link, code := l[1], line[1]
	old := hostSpawn
	t.Cleanup(func() { hostSpawn = old })
	var args []string
	var stdin string
	hostSpawn = func(a []string, arg string, log, lock *os.File) (int, error) {
		args, stdin = a, arg
		return 4242, nil
	}
	share := []string{"--image", refPin, "--sizes", "c1m2", "--name-prefix", "lender", "--reclaim-idle-s", "0", "--no-sudo"}
	lender.ok(t, append([]string{"host", link, "--detach"}, share...)...)
	if stdin != link {
		t.Fatalf("host --detach: stdin %q, want the link", stdin)
	}
	for _, a := range args {
		if strings.Contains(a, link) || strings.Contains(a, code) || strings.Contains(a, "#h1.") {
			t.Fatalf("the background run's argv holds the invite: %q", args)
		}
	}
	o, e, c := lender.runIn(t, stdin+"\n", args...)
	if c != 0 || !strings.Contains(o, "shared lender-c1m2") || !strings.Contains(o, "friends") {
		t.Fatalf("the background run: exit %d\n%s%s", c, o, e)
	}
	secret := code[strings.LastIndex(code, ":")+1:]
	_, enc, _ := strings.Cut(link, "#")
	for _, leak := range []string{link, enc, code, secret} {
		if strings.Contains(o+e, leak) {
			t.Fatalf("the background run's words hold %q:\n%s%s", leak, o, e)
		}
		raw, err := os.ReadFile(filepath.Join(lender.home, hostsetup.FileName))
		if err != nil || strings.Contains(string(raw), leak) {
			t.Fatalf("setup record (%v) holds %q:\n%s", err, leak, raw)
		}
		if st := lender.ok(t, "--json", "host", "status"); strings.Contains(st, leak) {
			t.Fatalf("host status holds %q:\n%s", leak, st)
		}
	}
}

// The whole line invite printed, pasted where only the invite goes, is
// refused with words that say what to paste, before anything runs.
func TestHostRefusesTheWholeLine(t *testing.T) {
	tn := tailnettest.New()
	lender := soloMachineOn(t, tn, "")
	code := "potluck-owner.loop.ts.net:abcdefabcdefabcd:ABCD-EFGH"
	link := project.InviteLink(JoinPage, project.LinkHost, code)
	for _, pasted := range []string{"potluck host '" + code + "'", "potluck host '" + link + "'", "'" + code + "'"} {
		o, e, c := lender.runIn(t, pasted+"\n", "host", "--invite-stdin", "--no-sudo")
		if c != 2 || !strings.Contains(e, "this is a whole command, not an invite: give only the invite, the part between the quotes") ||
			strings.Contains(o+e, code) || strings.Contains(o+e, link) {
			t.Fatalf("host --invite-stdin <<< %q: exit %d\n%s%s", pasted, c, o, e)
		}
		var answer struct{ Error struct{ Plain string } }
		_, e, _ = lender.runIn(t, pasted+"\n", "--json", "host", "--invite-stdin", "--no-sudo")
		if json.Unmarshal([]byte(e), &answer) != nil || !strings.HasPrefix(answer.Error.Plain, "That's the whole Terminal command. Paste only the invite") {
			t.Fatalf("--json host --invite-stdin <<< %q:\n%s", pasted, e)
		}
	}
	// Text with a space that holds no invite gets the words it got before.
	if _, e, c := lender.run(t, "join", "my pool"); c != 2 || strings.Contains(e, "whole command") || !strings.Contains(e, "nor is it a pool's name") {
		t.Fatalf("join 'my pool': exit %d\n%s", c, e)
	}
	// A link of a kind this build does not read is from a newer version, not damaged.
	newer := JoinPage + "#h9." + base64.RawURLEncoding.EncodeToString([]byte(code))
	for _, args := range [][]string{{"host", newer, "--no-sudo"}, {"join", newer}} {
		o, e, c := lender.run(t, args...)
		if c != 2 || !strings.Contains(e, "from a newer version of Potluck") || !strings.Contains(e, "potluck upgrade") || strings.Contains(o+e, newer) {
			t.Fatalf("%s '<newer link>': exit %d\n%s%s", args[0], c, o, e)
		}
	}
}

// A member's link given to host is not refused: the machine joins the pool
// as a member and shares with it, as join and then host do.
func TestHostFromAMemberLink(t *testing.T) {
	tn := tailnettest.New()
	owner := startMachine(t, tn, "owner", "owner@example.com")
	lender := soloMachineOn(t, tn, "")
	owner.ok(t, "create", "friends")
	l := regexp.MustCompile(`\n  (https://potluck\.sh/join#v1\.[A-Za-z0-9_-]+)\n`).FindStringSubmatch(owner.ok(t, "invite", "judy"))
	if l == nil {
		t.Fatal("no member link")
	}
	share := []string{"--image", refPin, "--sizes", "c1m2", "--name-prefix", "lender", "--reclaim-idle-s", "0", "--no-sudo"}
	if out := lender.ok(t, append([]string{"host", l[1]}, share...)...); !strings.Contains(out, "joined pool friends") || !strings.Contains(out, "shared lender-c1m2") {
		t.Fatalf("host '<member link>':\n%s", out)
	}
}
