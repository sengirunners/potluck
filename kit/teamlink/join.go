package teamlink

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"github.com/sengirunners/potluck/kit/config"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/project"
)

// handleJoin is POST /v0/team/join (zm join): the code's transport readies
// this machine, the code is redeemed at the pinned home, then the token
// file, the access check, the member's checkouts, and what the member sees.
// Which transport a code belongs to, and everything about reaching its
// home, is the transport driver's (core.TeamTransport, SPEC 17.11).
func (s *Service) handleJoin(r *http.Request) (any, error) {
	ctx := r.Context()
	var req api.JoinRequest
	if err := api.DecodeJSON(r, &req); err != nil {
		return nil, err
	}
	if req.Login != "" {
		return s.continueGitHub(ctx, req) // a GitHub login this daemon started: by name, or after an invite
	}
	if req.Code == "" && req.Project != "" && project.LooksLikeJoinCode(req.Project) {
		req.Code, req.Project = req.Project, "" // a malformed code is refused as a code, never a GitHub join
	}
	if req.Code == "" && (req.Project != "" || req.Login != "") {
		return s.joinGitHub(ctx, req) // join_github.go: no code (SPEC 22)
	}
	// An invite link carries its code (project.JoinLink): every transport sees the code itself.
	code, err := project.JoinCodeOf(req.Code)
	if err != nil {
		return nil, err
	}
	req.Code = code
	t, target, err := s.parseCode(req.Code)
	if err != nil {
		return nil, err
	}
	key := inviteGitHubKey(code)
	if req.GitHub {
		// zm join <code> --github again while its sign-in waits (the code
		// is spent at the home by then): that sign-in, not a second one.
		if j := s.pendingGitHub(key); j != nil {
			j.keepCheckouts(req)
			wait := time.Duration(0)
			if j.isFinishing() {
				wait = 2 * time.Minute
			}
			return s.watchOn(ctx, j, wait, true)
		}
	}
	machine, early, err := s.joinPrep(ctx, req, t, target)
	if err != nil || early != nil {
		return early, err
	}
	extra, err := t.Extra(req)
	if err != nil {
		return nil, err
	}
	// 3. Redeem at the pinned home.
	rr, err := t.RedeemRequest(target, machine)
	if err != nil {
		return nil, err
	}
	hc := s.client(target, extra)
	var red api.RedeemResponse
	if err := s.call(ctx, target.Via, hc, http.MethodPost, target.URL+"/v0/invites/redeem", "", rr, &red); err != nil {
		return nil, err
	}
	if req.GitHub {
		return s.inviteGitHub(ctx, req, key, red, hc, target, extra) // join_github.go
	}
	return s.finishJoin(ctx, req, red, hc, target.URL, target.Fingerprint, "", target.Via, extra)
}

// parseCode finds the transport whose join code code is.
func (s *Service) parseCode(code string) (core.TeamTransport, core.JoinTarget, error) {
	for _, t := range s.d.Transports() {
		target, ok, err := t.ParseCode(code)
		if !ok {
			continue
		}
		if err != nil {
			return nil, core.JoinTarget{}, err
		}
		target.Via = t.Via()
		return t, target, nil
	}
	if _, err := project.ParseJoinCode(code); err != nil {
		return nil, core.JoinTarget{}, err // the formats it knows, in its words
	}
	return nil, core.JoinTarget{}, api.Errorf(api.CodeBadRequest, "no transport on this daemon reads this join code")
}

// joinMachine is the machine name a join records: the daemon's own.
func (s *Service) joinMachine(req api.JoinRequest) (string, error) {
	cfg := s.d.Config
	machine := strings.TrimSpace(req.Machine)
	if machine == "" {
		machine = cfg.Machine
	}
	if machine != cfg.Machine {
		// Session addresses on this daemon are <machine>/<session8>; the
		// authority accepts only those of the name it recorded.
		return "", api.Errorf(api.CodeBadRequest, "this daemon is machine %s, not %s", cfg.Machine, machine).
			WithHint(fmt.Sprintf("set \"machine\": %q in %s (or ZM_MACHINE=%s), restart the daemon, then %s again", machine, filepath.Join(cfg.Home, "config.json"), machine, config.Command("join")))
	}
	return machine, nil
}

