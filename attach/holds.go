package attach

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"

	"github.com/sengirunners/potluck/hostsetup"
	"github.com/sengirunners/potluck/kit/store"
	"github.com/sengirunners/potluck/kit/teamlink"
	"github.com/sengirunners/potluck/runtarget"
)

// Holds is whether home holds something of its own that a daemon on it
// serves: a bindings file (runtarget.HostFile), a pool it runs (an entry in
// projects/), a pool it joined (an entry in remotes/, where a join keeps its
// token) or a host run begun there (hostsetup.FileName). Choose's rule 3
// keeps potluck's own home only when it holds something: a home a daemon
// start made and nothing used since serves nothing, so it must not hide
// the machine's running daemon of another program.
//
// It only stats and lists: it opens no file, takes no lock and creates
// nothing, so every command can ask. What it cannot read counts as held, so
// a doubt keeps today's choice. The daemon's own files (config.json, which
// its first start writes the machine name into, registry.db, served.json,
// program, logs, locks) and the menu bar item's note say nothing of use.
// This is not the question of whether a home may be deleted
// (cli/uninstall_home.go).
func Holds(home string) bool {
	for _, f := range []string{runtarget.HostFile, hostsetup.FileName} {
		if _, err := os.Lstat(filepath.Join(home, f)); !errors.Is(err, fs.ErrNotExist) {
			return true
		}
	}
	for _, d := range []string{store.DirProjects, teamlink.DirRemotes} {
		ents, err := os.ReadDir(filepath.Join(home, d))
		if len(ents) > 0 || (err != nil && !errors.Is(err, fs.ErrNotExist)) {
			return true
		}
	}
	return false
}
