package admitd

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/sengirunners/potluck/admissionapi"
)

// files is the config file and the token files it names, read together.
type files struct {
	config Config
	sha256 string // of the config file's bytes
	tokens tokens
	err    error  // every reason they cannot be used
	key    string // differs whenever anything above does
}

func readFiles(configFile string) (f files) {
	b, err := os.ReadFile(configFile)
	if err != nil {
		f.err = err
		f.key = "unread: " + err.Error()
		return f
	}
	sum := sha256.Sum256(b)
	f.sha256 = hex.EncodeToString(sum[:])
	if f.config, f.err = ParseConfig(string(b)); f.err == nil {
		f.tokens, f.err = readTokens(f.config)
	}
	f.key = fmt.Sprintf("%s %x %v", f.sha256, f.tokens, f.err)
	return f
}

// tokens is who each bearer token is, by the tokens' hashes: comparing those
// takes the same time however much of a guess is right, or how long it is.
type tokens []token

type token struct {
	sum    [sha256.Size]byte
	tenant string // "" for the lease calls
}

func readTokens(c Config) (ts tokens, err error) {
	var errs []error
	paths := map[[sha256.Size]byte]string{}
	add := func(key, path, tenant string) {
		s, err := admissionapi.ReadToken(path)
		switch {
		case err != nil:
			errs = append(errs, fmt.Errorf("%s: %w", key, err))
			return
		case s == "" || strings.ContainsFunc(s, func(r rune) bool { return r <= ' ' || r > '~' }):
			errs = append(errs, fmt.Errorf("%s: %s must hold one token of printable ASCII without spaces", key, path))
			return
		}
		t := token{sum: sha256.Sum256([]byte(s)), tenant: tenant}
		if other, ok := paths[t.sum]; ok {
			errs = append(errs, fmt.Errorf("%s: %s holds the same token as %s; each needs its own", key, path, other))
		}
		paths[t.sum] = path
		ts = append(ts, t)
	}
	if c.Listen.TokenFile != "" {
		add("[listen]: token_file", c.Listen.TokenFile, "")
	}
	for _, t := range c.Tenants {
		add(fmt.Sprintf("tenant %q: token_file", t.Name), t.TokenFile, t.Name)
	}
	return ts, errors.Join(errs...)
}

// who is whose token an Authorization header carries, false for nobody's.
func (ts tokens) who(authorization string) (t token, ok bool) {
	scheme, given, _ := strings.Cut(authorization, " ")
	if !strings.EqualFold(scheme, "Bearer") {
		return token{}, false
	}
	sum := sha256.Sum256([]byte(given))
	for _, x := range ts {
		if subtle.ConstantTimeCompare(x.sum[:], sum[:]) == 1 {
			t, ok = x, true
		}
	}
	return t, ok
}