// joinPrep is a join's steps 1 and 2: the machine name, then the
// transport readies this machine (the tailnet: its node up, under its own
// name). A browser login still needed is an early answer.
func (s *Service) joinPrep(ctx context.Context, req api.JoinRequest, t core.TeamTransport, target core.JoinTarget) (string, *api.JoinResponse, error) {
	machine, err := s.joinMachine(req)
	if err != nil {
		return "", nil, err
	}
	if t == nil {
		return "", nil, api.Errorf(api.CodeUnavailable, "this daemon has no %s transport", target.Via)
	}
	login, note, err := t.Prepare(ctx, req, machine, target)
	if err != nil {
		return "", nil, err
	}
	if login != "" {
		return "", &api.JoinResponse{AuthURL: login, Notes: []string{note}}, nil
	}
	return machine, nil, nil
}

// client reaches target's home through its transport (pinned; signed and
// verified where the transport does that).
func (s *Service) client(target core.JoinTarget, extra http.Header) *http.Client {
	t := s.d.Transport(target.Via)
	if t == nil {
		return &http.Client{Transport: errTransport{fmt.Errorf("this daemon has no %q transport", target.Via)}}
	}
	return t.Client(target, core.ClientOptions{DialTimeout: DialTimeout, Extra: extra, Peer: s.ownerSeen})
}

