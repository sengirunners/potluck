package runtarget

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"github.com/sengirunners/potluck/ghapp"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/imagepins"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/teamlink"
	"github.com/sengirunners/potluck/runtarget/rt"
)

// FakeHost makes machine a host of project (its id) that advertises ads, as
// its heartbeat would, with relay carrying every op to it in place of the
// team link.
func (s *Service) FakeHost(project, machine string, ads []computeapi.RunTargetAdvert,
	relay func(ctx context.Context, op computeapi.RunTargetOp) (json.RawMessage, error)) {
	s.enroll(machine)
	s.adverts.set(project, machine, ads)
	s.relay = func(ctx context.Context, _, _ string, op computeapi.RunTargetOp, _ time.Duration) (json.RawMessage, error) {
		return relay(ctx, op)
	}
}

// Restarted makes this daemon project's (its id) authority as a restart
// ago left it: a team project, started ago, no host's adverts heard since.
func (s *Service) Restarted(ctx context.Context, project string, ago time.Duration) error {
	s.startedAt = time.Now().Add(-ago)
	s.adverts.mu.Lock()
	delete(s.adverts.by, project)
	s.adverts.mu.Unlock()
	return s.d.Store.SetTeam(ctx, project, true)
}

// JoinReplica records machine as a replica joined to project (its id): a
// live node-bound token, as a join leaves.
func (s *Service) JoinReplica(ctx context.Context, project, machine string) error {
	_, err := s.d.Store.Registry().ExecContext(ctx, `INSERT INTO tokens (id, hash, identity, project, role, created, node, machine)
		SELECT 'tok-'||?2, 'hash-'||?2, id, ?1, 'member', 0, 'node-'||?2, ?2 FROM identities LIMIT 1`, project, machine)
	return err
}

// AdvertStale is how long a host's last beat keeps it listed.
func AdvertStale() time.Duration { return advertStale }

// enroll makes machine an enrolled host, as well as any enrolled before.
func (s *Service) enroll(machine string) {
	prev := s.enrolled
	s.enrolled = func(ctx context.Context, p, m string) bool { return m == machine || (prev != nil && prev(ctx, p, m)) }
}

// Beat is the run_targets part of a heartbeat that machine, an enrolled host,
// sends project's authority (this one) carrying adverts, as the authority
// serves it.
func (s *Service) Beat(ctx context.Context, project api.Project, machine string, adverts []computeapi.RunTargetAdvert) error {
	s.enroll(machine)
	raw, err := json.Marshal(adverts)
	if err != nil {
		return err
	}
	ctx = core.WithSubject(ctx, &authz.Subject{Machine: machine})
	_, err = s.serveRunTargets(ctx, project, raw)
	return err
}

// RunOpHere is this machine taking a relayed op of project as a host does
// (runRunTargetOp), its answer as the authority receives it.
func (s *Service) RunOpHere(ctx context.Context, project string, op computeapi.RunTargetOp) (json.RawMessage, error) {
	mop := api.MachineOp{ID: "op-test", Kind: opRunTarget}
	setRTOp(&mop, &op)
	return relayAnswer(reportResult(report(s.runRunTargetOp(ctx, project, mop))))
}

// report is a host's report of an op's answer, as teamlink makes it: the
// payload, and of an error its code, message and hint.
func report(res json.RawMessage, err error) api.MachineOpReport {
	rep := api.MachineOpReport{Payload: res}
	if err != nil {
		rep.Error, rep.Code, rep.Hint = teamlink.ErrParts(err)
	}
	return rep
}

// AsRelayed is HostCall's answer to verb as this build's host reports it and
// this build's authority receives it.
func AsRelayed(verb string, res json.RawMessage, err error) (json.RawMessage, error) {
	return relayAnswer(reportResult(report(hostAnswer(verb, res, err))))
}

// AsRelayedToOld is the same report as an authority built before the
// no-handle mark reads it: a failure's code, message and hint, no payload.
func AsRelayedToOld(verb string, res json.RawMessage, err error) error {
	rep := report(hostAnswer(verb, res, err))
	return teamlink.OpResult{Code: rep.Code, Msg: rep.Error, Hint: rep.Hint, Fail: rep.Error != ""}.Err()
}

// AsRelayedFromOld is the error of a host built before the mark (it reports
// no payload with a failure), as this build's authority receives it.
func AsRelayedFromOld(err error) (json.RawMessage, error) {
	return relayAnswer(reportResult(report(nil, err)))
}

// JoinForTest records this machine as joined to the team project id under
// slug, as teamlink holds a join (no authority behind it).
func (s *Service) JoinForTest(id, slug string) { s.JoinStateForTest(id, slug, api.RemoteOK) }

// JoinStateForTest is JoinForTest with the join in state (api.RemoteRevoked:
// access ended for now).
func (s *Service) JoinStateForTest(id, slug, state string) {
	s.link.Add(&teamlink.Remote{R: api.Remote{Project: api.ProjectRef{ID: id, Slug: slug}, State: state}})
}

