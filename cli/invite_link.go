package cli

// What invite prints for a friend's machine: the invite link of the
// invite's kind (project.InviteLink) under the host program's page for it,
// and a host invite's words around it.

import (
	"fmt"
	"strings"

	"github.com/sengirunners/potluck/kit/project"
)

// inviteLink is the link for code: a member's under Host.JoinLink, a host
// invite's under Host.HostLink; "" when that page is unset, or for a host
// invite with --image, which a link cannot carry (the page would share the
// default image without a word).
func (a *app) inviteLink(host bool, code string, images []string) string {
	switch {
	case !host && a.host.JoinLink != "":
		return project.JoinLink(a.host.JoinLink, code)
	case host && a.host.HostLink != "" && len(images) == 0:
		return project.InviteLink(a.host.HostLink, project.LinkHost, code)
	}
	return ""
}

// hostInviteWords is what invite --host prints for name: the link first,
// when there is one, then the host line and the ways around it.
func (a *app) hostInviteWords(name, until, code, link string, images []string, class string) string {
	img := ""
	for _, im := range images {
		img += " --image " + shellQuote(im)
	}
	run := "host " + singleQuoted(code) + img
	var b strings.Builder
	if link != "" {
		fmt.Fprintf(&b, "host %s (one use, until %s). Send them this link; its page shows them how to share their machine (on a Mac, with the Potluck app):\n  %s\n"+
			"Or on the machine they share, as one line (all of it, quotes included):\n  %s\n", name, until, link, friendCmd(run))
	} else {
		fmt.Fprintf(&b, "host %s (one use, until %s), on the machine they share, as one line (all of it, quotes included):\n  %s\n", name, until, friendCmd(run))
		if a.host.HostLink != "" {
			b.WriteString("  (no link to send: a link cannot carry --image, so send this line)\n")
		}
	}
	fmt.Fprintf(&b, "  (or %s, then %s)\n%s  their machine will be %s\n%s", friendCmd("join "+singleQuoted(code)), friendCmd("host"+img),
		a.friendNote(code, run, "host"+img), classMeans[class], tailnetStep(name, code))
	return b.String()
}