// finishJoin is a join's steps 4 to 7, once the authority admitted this
// node (red): the token file, the first call, the checkouts, the copy.
// owner is the authority node's tailnet owner for a GitHub join ("" for a
// code): no code is left to retry with, so every refusal from here gives
// the new token back (POST /v0/team/leave).
//
// via is the transport (core.TeamTransport.Via); extra are headers every
// call to the home carries (core.TeamTransport.Extra), stored next to the
// token.
func (s *Service) finishJoin(ctx context.Context, req api.JoinRequest, red api.RedeemResponse, hc *http.Client, base, fingerprint, owner, via string, extra http.Header) (any, error) {
	viaGitHub := owner != "" || (req.Code == "" && req.Project != "")
	// One join or leave of an id at a time, a join from its checks to its
	// save: the token and headers files are the id's, so a second join that
	// wrote them and was then refused would remove the files of the one that
	// was saved. The second sees the first's record and binding, and is
	// refused before it writes anything, or (a later sign-in of the same
	// member) gives the first's record its token.
	unlock, err := s.lockJoin(ctx, red.Cap.Project)
	if err != nil {
		// A code's token is given back only once used: until then a second
		// redeem of the code by this machine answers the same token, which
		// may be the join this one waited for.
		if viaGitHub {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			_ = s.call(cctx, via, hc, http.MethodPost, base+"/v0/team/leave", red.Token, struct{}{}, nil)
			cancel()
		}
		return nil, err
	}
	defer unlock()
	// The id is held for joinLimit at most: a join whose home stops
	// answering does not keep the next one waiting longer.
	outer := ctx // Hooks.Joined's, once the id is unlocked
	ctx, cancel := context.WithTimeout(ctx, joinLimit)
	defer cancel()
	old := s.ByName(red.Cap.Project)
	if old != nil && viaGitHub && old.sameMember(red, via, fingerprint) {
		res, taken, err := s.takeAdmission(ctx, old, req, red, hc, base)
		if taken || err != nil {
			return res, err
		}
	}
	if old != nil && old.Snapshot().State == api.RemoteOK {
		// The new token is not needed: it revokes itself, unless it is the
		// token the join here holds (the same code redeemed twice).
		if !old.holds(red.Token) {
			_ = s.call(ctx, via, hc, http.MethodPost, base+"/v0/team/leave", red.Token, struct{}{}, nil)
		}
		return nil, api.Errorf(api.CodeConflict, "this machine already joined %s", red.Cap.Slug).WithHint(config.Command("leave", red.Cap.Slug) + " first").
			WithData(api.ProjectRef{ID: red.Cap.Project, Slug: red.Cap.Slug})
	}
	// Refusals that leave the code usable come before the token file: a
	// file written for a join that is refused would be an orphan zm leave
	// cannot see.
	if p, ok := s.d.Projects.Lookup(red.Cap.Slug); ok {
		if viaGitHub {
			_ = s.call(ctx, via, hc, http.MethodPost, base+"/v0/team/leave", red.Token, struct{}{}, nil)
			return nil, api.Errorf(api.CodeConflict, "this machine already has a project named %s (%s)", red.Cap.Slug, p.ID).
				WithHint("rename it (" + config.Command("project set", red.Cap.Slug, "--slug <other>") + "), then " + config.Command("join", red.Cap.Slug) + " again")
		}
		return nil, api.Errorf(api.CodeConflict, "this machine already has a project named %s (%s)", red.Cap.Slug, p.ID).
			WithHint("rename it (" + config.Command("project set", red.Cap.Slug, "--slug <other>") + "), then run the same " + config.Command("join") + " again: the code still works until its first use")
	}
	// The id is the authority's to choose: one this machine knows belongs
	// to the authority it first came from (project_keys.go). A refused
	// join's token goes back; the code is spent at that authority anyway.
	if err := s.checkProjectKey(ctx, red.Cap, via, fingerprint, red.Authority); err != nil {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		_ = s.call(cctx, via, hc, http.MethodPost, base+"/v0/team/leave", red.Token, struct{}{}, nil)
		cancel()
		return nil, err
	}
	// 4. The token file, atomically, before anything reports success. Any
	// failure from here until the remote is saved removes it (and, once
	// the token has been used, revokes it: the code is spent either way).
	tokenFile := s.TokenPath(red.Cap.Project)
	if old != nil {
		// Both objects share a copy path. The old object's queued teardown
		// and observer saves must be retired before the new token/copy exists.
		if err := s.RetireRoleRemote(old); err != nil {
			// Redemption already minted a token, but no local file owns it
			// yet. Give it back if the new copy cannot safely replace the old.
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			_ = s.call(cctx, via, hc, http.MethodPost, base+"/v0/team/leave", red.Token, struct{}{}, nil)
			cancel()
			return nil, api.Errorf(api.CodeUnavailable, "retire previous replica: %v", err)
		}
	}
	if old != nil && old.HasToken() {
		// A revoked remote of the same project: its token goes before the
		// new one takes its file (a purged one has none left).
		ctx3, cancel := context.WithTimeout(ctx, 3*time.Second)
		_ = s.CallRemote(ctx3, old, http.MethodPost, "/v0/team/leave", struct{}{}, nil)
		cancel()
	}
	if err := WriteFileAtomic(tokenFile, []byte(red.Token+"\n")); err != nil {
		return nil, err
	}
	headersFile := s.headersPath(red.Cap.Project)
	if extra != nil {
		if err := WriteFileAtomic(headersFile, encodeHeaders(extra)); err != nil {
			_ = removeFile(tokenFile)
			return nil, err
		}
	} else {
		_ = removeFile(headersFile)
	}
	saved, used := false, false
	defer func() {
		if saved {
			return
		}
		if used || viaGitHub {
			cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
			defer cancel()
			_ = s.call(cctx, via, hc, http.MethodPost, base+"/v0/team/leave", red.Token, struct{}{}, nil)
		}
		_ = removeFile(tokenFile)
		_ = removeFile(headersFile)
	}()
	x := &Remote{Token: red.Token, HC: hc, R: api.Remote{Project: api.ProjectRef{ID: red.Cap.Project, Slug: red.Cap.Slug},
		Authority: red.Authority, URL: base, Fingerprint: fingerprint, Via: via, Cap: red.Cap, ScopeVersion: red.ScopeVersion,
		Machine: red.Machine, Identity: red.Identity, Joined: time.Now().UTC(), State: api.RemoteOK, TokenFile: tokenFile,
		AuthorityOwner: owner}}
	// 5. Check access: the first authenticated call (redemption stops being
	// repeatable) and the project header.
	var p api.Project
	if err := s.CallRemote(ctx, x, http.MethodGet, "/v0/projects/"+red.Cap.Project, nil, &p); err != nil {
		return nil, fmt.Errorf("the token was issued but the first call failed: %w", err)
	}
	used = true
	// 6. The member's checkouts: asked for, or found by the remote.
	resp := api.JoinResponse{}
	paths, notes := x.checkouts(req)
	resp.Notes = append(resp.Notes, notes...)
	x.R.Paths = paths
	if len(paths) == 0 {
		resp.Notes = append(resp.Notes, "no checkout recorded: pass --path <dir>, or use --project "+red.Cap.Slug+" for writes")
	}
	if err := s.bindAndSave(ctx, x, red.Cap, via, fingerprint, red.Authority); err != nil {
		return nil, err // the token goes back (used)
	}
	saved = true
	unlock()
	// 7. What the member sees: the layer above starts its copy and counts
	// from it.
	if s.Hooks.Joined != nil {
		s.Hooks.Joined(outer, x, &resp)
	}
	snap := x.Snapshot()
	resp.Remote = &snap
	return resp, nil
}

