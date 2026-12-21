package project

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"strings"
	"testing"
)

// A link carries a tailnet or a tunnel code and gives it back unchanged;
// anything that is not a link passes through; a damaged link, one of another
// version, or one that wraps a link is refused.
func TestJoinLink(t *testing.T) {
	const base = "https://potluck.sh/join"
	for _, code := range []string{
		"potluck-mini.tail1234.ts.net:abcdefabcdefabcd:ABCD-EFGH",
		"https://pool.example.com#abcdefghijklmnopqrstuvwxyz:ABCDEFGHJKMNPQRSTVWXYZ234",
	} {
		l := JoinLink(base, code)
		if strings.ContainsAny(strings.TrimPrefix(l, base+"#"), "#:/'\" ") {
			t.Errorf("link %q has characters a chat app may mangle", l)
		}
		if got, err := JoinCodeOf(l); err != nil || got != code {
			t.Errorf("JoinCodeOf(%q) = %q, %v; want %q", l, got, err, code)
		}
		if got, err := JoinCodeOf("  " + l + "\n"); err != nil || got != code {
			t.Errorf("with spaces: %q %v", got, err)
		}
		if !LooksLikeJoinCode(l) {
			t.Errorf("LooksLikeJoinCode(%q) = false", l)
		}
		a, errA := ParseJoinCode(l)
		b, errB := ParseJoinCode(code)
		if errA != nil || errB != nil || a != b {
			t.Errorf("ParseJoinCode: link %+v %v, code %+v %v", a, errA, b, errB)
		}
		if got, err := JoinCodeOf(code); err != nil || got != code {
			t.Errorf("a code passes through: %q %v", got, err)
		}
	}
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	for name, l := range map[string]string{
		"bad base64":      base + "#v1.not*base64",
		"empty":           base + "#v1.",
		"another version": base + "#v2." + enc("potluck-a:b:c"),
		"no version":      base + "#" + enc("potluck-a:b:c"),
		"a link inside":   base + "#v1." + enc(JoinLink(base, "potluck-a:b:c")),
		"a newline":       base + "#v1." + enc("potluck-a:b:c\nrm -rf"),
		"a space":         base + "#v1." + enc("potluck-a:b c"),
		"too long":        base + "#v1." + strings.Repeat("A", maxJoinLink),
	} {
		if got, err := JoinCodeOf(l); err == nil {
			t.Errorf("%s: JoinCodeOf(%q) = %q, want a refusal", name, l, got)
		}
		if _, err := ParseJoinCode(l); err == nil {
			t.Errorf("%s: ParseJoinCode accepted %q", name, l)
		}
	}
	// A tunnel code is not a link: it has no /join path.
	if got, err := JoinCodeOf("https://pool.example.com#fp:secret"); err != nil || got != "https://pool.example.com#fp:secret" {
		t.Errorf("a tunnel code: %q %v", got, err)
	}
}

// Each kind of link carries a code and gives back its kind; an unknown kind
// says it is from a newer version; the rows every reader of links is tested
// against (testdata/invite-links.json) hold for LinkOf, one for each kind.
func TestInviteLinkKinds(t *testing.T) {
	const base = "https://potluck.sh/join"
	const code = "potluck-mini.tail1234.ts.net:abcdefabcdefabcd:ABCD-EFGH"
	for _, kind := range linkKinds {
		l := InviteLink(base, kind, code)
		if !strings.HasPrefix(l, base+"#"+string(kind)+".") {
			t.Errorf("InviteLink %s: %q", kind, l)
		}
		got, c, isLink, err := LinkOf(" " + l + "\n")
		if err != nil || got != kind || c != code || !isLink {
			t.Errorf("LinkOf(%s link) = %q %q %t %v", kind, got, c, isLink, err)
		}
		if c, err := JoinCodeOf(l); err != nil || c != code {
			t.Errorf("JoinCodeOf(%s link) = %q %v", kind, c, err)
		}
		if a, err := ParseJoinCode(l); err != nil || a.Machine != "mini" {
			t.Errorf("ParseJoinCode(%s link) = %+v %v", kind, a, err)
		}
	}
	if JoinLink(base, code) != InviteLink(base, LinkJoin, code) {
		t.Error("JoinLink is not the join kind's link")
	}
	if kind, c, isLink, err := LinkOf(" " + code); err != nil || kind != "" || c != code || isLink {
		t.Errorf("a code: %q %q %t %v", kind, c, isLink, err)
	}
	enc := base64.RawURLEncoding.EncodeToString([]byte(code))
	for _, l := range []string{base + "#v9." + enc, base + "#h2." + enc, base + "#" + enc} {
		if _, _, isLink, err := LinkOf(l); err == nil || !isLink || !strings.Contains(err.Error(), "from a newer version") {
			t.Errorf("LinkOf(%q): %t %v, want the newer-version refusal", l, isLink, err)
		}
	}
	if _, _, _, err := LinkOf(base + "#h1." + base64.RawURLEncoding.EncodeToString([]byte(JoinLink(base, code)))); err == nil {
		t.Error("an h1 link wrapping a link was taken")
	}

	raw, err := os.ReadFile("testdata/invite-links.json")
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Links []struct {
			Link, Kind, Code string
			Refused          bool
		}
	}
	if err := json.Unmarshal(raw, &fixture); err != nil {
		t.Fatal(err)
	}
	seen := map[LinkKind]bool{}
	for _, r := range fixture.Links {
		kind, c, _, err := LinkOf(r.Link)
		switch {
		case r.Refused && err == nil:
			t.Errorf("%s: taken as %s %q, the fixture says refused", r.Link, kind, c)
		case !r.Refused && (err != nil || string(kind) != r.Kind || c != r.Code):
			t.Errorf("%s: %q %q %v, the fixture says %s %q", r.Link, kind, c, err, r.Kind, r.Code)
		case !r.Refused:
			seen[kind] = true
		}
	}
	for _, kind := range linkKinds {
		if !seen[kind] {
			t.Errorf("testdata/invite-links.json has no %s link", kind)
		}
	}
}
