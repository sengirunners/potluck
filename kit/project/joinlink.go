package project

import (
	"encoding/base64"
	"net/url"
	"slices"
	"strings"

	"github.com/sengirunners/potluck/kit/api"
)

// An invite link carries a join code in its fragment: <base>#<kind>.<the
// code, base64url without padding>. The kind is what the invite is for:
// v1 joins a pool to use it (join), h1 shares this machine with one (host).
// The fragment never reaches the web server that serves the page, and
// base64url survives chat apps' link detection (a tunnel code is itself
// https://<host>#<fp>:<secret>). The program that mounts the commands
// chooses the base (its own invite page); a link is known by its shape,
// never by its host. testdata/invite-links.json pins the rule for the join
// page (site/public/join.js) and the Mac app (InviteLink.swift) too.
type LinkKind string

// The kinds of invite link. A tag this build does not know is from a newer
// version, and LinkOf says so (a daemon from before h1 says so of h1; a CLI
// from before it calls the link damaged).
const (
	LinkJoin LinkKind = "v1"
	LinkHost LinkKind = "h1"
)

// linkKinds are the kinds this build reads.
var linkKinds = []LinkKind{LinkJoin, LinkHost}

// ReadsLinkKind is that this build reads links of kind.
func ReadsLinkKind(kind LinkKind) bool { return slices.Contains(linkKinds, kind) }

// maxJoinLink bounds what is decoded: a code is under 200 characters.
const maxJoinLink = 4096

// InviteLink is the invite link of kind for code under base (a page's https
// URL, such as https://example.com/join).
func InviteLink(base string, kind LinkKind, code string) string {
	return base + "#" + string(kind) + "." + base64.RawURLEncoding.EncodeToString([]byte(code))
}

// JoinLink is the link that joins with code (InviteLink, LinkJoin).
func JoinLink(base, code string) string { return InviteLink(base, LinkJoin, code) }

// LinkOf reads s: an invite link gives its kind and code (isLink); anything
// else is s itself, trimmed, as the code. A link that is malformed, of an
// unknown kind (whose tag kind is then, for ReadsLinkKind), or wraps another
// link is refused.
func LinkOf(s string) (kind LinkKind, code string, isLink bool, err error) {
	s = strings.TrimSpace(s)
	if !looksLikeJoinLink(s) {
		return "", s, false, nil
	}
	bad := api.Errorf(api.CodeBadRequest, "this invite link is incomplete or damaged: copy the whole link again, or ask for a new one")
	if len(s) > maxJoinLink {
		return "", "", true, bad
	}
	_, frag, _ := strings.Cut(s, "#")
	tag, enc, _ := strings.Cut(frag, ".")
	kind = LinkKind(tag)
	if !ReadsLinkKind(kind) || !strings.Contains(frag, ".") {
		return kind, "", true, api.Errorf(api.CodeBadRequest, "this invite link is from a newer version: update potluck (potluck upgrade), then join again")
	}
	raw, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return "", "", true, bad
	}
	code = strings.TrimSpace(string(raw))
	if code == "" || looksLikeJoinLink(code) || strings.ContainsFunc(code, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
		return "", "", true, bad
	}
	return kind, code, true, nil
}

// JoinCodeOf is the join code in s: the code inside an invite link of
// either kind, or s itself when s is not one (LinkOf).
func JoinCodeOf(s string) (string, error) {
	_, code, _, err := LinkOf(s)
	return code, err
}

// looksLikeJoinLink: an https URL whose path ends in /join and that has a
// fragment. A tunnel code never has a path (TunnelURL refuses one).
func looksLikeJoinLink(s string) bool {
	if !strings.HasPrefix(s, "https://") || !strings.Contains(s, "#") {
		return false
	}
	u, err := url.Parse(s)
	return err == nil && u.Host != "" && strings.HasSuffix(u.Path, "/join")
}