// checkouts is the checkouts a join records: those req names, else the one
// its cwd is in when x's project has that remote (and a note saying so).
func (x *Remote) checkouts(req api.JoinRequest) (paths, notes []string) {
	paths = slices.Clone(req.Paths)
	if len(paths) == 0 && req.Cwd != "" {
		if root := project.GitRoot(project.ExpandPath(req.Cwd)); root != "" {
			if origin := project.NormalizeRemote(project.OriginURL(root)); origin != "" && slices.Contains(x.HeaderRemotes(), origin) {
				paths = []string{root}
				notes = append(notes, "recorded this checkout: "+root)
			}
		}
	}
	for i, pth := range paths {
		if abs, err := filepath.Abs(project.ExpandPath(pth)); err == nil {
			paths[i] = abs
		}
	}
	return paths, notes
}

// sameMember is whether red admits the identity x is joined as, at x's
// home. A GitHub admission of it ended x's token there: a home keeps one
// token for an identity on a node.
func (x *Remote) sameMember(red api.RedeemResponse, via, fingerprint string) bool {
	r := x.Snapshot()
	return r.State == api.RemoteOK && r.Identity == red.Identity && r.Fingerprint == fingerprint &&
		cmp.Or(r.Via, api.ViaTailnet) == cmp.Or(via, api.ViaTailnet)
}

// takeAdmission gives x the token of a later GitHub admission of the same
// member (red): two sign-ins for one project, both approved. taken is false
// when x keeps its token, because the home refuses red's (the sign-ins
// finished here in the other order, and x holds the later one), or when
// x's access ended meanwhile. The caller holds the id (lockJoin).
func (s *Service) takeAdmission(ctx context.Context, x *Remote, req api.JoinRequest, red api.RedeemResponse, hc *http.Client, base string) (res any, taken bool, err error) {
	via, header := x.Snapshot().Via, "/v0/projects/"+red.Cap.Project
	if s.tokenRefused(ctx, via, hc, base, red) {
		return nil, false, nil
	}
	old, ok, err := s.swapToken(x, red.Token)
	if err != nil {
		cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		_ = s.call(cctx, via, hc, http.MethodPost, base+"/v0/team/leave", red.Token, struct{}{}, nil)
		return nil, false, fmt.Errorf("the token file: %w", err)
	}
	if !ok {
		return nil, false, nil
	}
	// The home ended the old token already, unless it keeps one per sign-in.
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	_ = s.call(cctx, via, hc, http.MethodPost, base+"/v0/team/leave", old, struct{}{}, nil)
	cancel()
	// The new token's header moves the cap, the areas and the copy now.
	_ = s.CallRemote(ctx, x, http.MethodGet, header, nil, nil)
	resp := api.JoinResponse{Notes: []string{"this machine had already joined " + red.Cap.Slug + "; it now uses this sign-in's access"}}
	paths, notes := x.checkouts(req)
	resp.Notes = append(resp.Notes, notes...)
	x.Mu.Lock()
	all := slices.Clone(x.R.Paths)
	for _, p := range paths {
		if !slices.Contains(all, p) {
			all = append(all, p)
		}
	}
	x.R.Paths = all
	x.Mu.Unlock()
	if err := s.SaveRoleRemote(context.WithoutCancel(ctx), x); err != nil {
		s.d.Log.Warn("team: save remote", "err", err)
	}
	snap := x.Snapshot()
	resp.Remote = &snap
	return resp, true, nil
}

