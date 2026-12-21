package computeapi

import (
	"encoding/json"

	"github.com/sengirunners/potluck/jobrule"
)

// Secret grants (docs/daemon.md, "Secret grants"): the policy table on a
// pool's authority that says who may put which kind of secret, up to what
// ceiling, into which boxes. The grants package implements it.

// Secret kinds. KindValue is a value the caller holds; the others are
// credentials the authority mints per box through an issuer.
const (
	SecretKindValue        = "value"
	SecretKindGitHubToken  = "github-token"
	SecretKindPotluckToken = "potluck-token"
	SecretKindGitHubJIT    = "github-jit"
	// SecretKindProviderLease is a model provider's credential (a coding
	// agent's login) leased for one box by a backend the embedding program
	// registers (issuers.ProvideLeaseBackend). A pool with no backend mints
	// none.
	SecretKindProviderLease = "provider-lease"
)

// Secret scopes: how long a secret lives in the box. SecretScopeExec is one
// command (exec or spawn: the command's own directory); SecretScopeBox is
// the box's life (a fixed directory every later command sees). The API's
// word for the second is "box"; `potluck secrets grant add --scope sandbox` is the same scope.
const (
	SecretScopeExec = "exec"
	SecretScopeBox  = "box"
)

// The built-in grants' ids. GrantDefaultID keeps renter secrets on exec and
// spawn working as before grants existed; GrantDefaultJITID keeps a
// caller's jit_config on a box acquire working the same way. One switch
// (POST /v0/secret_grants/default) turns both off or on.
const (
	GrantDefaultID    = "default"
	GrantDefaultJITID = "default-jit"
)

// SecretNameJIT is the name a jit_config goes by in grants and the ledger.
const SecretNameJIT = "JIT_CONFIG"

// GrantTo says who may use a grant. Exactly one field is set.
type GrantTo struct {
	// Identity is an identity's name; IdentityID is its ULID, resolved when
	// the grant is added (a rename keeps the grant on the same identity).
	Identity   string `json:"identity,omitempty"`
	IdentityID string `json:"identity_id,omitempty"`
	// Role is "member" or "owner": anyone holding at least that role on
	// the box's area.
	Role string `json:"role,omitempty"`
	// Job is a GitHub job the runner broker serves, matched on GitHub's own
	// answers about the run.
	Job *GrantJob `json:"job,omitempty"`
}

// GrantJob is a job subject: the run's repository, workflow file and ref
// must be these and its event one of Events (jobrule's rules: push and
// schedule by default; a dispatch event only when listed).
type GrantJob struct {
	Repo     string   `json:"repo"`
	Workflow string   `json:"workflow"`
	Ref      string   `json:"ref"`
	Events   []string `json:"events"`
}

// SecretGrant is one row of the table (GET /v0/secret_grants).
type SecretGrant struct {
	ID string `json:"id"`
	// Area is the pool area whose boxes it covers ("" = every area). Only
	// an admin of that area adds or removes it.
	Area string  `json:"area,omitempty"`
	To   GrantTo `json:"to"`
	Kind string  `json:"kind"`
	// Name is the file name in the box, [A-Z][A-Z0-9_]{0,63}, or "*" (any
	// name: kind value only).
	Name string `json:"name"`
	// Ceiling is the most one request may ask, by kind: for value
	// {"max_bytes": n}; for a minted kind, what its issuer reads.
	Ceiling   json.RawMessage `json:"ceiling,omitempty"`
	HostClass string          `json:"host_class"`
	Scopes    []string        `json:"scopes"`
	// Targets narrows it to these run targets (box bindings, as listed);
	// empty = every box of the area.
	Targets   []string `json:"targets,omitempty"`
	CreatedBy string   `json:"created_by,omitempty"`
	Created   string   `json:"created,omitempty"`
	// Builtin marks a default grant; Off says the pool's owner turned the
	// defaults off.
	Builtin bool `json:"builtin,omitempty"`
	Off     bool `json:"off,omitempty"`
	// Corrupt: the stored row does not decode. Stale: its identity left the
	// pool after it was made (coming back does not revive it). Either
	// matches nothing; an admin removes it.
	Corrupt bool `json:"corrupt,omitempty"`
	Stale   bool `json:"stale,omitempty"`
	// Existing is set on an add's answer when a job grant was there already,
	// exactly as asked: the answer is that row and nothing was added.
	Existing bool `json:"existing,omitempty"`
}

