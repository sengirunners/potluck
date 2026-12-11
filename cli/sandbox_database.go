package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/database"
	"github.com/spf13/cobra"
)

// sandboxDatabaseCmd lists, sets and removes the project's database recipes
// (the names sandbox create --database takes), live on the pool's daemon.
func (a *app) sandboxDatabaseCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "database", Short: "List the project's database recipes, the names --database takes",
		Long: `Lists the project's database recipes: each name sandbox create --database
takes and the snapshot image it boots. --json adds each recipe's manifest.
An owner or admin of the whole project sets or removes one with
database set and database rm; the very next sandbox create uses it, with no
daemon restart.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.inPool(cmd.Context())
			if err != nil {
				return err
			}
			l, err := computeclient.Databases(cmd.Context(), c)
			if err != nil {
				return err
			}
			return a.printDatabases(l)
		}}
	cmd.AddCommand(a.sandboxDatabaseSetCmd(), a.sandboxDatabaseRmCmd())
	return cmd
}

func (a *app) printDatabases(l computeapi.DatabaseRecipes) error {
	if a.asJSON() {
		return a.printJSON(l)
	}
	if len(l.Databases) == 0 {
		a.say("%s has no database recipes", l.Project)
	}
	for _, d := range l.Databases {
		switch src := d.Source; {
		case src == nil:
			a.say("%s %s", d.Name, d.Image)
		case src.State != "":
			a.say("%s %s (artifact %s:%d:%s: %s)", d.Name, d.Image, src.Repo, src.RunID, src.Artifact, src.State)
		default:
			a.say("%s %s (artifact %s:%d:%s)", d.Name, d.Image, src.Repo, src.RunID, src.Artifact)
		}
	}
	return nil
}

func (a *app) sandboxDatabaseSetCmd() *cobra.Command {
	var req computeapi.SetDatabaseRecipeRequest
	var manifestFile, artifact string
	cmd := &cobra.Command{Use: "set <name> --image <name@sha256:digest> --manifest-file <path|-> [--artifact <owner/repo>:<run id>:<artifact>]",
		Short: "Create or replace a database recipe (a project owner or admin); the next sandbox create uses it",
		Long: `Creates or replaces the project's database recipe <name>: the snapshot image,
pinned by digest, and that image's manifest, read byte for byte from
--manifest-file (- reads stdin). The pool's daemon checks the recipe as it
checks one in project.toml, writes project.toml, and the next sandbox create
--database <name> boots it; no daemon restart. Setting the recipe it already
has changes nothing. With --if-image the recipe must have that image now,
else nothing is written: a writer that read the old pin never overwrites a
newer one. An owner or admin of the whole project only.

--artifact names where lenders with no registry login fetch the image: a
GitHub Actions artifact (a zip holding image.tar) of one run of a
repository connected to the pool's runner broker (runners repos) and named
by the manifest's project. The pool's daemon reads the artifact's size and
sha256 from GitHub before it writes anything, and hands each lender a
short-lived download link of its own; no URL or token is ever set here.
Without --artifact, lenders do not follow the recipe. Setting the image it
already has with a new --artifact keeps the recipe and moves its source
(the old artifact expired).`,
		Example: "  " + a.cmd("sandbox database set app-db --image ghcr.io/acme/app-db@sha256:<64 hex> --manifest-file manifest.json"),
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 1 {
				return exitWith{2, errors.New("database set takes one recipe name")}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			m, err := readManifest(manifestFile, a.host.Stdin)
			if err != nil {
				return exitWith{2, err}
			}
			req.Manifest = m
			if artifact != "" {
				src, err := parseArtifact(artifact)
				if err != nil {
					return exitWith{2, err}
				}
				req.Source = src
			}
			c, err := a.inPool(cmd.Context())
			if err != nil {
				return err
			}
			v, err := computeclient.SetDatabase(cmd.Context(), c, args[0], req)
			if err != nil {
				return err
			}
			if a.asJSON() {
				return a.printJSON(v)
			}
			if !v.Changed {
				a.say("%s already boots %s; nothing changed", v.Recipe.Name, v.Recipe.Image)
				return nil
			}
			a.say("%s now boots %s", v.Recipe.Name, v.Recipe.Image)
			return nil
		}}
	cmd.Flags().StringVar(&req.Image, "image", "", "the snapshot image, pinned: <name>@sha256:<64 hex>")
	cmd.Flags().StringVar(&manifestFile, "manifest-file", "", "the image's manifest JSON, byte for byte; - reads stdin")
	cmd.Flags().StringVar(&req.IfImage, "if-image", "", "set only if the recipe's image is this one now")
	cmd.Flags().StringVar(&artifact, "artifact", "", "where lenders fetch the image: <owner/repo>:<run id>:<artifact name>, a GitHub Actions artifact holding image.tar")
	_ = cmd.MarkFlagRequired("image")
	_ = cmd.MarkFlagRequired("manifest-file")
	return cmd
}

func (a *app) sandboxDatabaseRmCmd() *cobra.Command {
	return &cobra.Command{Use: "rm <name>", Short: "Remove a database recipe (a project owner or admin)",
		Args: func(_ *cobra.Command, args []string) error {
			if len(args) != 1 {
				return exitWith{2, errors.New("database rm takes one recipe name")}
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.inPool(cmd.Context())
			if err != nil {
				return err
			}
			l, err := computeclient.RemoveDatabase(cmd.Context(), c, args[0])
			if err != nil {
				return err
			}
			if !a.asJSON() {
				a.say("removed %s", args[0])
			}
			return a.printDatabases(l)
		}}
}

// parseArtifact reads --artifact: <owner/repo>:<run id>:<artifact name>.
func parseArtifact(v string) (*computeapi.DatabaseSource, error) {
	repo, rest, ok1 := strings.Cut(v, ":")
	run, name, ok2 := strings.Cut(rest, ":")
	id, err := strconv.ParseInt(run, 10, 64)
	if !ok1 || !ok2 || err != nil || id <= 0 || repo == "" || name == "" {
		return nil, errors.New("--artifact: want <owner/repo>:<run id>:<artifact name>")
	}
	return &computeapi.DatabaseSource{Kind: computeapi.DatabaseSourceGitHubArtifact, Repo: repo, RunID: id, Artifact: name}, nil
}

// readManifest reads a recipe's manifest from path (- is stdin) as it is:
// the image packages these exact bytes.
func readManifest(path string, stdin io.Reader) (string, error) {
	r := stdin
	if path != "-" {
		f, err := os.Open(path)
		if err != nil {
			return "", fmt.Errorf("--manifest-file: %v", err)
		}
		defer f.Close()
		r = f
	}
	b, err := io.ReadAll(io.LimitReader(r, database.ManifestMax+1))
	switch {
	case err != nil:
		return "", fmt.Errorf("--manifest-file: %v", err)
	case len(b) > database.ManifestMax:
		return "", fmt.Errorf("--manifest-file: over %d KiB", database.ManifestMax>>10)
	}
	return string(b), nil
}