// BindKeyForTest binds project id to an authority's key in teamlink's
// table, as a join that worked does, with no join recorded (as after a
// leave: the binding outlives it).
func (s *Service) BindKeyForTest(id string) error {
	_, err := s.d.Store.Registry().Exec(`INSERT INTO team_project_keys (project, via, fingerprint, authority, bound) VALUES (?, ?, ?, ?, ?)`,
		id, api.ViaTailnet, "sha256:k", "mini", 0)
	return err
}

// LeaveForTest forgets the join of project id.
func (s *Service) LeaveForTest(id string) { s.link.Forget(id) }

// LoadJoinsForTest is teamlink's load of the joins this machine records, as
// at the daemon's start.
func (s *Service) LoadJoinsForTest(ctx context.Context) error { return s.link.Load(ctx) }

// ForgetHostMarkForTest takes registry.db's mark of the host key migration
// away, as a restore of registry.db from before the upgrade does.
func (s *Service) ForgetHostMarkForTest() error {
	_, err := s.d.Store.Registry().Exec(`DELETE FROM run_host_keys`)
	return err
}

// SetAcquireLimit shortens an acquire's time limit, so a test can see one
// cut off.
func (s *Service) SetAcquireLimit(d time.Duration) { s.acquireWithin = d }

// SetDepsPoll sets the wait between asks for a dependency layer another box
// is building.
func (s *Service) SetDepsPoll(d time.Duration) { s.depsPoll = d }

// SetDepsRecipe replaces kind's recipe for the test's life: the reference
// driver's boxes run sh on this machine, so no test runs npm.
func SetDepsRecipe(t interface{ Cleanup(func()) }, kind string, recipe func(scripts bool) string) {
	k := depsKinds[kind]
	old := k.recipe
	k.recipe = recipe
	depsKinds[kind] = k
	t.Cleanup(func() { k.recipe = old; depsKinds[kind] = k })
}

// SetHostClass makes every host's class class (trusted or public).
func (s *Service) SetHostClass(class string) {
	s.opClass = func(context.Context, string, string) string { return class }
}

// DropForgottenForTest runs teamlink's DropForgotten hooks for project id,
// as a forget of its authority key that drops host state does.
func (s *Service) DropForgottenForTest(ctx context.Context, id string) ([]string, error) {
	return s.link.DropForgotten(ctx, id)
}

// CancelsUnknownMax is how many cancels of request_ids it never received
// one actor may send in 24 hours.
const CancelsUnknownMax = cancelsUnknownMax

// CancelsActorRelayedMax is how many cancels a lending host relays in 24
// hours for one actor of a project.
const CancelsActorRelayedMax = cancelsActorRelayedMax

// AddHolderCheck registers f as the session module would: whether a holder
// is live (core.Deps.HolderLive).
func (s *Service) AddHolderCheck(f core.HolderCheck) { s.d.AddHolderCheck(f) }

// SetDatabaseRecipesForTest sets project's [[databases]] recipes, as its
// owner's project.toml would.
func (s *Service) SetDatabaseRecipesForTest(ctx context.Context, project string, recipes any) error {
	_, err := s.d.Projects.SetSection(ctx, project, "databases", func(any) (any, error) { return recipes, nil })
	return err
}

// StartingOn counts an acquire on a host binding in, as HostCall does, until
// the func it returns is called (hostimages.go).
func (s *Service) StartingOn(binding string) func() { return s.images.enter(binding) }

// HoldBinding takes binding name's lock in project as an acquire, bind or
// unbind does, without the binding having to exist; the answer releases it.
func (s *Service) HoldBinding(project, name string) func() { return s.lock(project, name) }

// StartingOnProject is StartingOn for a binding of project (its id).
func (s *Service) StartingOnProject(project, binding string) func() {
	return s.images.enter(imageKey(project, binding))
}

// SetImagePins replaces the pin table the host image refresh reads.
func (s *Service) SetImagePins(f func() []imagepins.DefaultPin) { s.images.pins = f }

// SetImagePull replaces the host image refresh's pull.
func (s *Service) SetImagePull(f func(ctx context.Context, cli, image string) error) {
	s.images.pull = f
}

// AfterListed runs f in a refresh after it last listed a binding's live
// handles, before it re-checks the gate.
func (s *Service) AfterListed(f func()) { s.images.listed = f }

// SetListMaxForTest sets the most handles a list reads, and answers how to
// put it back.
func SetListMaxForTest(n int) (restore func()) {
	old := listMax
	listMax = n
	return func() { listMax = old }
}

// StreamsPerBox is the most port streams one sandbox may have open.
const StreamsPerBox = streamsPerBox

// SetStreamsPerDaemon makes n the most port streams s's daemon has.
func (s *Service) SetStreamsPerDaemon(n int) {
	s.streams.mu.Lock()
	defer s.streams.mu.Unlock()
	s.streams.most = n
}

// SetStreamCheck makes an open port stream's holder be checked again every d.
func (s *Service) SetStreamCheck(d time.Duration) {
	s.streams.mu.Lock()
	defer s.streams.mu.Unlock()
	s.streams.check = d
}