// AddSecretGrantRequest is POST /v0/secret_grants. HostClass defaults to
// trusted, Scopes to ["exec"], a value grant's ceiling to 64 KiB. A job
// grant is ensured: the same job's grant of the same area, kind and name
// answers that row (Existing) when the rest matches, and is refused as a
// conflict when it does not (docs/daemon.md, "Secret grants").
type AddSecretGrantRequest struct {
	Area      string          `json:"area,omitempty"`
	To        GrantTo         `json:"to"`
	Kind      string          `json:"kind"`
	Name      string          `json:"name"`
	Ceiling   json.RawMessage `json:"ceiling,omitempty"`
	HostClass string          `json:"host_class,omitempty"`
	Scopes    []string        `json:"scopes,omitempty"`
	Targets   []string        `json:"targets,omitempty"`
}

// SecretGrantDefaultRequest is POST /v0/secret_grants/default.
type SecretGrantDefaultRequest struct {
	On bool `json:"on"`
}

// SecretGrantList is GET /v0/secret_grants: the default first, then the
// rows in the areas the caller reads, oldest first. Over a tunnel the rows'
// names are withheld (Note says so): the tunnel's provider reads answers.
type SecretGrantList struct {
	Project string        `json:"project"`
	Grants  []SecretGrant `json:"grants"`
	Note    string        `json:"note,omitempty"`
}

// SecretNamesWithheld is the note an answer over a tunnel carries in place
// of secret names.
const SecretNamesWithheld = "secret names are shown on the pool's machine or over the tailnet, never over a tunnel"

// SecretEventWithheld are the keys of a secret.* event a reader over a
// tunnel does not receive; SecretGrantWithheld a secret_grant.* event's.
var (
	SecretEventWithheld = []string{"names", "sizes", "grants"}
	SecretGrantWithheld = []string{"name"}
)

// Ledger events. secret.* are per request: granted when a request passed
// the grant check and its secrets were handed to the transport, delivered
// when the call that carried them answered, refused when the check said no.
// For a kind an issuer mints, the issuer writes granted, delivered, renewed
// and revoked; the check writes only refusals. secret_grant.* are edits of
// the table. None ever carries a value. secret.* need operate on the box's
// area to read, secret_grant.* admin.
const (
	EventSecretGranted   = "dev.zm.secret.granted"
	EventSecretDelivered = "dev.zm.secret.delivered"
	EventSecretRefused   = "dev.zm.secret.refused"
	EventSecretRenewed   = "dev.zm.secret.renewed"
	EventSecretRevoked   = "dev.zm.secret.revoked"

	EventSecretGrantAdded   = "dev.zm.secret_grant.added"   // data SecretGrant
	EventSecretGrantRemoved = "dev.zm.secret_grant.removed" // data SecretGrant
	EventSecretGrantDefault = "dev.zm.secret_grant.default" // data SecretGrant (the default, Off set)

	// secret_ceiling.* are edits of a potluck issuer's config ceiling
	// through its job rules routes, on the rule's project, admin to read.
	EventSecretCeilingAdded   = "dev.zm.secret_ceiling.added"   // data SecretCeilingEvent
	EventSecretCeilingRemoved = "dev.zm.secret_ceiling.removed" // data SecretCeilingEvent
)

// SecretJobRule is a job-only rule of a potluck issuer's config ceiling
// (config.json secrets.issuers.<name>.ceiling): the jobs of Repo's
// Workflows files, on Events (none: push and schedule), get a token acting
// in Project (slug or ULID, as config names it) and Area ("": the whole
// project) with at most Role (guest or member).
type SecretJobRule struct {
	Project   string   `json:"project"`
	Area      string   `json:"area,omitempty"`
	Role      string   `json:"role"`
	Repo      string   `json:"repo"`
	Workflows []string `json:"workflows"`
	Events    []string `json:"events,omitempty"`
}

// SecretCeilingEvent is a secret_ceiling.* event's data: who changed which
// issuer's ceiling, and the rule added or removed.
type SecretCeilingEvent struct {
	By     string        `json:"by"`
	Issuer string        `json:"issuer"`
	Rule   SecretJobRule `json:"rule"`
}

// SecretJobRules answers GET /v0/secret_issuers/potluck/rules: the potluck
// issuer's job rules as it serves them now.
type SecretJobRules struct {
	Issuer string          `json:"issuer"`
	Rules  []SecretJobRule `json:"rules"`
}

