package admissionapi

import (
	"fmt"
	"io"
	"os"
	"strings"
)

// ReadToken reads the bearer token both sides keep in a file only its owner
// can read (0600), the mode checked on the handle read. White space around
// the token is not part of it; an empty file is an empty token.
func ReadToken(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return "", err
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return "", fmt.Errorf("%s must be 0600", path)
	}
	b, err := io.ReadAll(io.LimitReader(f, 8<<10))
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(b)), nil
}