// AskDatabases is this machine's databases part of a beat to project's
// authority (nil: none sent), and what it does with the answer.
func (s *Service) AskDatabases(ctx context.Context, project string) (json.RawMessage, func(json.RawMessage)) {
	v, apply, _ := s.databasesRequest(ctx, teamlink.Beat{Snap: api.Remote{Project: api.ProjectRef{ID: project}}})
	return v, func(ans json.RawMessage) {
		if apply != nil {
			apply(ctx, ans)
		}
	}
}

// ServeDatabases is this authority serving machine's databases part v of a
// beat for project.
func (s *Service) ServeDatabases(ctx context.Context, project api.Project, machine string, v json.RawMessage) (json.RawMessage, error) {
	return s.serveDatabases(core.WithSubject(ctx, &authz.Subject{Machine: machine}), project, v)
}

// SetRepoToken stands in for the runner broker's RepoToken (dbsource.go).
func (s *Service) SetRepoToken(f rt.RepoToken) { s.repoToken = f }

// SetFetchSeams sets the download path's client, backoff, how long a fetch
// waits for a link, and free space (hostfetch.go); a zero leaves the default.
func (s *Service) SetFetchSeams(client *http.Client, backoff []time.Duration, failNext, linkWait time.Duration, free func(string) (uint64, bool)) {
	f := s.follow()
	f.mu.Lock()
	defer f.mu.Unlock()
	f.seams = fetchSeams{client: client, backoff: backoff, failNext: failNext, linkWait: linkWait, free: free}
}

// SetLinkHostCheck stands in for the authority's check of a redirect's host.
func (s *Service) SetLinkHostCheck(f func(ctx context.Context, host string) error) {
	s.srcRes.checkHost = f
}

// GuardedClient is the download path's client, letting allow's addresses
// through and trusting tlsc's roots.
func GuardedClient(allow func(net.IP) bool, tlsc *tls.Config) *http.Client {
	return guardedClient(allow, tlsc)
}

// BlockedAddr is the fetch guard's address test (without own addresses).
func BlockedAddr(ip net.IP) bool { return blockedAddr(ip) }

// CheckPublicHost is the authority's test of a redirect's host.
func CheckPublicHost(ctx context.Context, host string) error { return checkPublicHost(ctx, host) }

// FetchesRunning is how many artifact fetches run now.
func (s *Service) FetchesRunning() int {
	f := s.follow()
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.fetches)
}

// FetchDir is where downloads in progress go, under the zm home.
const FetchDir = fetchDir

// SetDatabaseSourceForTest reads src's artifact and keeps it as image's
// source for recipe name of project, as a set with --artifact does.
func (s *Service) SetDatabaseSourceForTest(ctx context.Context, project, name, image string, src computeapi.DatabaseSource) error {
	d, err := s.readSource(ctx, project, name, &src)
	if err != nil {
		return err
	}
	return s.saveSource(ctx, project, name, image, &d)
}

// SetLog sends the daemon's log to l (tests read it).
func (s *Service) SetLog(l *slog.Logger) { s.d.Log = l }

// MintRepoTokenForTest mints (and revokes) a token for project's recipe's
// repo as a set or a resolve does, doing nothing with it.
func (s *Service) MintRepoTokenForTest(ctx context.Context, project, recipe, repo string) error {
	return s.withRepoToken(ctx, project, recipe, repo, func(*ghapp.Client, ghapp.Token) error { return nil })
}

// EnrollReading makes the enrollment check read as the registry's does: a
// context that is done fails it (a hosts list under an expired deadline
// lists no host).
func (s *Service) EnrollReading() {
	prev := s.enrolled
	s.enrolled = func(ctx context.Context, p, m string) bool { return ctx.Err() == nil && prev != nil && prev(ctx, p, m) }
}

// SetDetachedWaits sets when a detached acquire answers pending, and when one
// not recorded yet is given up.
func (s *Service) SetDetachedWaits(ack, most time.Duration) {
	s.detachedWaits = [2]time.Duration{ack, most}
}

// DetachedCaller is one more caller of a queued detached acquire, moved by
// hand: what awaitDetached does as its request ends, a step at a time.
type DetachedCaller struct {
	j *detachedJob
	t *detachedTurn
}

// JoinDetached joins the detached acquire of request_id now served; false
// when there is none, or it is given up or past its queue.
func (s *Service) JoinDetached(requestID string) (*DetachedCaller, bool) {
	s.detached.mu.Lock()
	defer s.detached.mu.Unlock()
	for k, j := range s.detached.m {
		if !strings.HasSuffix(k, "-"+requestID) || j.finished() {
			continue
		}
		if _, live := j.live(); !live {
			continue
		}
		if t, err := j.offer(j.ask, "joined"); t != nil && err == nil {
			return &DetachedCaller{j, t}, true
		}
	}
	return nil, false
}

// GiveUp is the caller's first step: whether the turn is given up with it.
func (c *DetachedCaller) GiveUp() bool { return c.j.giveUp(c.t, true) }

// Left is its second.
func (c *DetachedCaller) Left() { c.j.left(c.t) }

// Callers is how many the turn has now.
func (c *DetachedCaller) Callers() int { c.j.mu.Lock(); defer c.j.mu.Unlock(); return c.t.waiters }