// AddSecretJobRuleRequest is POST /v0/secret_issuers/potluck/rules; with
// DryRun it only answers what it would do.
type AddSecretJobRuleRequest struct {
	Rule   SecretJobRule `json:"rule"`
	DryRun bool          `json:"dry_run,omitempty"`
}

// RemoveSecretJobRuleRequest is DELETE /v0/secret_issuers/potluck/rules:
// Workflows are taken out of Repo's job rules (a rule left with none goes).
type RemoveSecretJobRuleRequest struct {
	Repo      string   `json:"repo"`
	Workflows []string `json:"workflows"`
}

// SecretJobRuleAnswer answers an add or a removal: State is "already",
// "would add" or "added" for an add, "removed" or "absent" for a removal;
// Rule is the rule added (an add's).
type SecretJobRuleAnswer struct {
	State string         `json:"state"`
	Rule  *SecretJobRule `json:"rule,omitempty"`
}

// SecretEvent is a secret.* event's data: names, sizes and policy, never a
// value. Grants maps each name to the grant that allowed it.
type SecretEvent struct {
	By string `json:"by"`
	// Identity is who asked, by identity id; Job the GitHub job, as GitHub
	// answered about its run.
	Identity string       `json:"identity,omitempty"`
	Job      *jobrule.Job `json:"job,omitempty"`
	Kind     string       `json:"kind"`
	Scope    string       `json:"scope"`
	Verb     string       `json:"verb,omitempty"`
	Names    []string     `json:"names"`
	// Count is how many names: what a reader over a tunnel gets in place
	// of the names, sizes and grants (withheld there).
	Count     int               `json:"count,omitempty"`
	Sizes     map[string]int    `json:"sizes,omitempty"`
	Grants    map[string]string `json:"grants,omitempty"`
	Target    string            `json:"target"`
	Box       string            `json:"box,omitempty"`
	Host      string            `json:"host,omitempty"`
	HostClass string            `json:"host_class"`
	Params    json.RawMessage   `json:"params,omitempty"`
	Reason    string            `json:"reason,omitempty"`
	// A minted credential's (an issuer writes them): the issuer, the grant
	// it was minted under, its expiry, GitHub's audit-log hashed_token
	// (base64 SHA-256), and whether it held elevated permissions.
	Issuer      string   `json:"issuer,omitempty"`
	Grant       string   `json:"grant,omitempty"`
	ExpiresAt   string   `json:"expires_at,omitempty"`
	HashedToken string   `json:"hashed_token,omitempty"`
	Elevated    []string `json:"elevated,omitempty"`
	// TokenProject and TokenArea are where a minted potluck-token acts: the
	// box's project (the event's own) and area, or for a GitHub job under a
	// rule naming another project, that project's ULID and the rule's area.
	TokenProject string `json:"token_project,omitempty"`
	TokenArea    string `json:"token_area,omitempty"`
	// Why is a refusal's cause, in words that name no secret.
	Why string `json:"why,omitempty"`
	// Failed: the call that carried the secrets returned an error (they may
	// or may not have reached the box).
	Failed bool `json:"failed,omitempty"`
}

// IssueSecretRequest is POST /v0/secret_issues: the holder of a box asks the
// pool's issuer for a credential it mints into that box (docs/daemon.md
// "Secrets issuers", "Asking as a box's holder"). Kind is github-token. The
// box's project is the request's resolved project; its area and machine are
// the run targets' record, never the caller's word.
type IssueSecretRequest struct {
	Box         string            `json:"box"`  // the box's handle
	Kind        string            `json:"kind"` // SecretKindGitHubToken or SecretKindProviderLease
	Name        string            `json:"name"` // the file name in the box, [A-Z][A-Z0-9_]{0,63}
	Repo        string            `json:"repo"` // owner/name (github-token)
	Permissions map[string]string `json:"permissions"`
	Reason      string            `json:"reason,omitempty"` // needed for an elevated permission at write
	// Provider and Model are a provider-lease's: whose credential ("claude")
	// and, optionally, the model it is for.
	Provider string `json:"provider,omitempty"`
	Model    string `json:"model,omitempty"`
}

// IssuedSecret answers IssueSecretRequest: what was issued, never the value.
type IssuedSecret struct {
	Name        string            `json:"name"`
	Repo        string            `json:"repo,omitempty"`
	Permissions map[string]string `json:"permissions,omitempty"`
	ExpiresAt   string            `json:"expires_at"`
	HashedToken string            `json:"hashed_token,omitempty"` // as GitHub's audit log names it; a provider-lease's lease id
}
