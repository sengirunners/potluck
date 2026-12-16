package vmhost

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	kitconfig "github.com/sengirunners/potluck/kit/config"
)

// A box's HOME, for the volumes mounted under it (CloneKept, CloneVolumes,
// OwnMounts), is the HOME its guest gets: the image's HOME variable, else
// the home its user's line in the image's /etc/passwd names, which is what
// the runtime sets HOME to when the image sets none. Nothing in the image
// runs to find it: the file is copied out of a container that is created and
// removed, never started.

// imageHome is the box's HOME: the image's HOME variable; else /root for
// root; else its user's passwd home (passwdHome), or /home/<user> when the
// image's /etc/passwd cannot be read or has no line for the user.
func (o ociCLI) imageHome(image string) (string, error) {
	u, env, err := o.imageConfig(image)
	if err != nil {
		return "", err
	}
	user, _, _ := strings.Cut(u, ":")
	home, _ := imageEnv(env, "HOME")
	switch {
	case home != "":
	case user == "" || user == "root" || user == "0":
		home = "/root"
	case strings.Trim(user, "0123456789") == "":
		return "", fmt.Errorf("image %s runs as uid %s with no HOME: %s cannot tell where to keep its home", image, user, kitconfig.Program)
	default:
		home = o.passwdHome(image, user)
	}
	if !plainHome(home) {
		return "", fmt.Errorf("image %s's HOME %q is not a plain absolute path", image, home)
	}
	return home, nil
}

// plainHome says whether home can be a mount target: absolute, clean, not /,
// and free of the characters --mount splits on.
func plainHome(home string) bool {
	return path.IsAbs(home) && path.Clean(home) == home && home != "/" && !strings.ContainsAny(home, ",=\"\n")
}

// passwdHome is user's home in image's /etc/passwd, cached under the state
// directory by image id (an image's files never change under its id), so a
// box's start reads it once. A home that is not a plain absolute path, or a
// file that cannot be read or has no line for user, gives /home/<user>;
// only a read that worked is cached.
func (o ociCLI) passwdHome(image, user string) string {
	fallback := "/home/" + user
	cache := o.homeCacheFile(image, user)
	if b, err := os.ReadFile(cache); cache != "" && err == nil {
		if h := strings.TrimSuffix(string(b), "\n"); plainHome(h) {
			return h
		}
	}
	passwd, err := o.imagePasswd(image)
	if err != nil {
		fmt.Fprintf(os.Stderr, "potluck-driver-tart: image %s: reading /etc/passwd for its user's home (%s assumed): %v\n", image, fallback, err)
		return fallback
	}
	home := passwdEntryHome(passwd, user)
	if !plainHome(home) {
		home = fallback
	}
	if cache != "" {
		if err := writeHomeCache(o.stateDir, cache, home); err != nil {
			fmt.Fprintln(os.Stderr, "potluck-driver-tart: caching an image's home:", err)
		}
	}
	return home
}

// passwdEntryHome is the home field of user's line in an /etc/passwd ("" if none).
func passwdEntryHome(passwd []byte, user string) string {
	for _, l := range strings.Split(string(passwd), "\n") {
		f := strings.Split(strings.TrimSuffix(l, "\r"), ":")
		if len(f) >= 6 && f[0] == user {
			return f[5]
		}
	}
	return ""
}

// homeCacheFile is where passwdHome keeps user's home in image, by the
// image's id; "" when there is no state directory or the id is not sha256.
func (o ociCLI) homeCacheFile(image, user string) string {
	if o.stateDir == "" || strings.ContainsAny(user, "/\x00") || user == "." || user == ".." {
		return ""
	}
	out, err := o.run("image", "inspect", "--format", "{{.Id}}", image)
	if err != nil {
		return ""
	}
	id, ok := strings.CutPrefix(strings.TrimSpace(out), "sha256:")
	if b, err := hex.DecodeString(id); !ok || err != nil || len(b) != 32 {
		return ""
	}
	return filepath.Join(o.stateDir, "oci-home", id, user)
}

func writeHomeCache(stateDir, file, home string) error {
	if err := mkdirUnder(stateDir, filepath.Dir(file), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(file), ".home-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(home + "\n"); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), file)
}

// ociHomePrefix begins the name of the container imagePasswd copies from.
const ociHomePrefix = "potluck-home-"

// ociHomeFor bounds each engine call of imagePasswd.
var ociHomeFor = 30 * time.Second

// ociPasswdMax is the largest /etc/passwd imagePasswd reads.
const ociPasswdMax = 1 << 20

// imagePasswd copies /etc/passwd out of a container of image that is created
// (no network, nothing started) and removed with the anonymous volumes create
// made for the image's VOLUME lines. A container whose id the engine never
// wrote is never removed by name, as helper does.
func (o ociCLI) imagePasswd(image string) ([]byte, error) {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return nil, err
	}
	dir, err := os.MkdirTemp("", ociHomePrefix)
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(dir)
	cidFile := filepath.Join(dir, "cid")
	_, createErr := o.boundedCommand(ociHomeFor, "create", "--name", ociHomePrefix+hex.EncodeToString(b), "--cidfile", cidFile,
		"--network", "none", "--entrypoint", "sh", image)
	cid, _ := os.ReadFile(cidFile)
	container := strings.TrimSpace(string(cid))
	if d, err := hex.DecodeString(container); err != nil || len(d) != 32 {
		return nil, fmt.Errorf("creating a container to read it: no container id (%v)", createErr)
	}
	defer func() {
		if _, err := o.boundedCommand(ociHomeFor, "rm", "-f", "-v", container); err != nil && !strings.Contains(strings.ToLower(err.Error()), "no such container") {
			fmt.Fprintf(os.Stderr, "potluck-driver-tart: removing %s's container %s: %v\n", image, container, err)
		}
	}()
	if createErr != nil {
		return nil, createErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), ociHomeFor)
	defer cancel()
	cmd := exec.CommandContext(ctx, o.bin, "cp", container+":/etc/passwd", "-")
	cmd.Env = dockerEngineEnv(o.engineHost)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = time.Second
	out, stderr := &hostCommandOutput{}, &hostCommandOutput{}
	cmd.Stdout, cmd.Stderr = out, stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("%s cp: %w: %s", o.bin, err, strings.TrimSpace(string(stderr.Bytes())))
	}
	if out.overflow {
		return nil, errors.New("its copy is larger than 4MiB")
	}
	return passwdFromTar(out.Bytes())
}

// passwdFromTar is the regular file passwd that cp's archive holds.
func passwdFromTar(b []byte) ([]byte, error) {
	tr := tar.NewReader(bytes.NewReader(b))
	h, err := tr.Next()
	if err != nil {
		return nil, fmt.Errorf("reading cp's archive: %w", err)
	}
	if h.Typeflag != tar.TypeReg || path.Base(h.Name) != "passwd" || h.Size > ociPasswdMax {
		return nil, fmt.Errorf("/etc/passwd is not a regular file of at most %d bytes (%s, type %q, %d bytes)", ociPasswdMax, h.Name, h.Typeflag, h.Size)
	}
	return io.ReadAll(io.LimitReader(tr, ociPasswdMax))
}