// tokenRefused is whether the home answers that red's token is dead: a later
// admission of the same member ended it. Only the home's own refusal says so;
// with no answer the token is taken (the home admitted it, and most likely
// last), so a caller swaps to red's token unless this is true.
func (s *Service) tokenRefused(ctx context.Context, via string, hc *http.Client, base string, red api.RedeemResponse) bool {
	err := s.call(ctx, via, hc, http.MethodGet, base+"/v0/projects/"+red.Cap.Project, red.Token, nil, nil)
	return api.IsCode(err, api.CodeUnauthenticated)
}

// swapToken puts token in place of x's, in its file and in memory, and
// answers the old one. The check, the file and the swap happen under x's
// lock: a leave or a purge (both end x under it) comes wholly before (ok is
// false and nothing changed) or wholly after (it takes token with it).
func (s *Service) swapToken(x *Remote, token string) (old string, ok bool, err error) {
	current := s.OwnsRoleRemote(x)
	x.Mu.Lock()
	defer x.Mu.Unlock()
	if !current || x.Left || x.R.State != api.RemoteOK {
		return "", false, nil
	}
	if err := WriteFileAtomic(s.TokenPath(x.R.Project.ID), []byte(token+"\n")); err != nil {
		return "", false, err
	}
	old, x.Token = x.Token, token
	x.Unauth = nil // the old token's refusals say nothing of this one
	return old, true, nil
}

// joinLimit is the longest a join holds its project id (finishJoin) once
// its home admitted it. Tests shorten it.
var joinLimit = 2 * time.Minute

// lockJoin waits until no other join or leave of project id is under way on
// this daemon, then holds id until the returned unlock (which may be called more
// than once). It gives up when ctx ends.
func (s *Service) lockJoin(ctx context.Context, id string) (unlock func(), err error) {
	for {
		s.joinMu.Lock()
		busy, ok := s.joining[id]
		if !ok {
			if s.joining == nil {
				s.joining = map[string]chan struct{}{}
			}
			done := make(chan struct{})
			s.joining[id] = done
			s.joinMu.Unlock()
			var once sync.Once
			return func() {
				once.Do(func() {
					s.joinMu.Lock()
					delete(s.joining, id)
					s.joinMu.Unlock()
					close(done)
				})
			}, nil
		}
		s.joinMu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, api.Errorf(api.CodeUnavailable, "another join or leave of project %s is finishing on this machine: %v", id, ctx.Err())
		}
	}
}

// holds is whether token is x's.
func (x *Remote) holds(token string) bool {
	x.Mu.Lock()
	defer x.Mu.Unlock()
	return x.Token == token
}

func (x *Remote) HasToken() bool {
	x.Mu.Lock()
	defer x.Mu.Unlock()
	return x.Token != ""
}

func (x *Remote) HeaderRemotes() []string {
	x.Mu.Lock()
	defer x.Mu.Unlock()
	var h api.TeamHeader
	_ = json.Unmarshal([]byte(x.HeaderRaw), &h)
	var out []string
	for _, r := range h.Remotes {
		out = append(out, project.NormalizeRemote(r))
	}
	return out
}

