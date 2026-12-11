package computeapi

// DatabaseRecipe is one of a project's database recipes ([[databases]] in
// project.toml): the name a sandbox create asks for with --database, the
// snapshot image pinned by digest, and that image's manifest (JSON text).
// None of it is secret.
type DatabaseRecipe struct {
	Name     string `json:"name"`
	Image    string `json:"image"`
	Manifest string `json:"manifest"`
	// Source is where a lender with no registry login fetches Image from,
	// as the pool's authority keeps it (never in project.toml); nil: from
	// the registry, as before.
	Source *DatabaseSource `json:"source,omitempty"`
}

// DatabaseSourceGitHubArtifact is a GitHub Actions artifact's zip holding
// the image as image.tar.
const DatabaseSourceGitHubArtifact = "github-artifact"

// DatabaseSource is a typed place a recipe's image is fetched from: only
// DatabaseSourceGitHubArtifact, an artifact of one run of a repository
// connected to the pool's runner broker. It never carries a URL: the pool's
// authority reads the artifact with its App and hands each lender a
// short-lived link of its own. Size, ExpiresAt and State are the
// authority's, in answers only.
type DatabaseSource struct {
	Kind     string `json:"kind"`
	Repo     string `json:"repo"`     // owner/name
	RunID    int64  `json:"run_id"`   // the workflow run that uploaded it
	Artifact string `json:"artifact"` // the artifact's name in that run
	// Size is the artifact zip's size in bytes, as GitHub answered at set.
	Size int64 `json:"size,omitempty"`
	// ExpiresAt is when GitHub drops the artifact (RFC 3339).
	ExpiresAt string `json:"expires_at,omitempty"`
	// State says why lenders cannot fetch it now ("source expired, waits for
	// the next publish"); "" when they can.
	State string `json:"state,omitempty"`
}

// DatabaseRecipes is GET /v0/databases: the project's recipes, in
// project.toml order.
type DatabaseRecipes struct {
	Project   string           `json:"project"`
	Databases []DatabaseRecipe `json:"databases"`
}

// SetDatabaseRecipeRequest is PUT /v0/databases/{name}: create or replace
// that recipe. IfImage, when set, is the image the current recipe must have
// (a recipe that differs, or none, is a conflict).
type SetDatabaseRecipeRequest struct {
	Image    string `json:"image"`
	Manifest string `json:"manifest"`
	IfImage  string `json:"if_image,omitempty"`
	// Source, when set, is where lenders fetch Image from (Kind, Repo, RunID
	// and Artifact only); the authority reads and checks the artifact before
	// it writes anything.
	Source *DatabaseSource `json:"source,omitempty"`
}

// DatabaseRecipeSet answers PUT /v0/databases/{name}. Changed is false when
// the recipe was already the one asked for: nothing was written.
type DatabaseRecipeSet struct {
	Project string         `json:"project"`
	Recipe  DatabaseRecipe `json:"recipe"`
	Changed bool           `json:"changed"`
}