// handleLeave is DELETE /v0/team/remotes/{project} (zm leave): the
// authority is asked to revoke the token (best effort), then the token file
// and the record go. It holds the project's id (lockJoin): a join of the
// project this machine has already joined comes wholly before it (and is what
// it leaves) or wholly after (and stays). A machine's first join of a project
// has no record yet, so a leave does not wait for it: it answers "no joined
// project" and the join then lands.
func (s *Service) handleLeave(r *http.Request) (any, error) {
	x := s.ByName(r.PathValue("project"))
	if x == nil {
		return nil, api.NotFound("joined project", r.PathValue("project"))
	}
	id := x.Snapshot().Project.ID
	unlock, err := s.lockJoin(r.Context(), id)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if x = s.ByName(id); x == nil { // another leave's, while this one waited
		return nil, api.NotFound("joined project", r.PathValue("project"))
	}
	out := api.LeaveResponse{Project: x.Snapshot().Project}
	x.RetireRole() // no recovery while the best-effort token revocation waits
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	err = s.CallRemote(ctx, x, http.MethodPost, "/v0/team/leave", struct{}{}, nil)
	cancel()
	out.Revoked = err == nil
	out.Removed = nonNil(s.Remove(r.Context(), x))
	return out, nil
}

// CallRemote is one call to x's authority as the replica (core API JSON),
// with x's token and scope_version; it records what the answer says
// (callAs).
func (s *Service) CallRemote(ctx context.Context, x *Remote, method, path string, in, out any) error {
	var body []byte
	if in != nil {
		body, _ = json.Marshal(in)
	}
	req, err := http.NewRequestWithContext(ctx, method, x.Snapshot().URL+path, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.Send(ctx, x, req, body)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return Decode(resp, out)
}

// call is one plain JSON call over transport via (no token: redemption).
func (s *Service) call(ctx context.Context, via string, hc *http.Client, method, url, token string, in, out any) error {
	_, err := s.callAt(ctx, via, hc, method, url, token, in, out)
	return err
}

// callAt is call, also saying whether the home answered in its own words
// (decode), not a proxy's status or no answer at all.
func (s *Service) callAt(ctx context.Context, via string, hc *http.Client, method, url, token string, in, out any) (own bool, err error) {
	var body []byte
	if in != nil {
		body, _ = json.Marshal(in)
	}
	req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	api.SetHeader(req.Header, api.HeaderProtocol, api.WireProtocol)
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set(api.HeaderAuthorization, "Bearer "+token)
	}
	resp, err := hc.Do(req)
	if err != nil {
		return false, s.Unreachable(via, url, err)
	}
	defer resp.Body.Close()
	return decode(resp, out)
}

func Decode(resp *http.Response, out any) error {
	_, err := decode(resp, out)
	return err
}

// decode is Decode, also saying whether the answer is the home's own (a
// success, or an error in its words), not a status from something between.
func decode(resp *http.Response, out any) (own bool, err error) {
	if resp.StatusCode/100 != 2 {
		var er api.ErrorResponse
		if json.NewDecoder(resp.Body).Decode(&er) == nil && er.Error != nil {
			er.Error.HTTPStatus = resp.StatusCode
			return true, er.Error
		}
		return false, api.Errorf(api.CodeUnavailable, "authority answered %s", resp.Status)
	}
	if out == nil {
		return true, nil
	}
	return true, json.NewDecoder(resp.Body).Decode(out)
}

// unreachable is what a caller sees when the home could not be reached
// over via: the transport's own words (a pin that did not match, a hijacked
// hostname), else unavailable.
func (s *Service) Unreachable(via, url string, err error) error {
	if t := s.d.Transport(via); t != nil {
		if e := t.Explain(url, err); e != nil {
			return e
		}
	}
	return api.Errorf(api.CodeUnavailable, "authority %s unreachable: %v", url, err).WithHint("check this machine is online, and the home")
}
