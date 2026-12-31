package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/runtarget"
)

// scriptedAgent stands in for the agent: it records the credential it got
// and does what plan-<n> says in its nth start. lose ends its box as the
// machine would report it, and exits with the code given, or hangs until it is
// killed when none is; quiet makes the machine stop answering for the box.
const scriptedAgent = `#!/bin/sh
D=%q
[ ! -r /dev/fd/3 ] || cat <&3 >>"$D/tokens"
cat >/dev/null
n=$(($(cat "$D/count" 2>/dev/null || echo 0) + 1))
echo "$n" >"$D/count"
box=$(cat "$D/box")
echo "attempt $n"
lose() {
  [ -z "$2" ] || : >"$D/exited-$box"
  printf '%%s' "$1" >"$D/ending" && mv "$D/ending" "$D/end-$box"
  [ -z "$2" ] || exit "$2"
  sleep 8
}
quiet() { : >"$D/quiet-$box"; sleep 8; }
work() { echo "$1" >"$1" && git add "$1" && git commit -q -m "$1"; }
[ ! -e "$D/plan-$n" ] || . "$D/plan-$n"
exit 0
`

// scriptedDriver is the reference driver behind a script: each binding states
// the memory it was made with, and a box ends when scriptedAgent says so.
// full-<size> leaves that size no room, gone takes every machine out of the
// pool, mute-<box> loses a box's output for good, refuse-<box> refuses it, and dies ends the next box
// before its agent starts.
const scriptedDriver = `#!/bin/sh
D=%q ref=%q
in=$(cat | sed 's/"wait_s": *[0-9]*/"wait_s":1/')
field() { printf '%%s' "$in" | sed -n "s/.*\"$1\": *\"\([^\"]*\)\".*/\1/p"; }
verb=$(printf '%%s' "$in" | sed -n 's/^{[^{]*"verb": *"\([a-z]*\)".*/\1/p')
size=$(printf '%%s' "$in" | sed -n 's/.*"config":{[^}]*"size":"\([^"]*\)".*/\1/p')
mem=$(printf '%%s' "$in" | sed -n 's/.*"config":{[^}]*"memory":"\([^"]*\)".*/\1/p')
id=$(printf '%%s' "$in" | sed -n 's/^{[^{]*"id": *"box:\([^"]*\)".*/\1/p' | tr / _)
case "$verb" in
describe)
  if [ -e "$D/gone" ]; then echo '{"ok":false,"error":{"code":"unavailable","message":"the machine is away"}}'; exit 0; fi
  printf '%%s' "$in" | "$ref" | sed "s/\"memory_mb\": *512/\"memory_mb\":${mem:-512}/"; exit ;;
acquire)
  if [ -e "$D/full-$size" ]; then echo '{"ok":false,"error":{"code":"unavailable","message":"no room now","data":{"reason":"no_room","retry_s":240,"why":"every slot in use"}}}'; exit 0; fi
  echo "$size $(field request_id)" >>"$D/acquired" ;;
spawn) echo "$id" >"$D/box" ;;
exec) if [ -e "$D/dies" ]; then mv "$D/dies" "$D/end-$id"; fi ;;
release) echo "$id" >>"$D/released" ;;
esac
if [ -n "$id" ] && [ -e "$D/quiet-$id" ]; then
  echo '{"ok":false,"error":{"code":"unavailable","message":"the machine does not answer"}}'; exit 0
fi
if [ "$verb" = output ] && [ -e "$D/mute-$id" ]; then
  echo '{"ok":false,"error":{"code":"unavailable","message":"no output now"}}'; exit 0
fi
if [ "$verb" = output ] && [ -e "$D/refuse-$id" ]; then
  echo '{"ok":false,"error":{"code":"not_found","message":"no such process"}}'; exit 0
fi
if [ -n "$id" ] && [ -e "$D/end-$id" ]; then case "$verb" in
output) [ -e "$D/exited-$id" ] || { echo '{"ok":false,"error":{"code":"conflict","message":"the box is not ready"}}'; exit 0; } ;;
exec) echo '{"ok":false,"error":{"code":"conflict","message":"the box is not ready"}}'; exit 0 ;;
status) printf '%%s' "$in" | "$ref" | sed "s/\"state\": *\"ready\"/$(cat "$D/end-$id")/"; exit 0 ;;
esac; fi
printf '%%s' "$in" | exec "$ref"
`

// retryPool is a pool of one that lends sizes, on scriptedDriver, with
// scriptedAgent as the agent in its boxes.
type retryPool struct {
	m    *machine
	dir  string // where the agent, the driver and the test meet
	repo string
	tok  string // the credential file
}

func newRetryPool(t *testing.T, sizes string) *retryPool {
	t.Helper()
	p := &retryPool{m: soloMachine(t, ""), dir: t.TempDir()}
	installed := filepath.Join(p.m.home, runtarget.DriversDir, "zm-run-ref")
	ref, err := os.Readlink(installed)
	if err != nil {
		t.Fatal(err)
	}
	front := filepath.Join(filepath.Dir(ref), "front")
	bin := t.TempDir()
	p.tok = filepath.Join(t.TempDir(), "token")
	for path, body := range map[string]string{
		front:                        fmt.Sprintf(scriptedDriver, p.dir, ref),
		filepath.Join(bin, "claude"): fmt.Sprintf(scriptedAgent, p.dir),
		p.tok:                        "tok-one\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	module[*runtarget.Service](t, p.m).SetLookPath(func(string) (string, error) { return front, nil })
	if err := os.Remove(installed); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(front, installed); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	p.m.ok(t, "create", "--via", "tunnel", "trial")
	p.m.ok(t, "host", "--sizes", sizes, "--name-prefix", "solo", "--reclaim-idle-s", "0", "--no-sudo", "--image", refPin, "--image", agentPin)
	p.m.ok(t, "secrets", "grant", "add", "--name", "CLAUDE_CODE_OAUTH_TOKEN", "--role", "owner", "--scope", "sandbox")

	p.repo, _ = filepath.EvalSymlinks(t.TempDir())
	t.Chdir(p.repo)
	p.git(t, "init", "-q")
	p.git(t, "commit", "-q", "--allow-empty", "-m", "fixture")
	return p
}

func (p *retryPool) git(t *testing.T, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", p.repo, "-c", "user.name=test", "-c", "user.email=test@example.com"}, args...)...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %s %v", args, out, err)
	}
	return strings.TrimSpace(string(out))
}

// plan forgets the last run and says what the agent does in each start.
func (p *retryPool) plan(t *testing.T, starts ...string) {
	t.Helper()
	old, _ := filepath.Glob(filepath.Join(p.dir, "*"))
	for _, f := range old {
		if err := os.Remove(f); err != nil {
			t.Fatal(err)
		}
	}
	for i, s := range starts {
		p.write(t, fmt.Sprintf("plan-%d", i+1), s+"\n")
	}
}

func (p *retryPool) write(t *testing.T, name, body string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(p.dir, name), []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (p *retryPool) read(name string) string {
	b, _ := os.ReadFile(filepath.Join(p.dir, name))
	return strings.TrimSpace(string(b))
}

func (p *retryPool) args(flags ...string) []string {
	return append([]string{"--json", "agent-task", "--image", "ref-image", "--prompt-file", "-", "--secret-file", p.tok, "--timeout", "30m"}, flags...)
}

// Ends a machine reports, as lose takes them.
const (
	endOOM       = `lose '"state":"lost","why":"the box was killed: out of memory (limit 2048 MB)","why_code":"out_of_memory","limit_mb":2048'`
	endReclaimed = `lose '"state":"reclaimed","why":"owner active"'`
)

// Without a retry flag, what a task prints is what it printed before there
// were any: the same fields and the same lines, for a task that ends well and
// for one whose box is lost.
func TestAgentTaskOutputWithoutRetries(t *testing.T) {
	golden, err := filepath.Abs("testdata/agenttask_no_retry.golden")
	if err != nil {
		t.Fatal(err)
	}
	p := newRetryPool(t, "c1m2")
	numbers := regexp.MustCompile(`("(?:acquire|cleanup|collect|prepare|push|run|start|probe|prompt|secrets|spawn|seconds|setup_s)": )[0-9.e-]+|[0-9.]+(s\b)`)
	names := regexp.MustCompile(`solo-c1m2/b[0-9]+|\b[0-9a-f]{40}\b|(at )[0-9a-f]{7,12}\b|("pid": )"[^"]*"`)
	plain := func(s string) string {
		return names.ReplaceAllString(numbers.ReplaceAllString(s, "${1}N${2}"), "${1}${2}X")
	}
	var got strings.Builder
	for _, tc := range []struct{ name, plan string }{{"ends well", "echo fine"}, {"box lost", endOOM}} {
		p.plan(t, tc.plan)
		o, e, code := p.m.runIn(t, "do it", p.args()...)
		fmt.Fprintf(&got, "== %s: exit %d\n%s-- stderr\n%s", tc.name, code, plain(o), plain(e))
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got.String() != string(want) {
		t.Errorf("got:\n%s\nwant:\n%s", got.String(), want)
	}
}

// Every state, code and exit of an attempt, under every policy that matters:
// what runs again, on which size, and after how long.
func TestDecideRetry(t *testing.T) {
	exit := func(n int) *int { return &n }
	lost := func(state, code string) *lostBox { return &lostBox{State: state, Code: code} }
	both := retryPolicy{lost: 2, grow: true}
	const never, same, larger = "never", "same", "larger"

	// With reruns left and both flags on, by how the box ended and the exit.
	for _, tc := range []struct {
		state string
		lost  *lostBox
		none  string // no exit seen
		high  string // an exit of 128 or more
	}{
		{"exited", nil, never, never},
		{"failed", nil, never, never},
		{"timeout", nil, never, never},
		{"interrupted", nil, never, never},
		{"lost", nil, never, never}, // its release may have ended an agent at work
		{"lost", lost("lost", ""), same, same},
		{"lost", lost("lost", "signal"), same, same},
		{"lost", lost("lost", "a_code_from_later"), same, same},
		{"lost", lost("lost", "out_of_memory"), larger, larger},
		{"lost", lost("lost", "volume_quota"), never, never},
		{"lost", lost("reclaimed", ""), same, same},
		{"lost", lost("reclaimed", "signal"), same, same},
		{"lost", lost("reclaimed", "volume_quota"), never, never},
		{"lost", lost("expired", ""), never, never},
		{"lost", lost("expired", "signal"), never, never},
		{"lost", lost("expired", "out_of_memory"), never, never},
		{"lost", lost("released", ""), never, never},
	} {
		for _, x := range []struct {
			exit *int
			want string
		}{{nil, tc.none}, {exit(0), never}, {exit(3), never}, {exit(127), never}, {exit(128), tc.high}, {exit(137), tc.high}, {exit(255), tc.high}} {
			e := attemptEnd{state: tc.state, exit: x.exit, lost: tc.lost}
			name := fmt.Sprintf("%s %+v", tc.state, tc.lost)
			if x.exit != nil {
				name += fmt.Sprintf(" exit %d", *x.exit)
			}
			d := decideRetry(both, retryUsed{}, e)
			if got := map[bool]string{false: never, true: same}[d.again]; d.grow && got == same && x.want != larger || !d.grow && got != x.want || d.hold != 0 {
				t.Errorf("%s: %+v, want %s", name, d, x.want)
			}
			if tc.state == "lost" && d.why == "" {
				t.Errorf("%s: no reason given", name)
			}
			// Never without the flags, or with the agent's result in hand.
			got := e
			got.result = true
			for what, d := range map[string]retryDecision{"no flags": decideRetry(retryPolicy{}, retryUsed{}, e), "result": decideRetry(both, retryUsed{}, got)} {
				if d.again || d.grow {
					t.Errorf("%s, %s: runs again", name, what)
				}
			}
		}
	}

	oom, gone := attemptEnd{state: "lost", lost: lost("lost", "out_of_memory")}, attemptEnd{state: "lost", lost: lost("lost", "signal")}
	away := attemptEnd{state: "failed", away: true}
	for _, tc := range []struct {
		name  string
		p     retryPolicy
		used  retryUsed
		e     attemptEnd
		again bool
		hold  time.Duration
	}{
		{"memory, only --retry-lost", retryPolicy{lost: 5}, retryUsed{}, oom, false, 0},
		{"memory twice", both, retryUsed{grew: true}, oom, false, 0},
		{"memory after every rerun is used", both, retryUsed{lost: 2}, oom, true, 0},
		{"lost, only --grow-on-oom", retryPolicy{grow: true}, retryUsed{}, gone, false, 0},
		{"lost on the larger size", both, retryUsed{grew: true}, gone, true, 0},
		{"lost, none left", both, retryUsed{lost: 2}, gone, false, 0},
		{"second hold", retryPolicy{lost: 9}, retryUsed{lost: 1}, gone, true, 10 * time.Minute},
		{"third hold", retryPolicy{lost: 9}, retryUsed{lost: 2}, gone, true, 20 * time.Minute},
		{"fourth hold", retryPolicy{lost: 9}, retryUsed{lost: 3}, gone, true, 40 * time.Minute},
		{"machine away, first", both, retryUsed{}, away, true, 0},
		{"machine away, third hold", retryPolicy{lost: 9}, retryUsed{lost: 2}, away, true, 20 * time.Minute},
		{"machine away, none left", both, retryUsed{lost: 2}, away, false, 0},
		{"machine away, only --grow-on-oom", retryPolicy{grow: true}, retryUsed{grew: true}, away, false, 0},
		{"machine away, no flags", retryPolicy{}, retryUsed{}, away, false, 0},
		{"later holds", retryPolicy{lost: 9}, retryUsed{lost: 7}, gone, true, 40 * time.Minute},
	} {
		if d := decideRetry(tc.p, tc.used, tc.e); d.again != tc.again || d.hold != tc.hold || d.grow != (tc.again && tc.e.lost != nil && tc.e.lost.Code == "out_of_memory") {
			t.Errorf("%s: %+v, want again=%t after %v", tc.name, d, tc.again, tc.hold)
		}
	}
}

// retryResult is what the tests read of a task's --json with retries.
type retryResult struct {
	agentTaskResultJSON
	Attempts []taskAttempt
}

func (p *retryPool) task(t *testing.T, ctx context.Context, flags ...string) (retryResult, string, int) {
	t.Helper()
	t.Setenv(EnvHome, p.m.home)
	var o, e strings.Builder
	code := Run(ctx, p.args(flags...), strings.NewReader("do it"), &o, &e)
	var r retryResult
	if err := json.Unmarshal([]byte(o.String()), &r); err != nil {
		t.Fatalf("exit %d: %v\n%s\n%s", code, err, o.String(), e.String())
	}
	if strings.Contains(o.String()+e.String(), "tok-") {
		t.Fatalf("the credential shows:\n%s\n%s", o.String(), e.String())
	}
	return r, e.String(), code
}

// asked are the sizes acquired, in order; every ask must have an id of its own.
func (p *retryPool) asked(t *testing.T) []string {
	t.Helper()
	var sizes, ids []string
	for _, l := range strings.Fields(strings.ReplaceAll(p.read("acquired"), "\n", " ")) {
		if len(sizes) == len(ids) {
			sizes = append(sizes, l)
		} else if slices.Contains(ids, l) {
			t.Errorf("request id %s was used twice", l)
		} else {
			ids = append(ids, l)
		}
	}
	return sizes
}

func sizesOf(as []taskAttempt) (sizes []string) {
	for _, a := range as {
		sizes = append(sizes, a.Size)
	}
	return sizes
}

func TestAgentTaskRunsAgain(t *testing.T) {
	p := newRetryPool(t, "c1m2,c2m4")
	bg := context.Background()
	const lostPlain = `lose '"state":"lost","why":"the box was killed: out of memory (limit 2048 MB)"'` // a driver from before the codes
	const oomLarger = `lose '"state":"lost","why":"the box was killed: out of memory (limit 4096 MB)","why_code":"out_of_memory","limit_mb":4096'`

	for _, tc := range []struct {
		name   string
		plan   []string
		flags  []string
		code   int
		sizes  []string // asked, in order
		slept  []time.Duration
		errHas []string
	}{
		{name: "memory, then well on the larger size", plan: []string{endOOM, "work second"}, flags: []string{"--grow-on-oom", "--within", "2h"},
			sizes: []string{"c1m2", "c2m4"}},
		{name: "memory twice", plan: []string{endOOM, oomLarger}, flags: []string{"--grow-on-oom", "--retry-lost", "3", "--within", "2h"},
			code: 1, sizes: []string{"c1m2", "c2m4"}, errHas: []string{"out of memory again on the larger size", "attempt 1 on c1m2: lost (the box was killed: out of memory (limit 2048 MB))", "attempt 2 on c2m4: lost (the box was killed: out of memory (limit 4096 MB))"}},
		{name: "memory on the largest size", plan: []string{oomLarger}, flags: []string{"--size", "c2m4", "--grow-on-oom", "--within", "2h"},
			code: 1, sizes: []string{"c2m4"}, errHas: []string{"out of memory on c2m4 (4096 MB), and no larger size is offered"}},
		{name: "memory on a named target grows on its machine", plan: []string{endOOM}, flags: []string{"--on", "solo-c1m2", "--grow-on-oom", "--within", "2h"},
			sizes: []string{"c1m2", "c2m4"}},
		{name: "memory without --grow-on-oom", plan: []string{endOOM}, flags: []string{"--retry-lost", "3", "--within", "2h"},
			code: 1, sizes: []string{"c1m2"}, errHas: []string{"--grow-on-oom is not set"}},
		{name: "taken back twice, then well", plan: []string{"work first; " + endReclaimed, endReclaimed, "work third"}, flags: []string{"--retry-lost", "2", "--within", "2h"},
			sizes: []string{"c1m2", "c1m2", "c1m2"}, slept: []time.Duration{10 * time.Minute}},
		{name: "taken back once too often", plan: []string{endReclaimed, endReclaimed}, flags: []string{"--retry-lost", "1", "--within", "2h"},
			code: 1, sizes: []string{"c1m2", "c1m2"}, errHas: []string{"no rerun is left (--retry-lost 1)", "attempt 2 on c1m2: reclaimed (owner active)"}},
		{name: "taken back on the larger size stays there", plan: []string{endOOM, endReclaimed}, flags: []string{"--grow-on-oom", "--retry-lost", "1", "--within", "2h"},
			sizes: []string{"c1m2", "c2m4", "c2m4"}},
		{name: "no code never grows", plan: []string{lostPlain}, flags: []string{"--grow-on-oom", "--within", "2h"},
			code: 1, sizes: []string{"c1m2"}, errHas: []string{"no rerun is left"}},
		{name: "no code is a lost box", plan: []string{lostPlain}, flags: []string{"--grow-on-oom", "--retry-lost", "1", "--within", "2h"},
			sizes: []string{"c1m2", "c1m2"}},
		{name: "a finished command whose box is lost", plan: []string{"work first; " + endOOM + " 0"}, flags: []string{"--grow-on-oom", "--retry-lost", "3", "--within", "2h"},
			code: 1, sizes: []string{"c1m2"}, errHas: []string{"its command had finished (exit 0)"}},
		{name: "a failed command whose box is lost", plan: []string{endReclaimed + " 3"}, flags: []string{"--retry-lost", "3", "--within", "2h"},
			code: 3, sizes: []string{"c1m2"}, errHas: []string{"its command had finished (exit 3)"}},
		{name: "a killed command whose box is lost", plan: []string{endReclaimed + " 137"}, flags: []string{"--retry-lost", "3", "--within", "2h"},
			sizes: []string{"c1m2", "c1m2"}},
		{name: "a killed command whose box lives", plan: []string{"exit 137"}, flags: []string{"--retry-lost", "3", "--within", "2h"},
			code: 137, sizes: []string{"c1m2"}},
		{name: "a failed command", plan: []string{"exit 3"}, flags: []string{"--retry-lost", "3", "--grow-on-oom", "--within", "2h"},
			code: 3, sizes: []string{"c1m2"}},
		{name: "released by someone else", plan: []string{`lose '"state":"released"'`}, flags: []string{"--retry-lost", "3", "--within", "2h"},
			code: 1, sizes: []string{"c1m2"}, errHas: []string{"its sandbox is released, which is not run again"}},
		{name: "expired", plan: []string{`lose '"state":"expired"'`}, flags: []string{"--retry-lost", "3", "--within", "2h"},
			code: 1, sizes: []string{"c1m2"}, errHas: []string{"its sandbox is expired"}},
		{name: "no time for the hold", plan: []string{endReclaimed, endReclaimed}, flags: []string{"--retry-lost", "5", "--within", "16m"},
			code: 1, sizes: []string{"c1m2", "c1m2"}, errHas: []string{"16m0s of --within is left", "would wait 10m0s first", "at least 7m0s"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			slept := fakeRoomClock(t)
			p.plan(t, tc.plan...)
			r, e, code := p.task(t, bg, tc.flags...)
			sizes := p.asked(t)
			if code != tc.code || !slices.Equal(sizes, tc.sizes) || !slices.Equal(*slept, tc.slept) || !slices.Equal(sizesOf(r.Attempts), tc.sizes) {
				t.Fatalf("exit %d, sizes %v, waited %v, want %d %v %v\n%+v\n%s", code, sizes, *slept, tc.code, tc.sizes, tc.slept, r, e)
			}
			for _, w := range tc.errHas {
				if !strings.Contains(r.Error, w) {
					t.Errorf("no %q in %q", w, r.Error)
				}
			}
			if got := strings.Count(e, "; running it again on "); got != len(tc.sizes)-1 {
				t.Errorf("%d lines for a rerun, want %d:\n%s", got, len(tc.sizes)-1, e)
			}
			if n := len(strings.Fields(p.read("released"))); n != len(tc.sizes) || !r.Released {
				t.Errorf("%d boxes released of %d", n, len(tc.sizes))
			}
			for i, a := range r.Attempts {
				if a.N != i+1 || a.Box == "" || a.State != "lost" && a.Lost != nil {
					t.Errorf("attempt %+v", a)
				}
			}
			if last := r.Attempts[len(r.Attempts)-1]; last.Box != r.Handle || last.State != r.State {
				t.Errorf("the last attempt %+v is not the answer %+v", last, r)
			}
			// Work of an attempt that was lost is not in the next one's.
			if last := tc.plan[len(tc.plan)-1]; code == 0 && strings.HasPrefix(last, "work ") {
				if r.Commits != 1 || p.git(t, "log", "-1", "--format=%s", r.Ref) != strings.TrimPrefix(last, "work ") {
					t.Errorf("commits %d at %s", r.Commits, r.Ref)
				}
			}
		})
	}

	// Each attempt reads the credential file again, and writes a stdout file
	// of its own beside the first.
	t.Run("a credential and an output file each", func(t *testing.T) {
		fakeRoomClock(t)
		// Report the killed command's exit so the driver keeps its output
		// readable even if the box is reclaimed before the first read.
		p.plan(t, fmt.Sprintf("echo tok-two >%q; %s", p.tok, endReclaimed+" 137"), "echo second")
		t.Cleanup(func() { _ = os.WriteFile(p.tok, []byte("tok-one\n"), 0o600) })
		out := filepath.Join(t.TempDir(), "out")
		r, e, code := p.task(t, bg, "--retry-lost", "1", "--within", "2h", "--stdout-file", out)
		if code != 0 || p.read("tokens") != "tok-one\ntok-two" {
			t.Fatalf("exit %d, credentials %q\n%s", code, p.read("tokens"), e)
		}
		for i, want := range []string{"attempt 1\n", "attempt 2\nsecond\n"} {
			path := attemptPath(out, i+1)
			if b, err := os.ReadFile(path); err != nil || string(b) != want || r.Attempts[i].Stdout != path {
				t.Errorf("attempt %d: %q %v, said %q", i+1, b, err, r.Attempts[i].Stdout)
			}
		}
		p.plan(t)
		_ = os.Remove(out)
		if r, _, code := p.taskText(t, "--retry-lost", "1", "--within", "2h", "--stdout-file", out); code == 0 || !strings.Contains(r, out+".2, which exists") || p.read("acquired") != "" {
			t.Errorf("an attempt's file that exists: exit %d %s", code, r)
		}
	})

	// The larger size is waited for as long as the budget allows, whatever
	// --wait says; the reasons of both attempts are in the end.
	t.Run("no time for the wait for room", func(t *testing.T) {
		slept := fakeRoomClock(t)
		p.plan(t, endOOM)
		p.write(t, "full-c2m4", "")
		r, e, code := p.task(t, bg, "--grow-on-oom", "--retry-lost", "3", "--within", "20m")
		var waited time.Duration
		for _, d := range *slept {
			waited += d
		}
		if code != 1 || waited != 13*time.Minute || !slices.Equal(p.asked(t), []string{"c1m2"}) || len(r.Attempts) != 2 || r.Attempts[1].State != "failed" ||
			!strings.Contains(r.Error, "no room") || !strings.Contains(r.Error, "attempt 1 on c1m2: lost (the box was killed: out of memory") {
			t.Fatalf("exit %d, waited %v\n%+v\n%s", code, waited, r, e)
		}
	})

	// An attempt gets what the budget leaves after what follows the agent,
	// not its --timeout, and a task cut off by it is not run again.
	t.Run("no time in an attempt", func(t *testing.T) {
		fakeRoomClock(t)
		least := taskAttemptLeast
		t.Cleanup(func() { taskAttemptLeast = least })
		taskAttemptLeast = time.Second
		p.plan(t, endReclaimed, "sleep 40")
		began := time.Now()
		r, e, code := p.task(t, bg, "--retry-lost", "3", "--within", "2m3s")
		if code != 124 || r.State != "timeout" || len(r.Attempts) != 2 || !r.Released || time.Since(began) > 35*time.Second || !strings.Contains(r.Error, "--within") {
			t.Fatalf("exit %d after %v\n%+v\n%s", code, time.Since(began), r, e)
		}
	})

	t.Run("Ctrl-C in a hold", func(t *testing.T) {
		slept := fakeRoomClock(t)
		ctx, cancel := context.WithCancel(bg)
		defer cancel()
		sleep := roomSleep
		roomSleep = func(ctx context.Context, d time.Duration) error { cancel(); return sleep(ctx, d) }
		p.plan(t, endReclaimed, endReclaimed)
		r, e, code := p.task(t, ctx, "--retry-lost", "3", "--within", "2h")
		if code != 130 || r.State != "interrupted" || r.Lost != nil || len(r.Attempts) != 2 || len(*slept) != 1 || len(p.asked(t)) != 2 || len(strings.Fields(p.read("released"))) != 2 {
			t.Fatalf("exit %d, waited %v\n%+v\n%s", code, *slept, r, e)
		}
	})

	// Output that cannot be read is not a box that ended.
	t.Run("a box that does not answer", func(t *testing.T) {
		// The machine does not answer for the box: no wait for the pool
		// (TestAgentTaskPoolAway) before what follows.
		lostAfter, releaseFor, awayFor := jobLostAfter, runReleaseFor, jobAwayFor
		t.Cleanup(func() { jobLostAfter, runReleaseFor, jobAwayFor = lostAfter, releaseFor, awayFor })
		jobLostAfter, runReleaseFor, jobAwayFor = 0, 100*time.Millisecond, 0
		// onWait runs f with the number of each wait, and the box's id.
		onWait := func(t *testing.T, f func(n int, box string)) {
			sleep, n := roomSleep, 0
			roomSleep = func(ctx context.Context, d time.Duration) error {
				n++
				f(n, p.read("box"))
				return sleep(ctx, d)
			}
		}
		answers := func(_ int, box string) { _ = os.Remove(filepath.Join(p.dir, "quiet-"+box)) }

		// It answers again with its agent finished, or still at work: the
		// same box is read on, and its commits come back.
		for name, plan := range map[string]string{"finished": `: >"$D/quiet-$box"; sleep 2; work first; echo after`, "still at work": "quiet; work first; echo after"} {
			t.Run(name, func(t *testing.T) {
				fakeRoomClock(t)
				onWait(t, answers)
				p.plan(t, plan)
				out := filepath.Join(t.TempDir(), "out")
				r, e, code := p.task(t, bg, "--retry-lost", "3", "--within", "2h", "--stdout-file", out)
				b, _ := os.ReadFile(out)
				if code != 0 || r.State != "exited" || r.Commits != 1 || len(r.Attempts) != 1 || len(p.asked(t)) != 1 || len(strings.Fields(p.read("released"))) != 1 || string(b) != "attempt 1\nafter\n" {
					t.Fatalf("exit %d, output %q\n%+v\n%s", code, b, r, e)
				}
			})
		}

		t.Run("never", func(t *testing.T) {
			slept := fakeRoomClock(t)
			p.plan(t, "quiet")
			r, e, code := p.task(t, bg, "--retry-lost", "3", "--within", "8m")
			if code != 1 || r.State != "lost" || len(p.asked(t)) != 1 || r.Released || !strings.Contains(r.Error, "nothing confirmed that its sandbox was lost") || len(*slept) != 28 {
				t.Fatalf("exit %d, waited %v\n%+v\n%s", code, *slept, r, e)
			}
		})

		// Known to be lost only after the agent's time: it runs again.
		t.Run("lost in the end", func(t *testing.T) {
			fakeRoomClock(t)
			onWait(t, func(n int, box string) {
				if n == 150 {
					p.write(t, "end-"+box, `"state":"lost","why":"its lease ended and its machine did not say how"`)
					answers(n, box)
				}
			})
			p.plan(t, "quiet")
			r, e, code := p.task(t, bg, "--retry-lost", "1", "--within", "2h")
			if code != 0 || len(r.Attempts) != 2 || r.Attempts[0].Lost == nil || len(p.asked(t)) != 2 {
				t.Fatalf("exit %d\n%+v\n%s", code, r, e)
			}
		})

		// Its output never comes back, but the box is up: its commits are
		// read once, at the end of its time, and it is not run again.
		t.Run("no output", func(t *testing.T) {
			slept := fakeRoomClock(t)
			runReleaseFor = releaseFor
			p.plan(t, `: >"$D/mute-$box"; sleep 2; work first`)
			r, e, code := p.task(t, bg, "--retry-lost", "3", "--within", "2h")
			if code != 1 || r.State != "lost" || len(r.Attempts) != 1 || !r.Released || r.Ref == "" || r.Attempts[0].Ref != r.Ref || !strings.Contains(r.Error, "its commits are at "+r.Ref) || len(*slept) < 120 {
				t.Fatalf("exit %d\n%+v\n%s", code, r, e)
			}
			if got := p.git(t, "log", "-1", "--format=%s", r.Ref); got != "first" {
				t.Errorf("the ref holds %q", got)
			}
		})

		// The agent is done, read before its commits were there; then its box
		// goes as they are asked for again. Never run twice.
		t.Run("done, then lost", func(t *testing.T) {
			fakeRoomClock(t)
			onWait(t, func(n int, _ string) {
				if n == 2 {
					p.write(t, "dies", `"state":"reclaimed","why":"owner active"`)
				}
			})
			p.plan(t, `for o in "$HOME"/.potluck/agent-task/*/out; do echo exited >"$o/status"; done; : >"$D/refuse-$box"; sleep 8`)
			r, e, code := p.task(t, bg, "--retry-lost", "3", "--within", "2h")
			if code != 1 || r.State != "lost" || r.Lost == nil || len(p.asked(t)) != 1 {
				t.Fatalf("exit %d\n%+v\n%s", code, r, e)
			}
		})

		t.Run("Ctrl-C", func(t *testing.T) {
			fakeRoomClock(t)
			ctx, cancel := context.WithCancel(bg)
			defer cancel()
			onWait(t, func(int, string) { cancel() })
			p.plan(t, "quiet")
			r, e, code := p.task(t, ctx, "--retry-lost", "3", "--within", "2h")
			if code != 130 || r.State != "interrupted" || len(p.asked(t)) != 1 {
				t.Fatalf("exit %d\n%+v\n%s", code, r, e)
			}
		})
	})

	// Without --within the same holds, to the end of --timeout.
	t.Run("a box that does not answer, no --within", func(t *testing.T) {
		lostAfter, grace, awayFor := jobLostAfter, agentTaskGrace, jobAwayFor
		t.Cleanup(func() { jobLostAfter, agentTaskGrace, jobAwayFor = lostAfter, grace, awayFor })
		jobLostAfter, jobAwayFor = 0, 0
		// onWait runs f with the number of each wait, and the box's id.
		onWait := func(t *testing.T, f func(n int, box string)) {
			sleep, n := roomSleep, 0
			roomSleep = func(ctx context.Context, d time.Duration) error {
				n++
				f(n, p.read("box"))
				return sleep(ctx, d)
			}
		}

		// Only the output is away, and comes back once the agent is done.
		t.Run("back", func(t *testing.T) {
			fakeRoomClock(t)
			onWait(t, func(n int, box string) {
				if n == 3 {
					time.Sleep(3 * time.Second)
					_ = os.Remove(filepath.Join(p.dir, "mute-"+box))
				}
			})
			p.plan(t, `: >"$D/mute-$box"; sleep 1; work first; echo after`)
			out := filepath.Join(t.TempDir(), "out")
			r, e, code := p.task(t, bg, "--stdout-file", out)
			b, _ := os.ReadFile(out)
			if code != 0 || r.State != "exited" || r.Commits != 1 || !r.Released || len(p.asked(t)) != 1 || string(b) != "attempt 1\nafter\n" {
				t.Fatalf("exit %d, output %q\n%+v\n%s", code, b, r, e)
			}
		})

		// It never comes back: the commits are read once the time is over.
		t.Run("no output", func(t *testing.T) {
			slept := fakeRoomClock(t)
			p.plan(t, `: >"$D/mute-$box"; sleep 2; work first`)
			r, e, code := p.task(t, bg, "--timeout", "5m") // and 2.5 minutes, asked every 15 s
			if code != 1 || r.State != "lost" || r.Ref == "" || !r.Released || len(*slept) != 30 {
				t.Fatalf("exit %d, %d waits\n%+v\n%s", code, len(*slept), r, e)
			}
		})

		// Refused for good: what it did is there once it is done, not only at
		// the end of its time. Its exit is not known.
		for name, flags := range map[string][]string{"refused": {"--timeout", "5m"}, "refused, --within": {"--timeout", "5m", "--within", "20m"}} {
			t.Run(name, func(t *testing.T) {
				slept := fakeRoomClock(t)
				onWait(t, func(int, string) { time.Sleep(500 * time.Millisecond) })
				p.plan(t, `: >"$D/refuse-$box"; sleep 2; work first`)
				r, e, code := p.task(t, bg, flags...)
				if code != 1 || r.State != "lost" || r.Exit != nil || r.Ref == "" || r.Commits != 1 || !r.Released || len(*slept) > 15 {
					t.Fatalf("exit %d, %d waits\n%+v\n%s", code, len(*slept), r, e)
				}
			})
		}

		// Up, unread, and still at work past its time: a timeout.
		for name, flags := range map[string][]string{"timeout": {"--timeout", "5m"}, "timeout, --within": {"--timeout", "5m", "--within", "20m"}} {
			t.Run(name, func(t *testing.T) {
				fakeRoomClock(t)
				p.plan(t, `: >"$D/mute-$box"; while [ -d "$D" ] && [ ! -s "$D/released" ]; do sleep 0.2; done`)
				r, e, code := p.task(t, bg, flags...)
				if code != 124 || r.State != "timeout" || r.Exit != nil || !r.Released || !strings.Contains(r.Error, "its exit was not read") {
					t.Fatalf("exit %d\n%+v\n%s", code, r, e)
				}
			})
		}

		// Neither its output nor its status: no longer than without the status.
		t.Run("never", func(t *testing.T) {
			release := runReleaseFor
			t.Cleanup(func() { runReleaseFor = release })
			runReleaseFor = 100 * time.Millisecond
			slept := fakeRoomClock(t)
			p.plan(t, "quiet")
			r, e, code := p.task(t, bg)
			if code != 1 || r.State != "lost" || r.Lost != nil || len(*slept) != 0 {
				t.Fatalf("exit %d, waited %v\n%+v\n%s", code, *slept, r, e)
			}
		})

		// Ctrl-C stops the agent, and what it left comes back; a second one
		// ends at once.
		for _, twice := range []bool{false, true} {
			t.Run(fmt.Sprintf("Ctrl-C, twice %t", twice), func(t *testing.T) {
				fakeRoomClock(t)
				agentTaskGrace = 8 * time.Second
				if twice {
					agentTaskGrace = time.Minute
				}
				ctx, cancel := context.WithCancel(bg)
				defer cancel()
				onWait(t, func(n int, _ string) {
					if n != 1 {
						return
					}
					// The driver mutes output only after the agent has committed
					// and installed its TERM trap. The first wait is our handshake.
					cancel()
					if twice {
						go func() { // once the first one's TERM arrived
							for p.read("stopped") == "" {
								if time.Sleep(50 * time.Millisecond); t.Context().Err() != nil {
									return
								}
							}
							_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
						}()
					}
				})
				p.plan(t, `trap 'echo TERM >>"$D/stopped"; exit 0' TERM; work first; : >"$D/mute-$box"; while :; do sleep 0.2; done`)
				began := time.Now()
				r, e, code := p.task(t, ctx)
				if code != 130 || r.State != "interrupted" || !r.Released || p.read("stopped") != "TERM" || (r.Ref == "") != twice || time.Since(began) > 50*time.Second {
					t.Fatalf("exit %d after %v, stopped %q\n%+v\n%s", code, time.Since(began), p.read("stopped"), r, e)
				}
			})
		}
	})

	// A machine out of the pool when a rerun asks for it takes one rerun, and
	// is asked for the same size after the next hold; never a first run's.
	t.Run("a machine that is gone", func(t *testing.T) {
		away := func(t *testing.T, from, back int) *[]time.Duration {
			slept := fakeRoomClock(t)
			sleep, n := roomSleep, 0
			roomSleep = func(ctx context.Context, d time.Duration) error {
				if n++; n == from {
					p.write(t, "gone", "")
				} else if n == back {
					_ = os.Remove(filepath.Join(p.dir, "gone"))
				}
				return sleep(ctx, d)
			}
			return slept
		}
		min := time.Minute
		slept := away(t, 1, 2)
		p.plan(t, endReclaimed, endReclaimed)
		r, e, code := p.task(t, bg, "--retry-lost", "3", "--within", "3h")
		if code != 0 || !slices.Equal(p.asked(t), []string{"c1m2", "c1m2", "c1m2"}) || !slices.Equal(*slept, []time.Duration{10 * min, 20 * min}) ||
			len(r.Attempts) != 4 || r.Attempts[2].Box != "" || !strings.Contains(e, "attempt 3 got no sandbox; running it again on c1m2 in 20 minutes") {
			t.Errorf("back in time: exit %d, waited %v\n%+v\n%s", code, *slept, r, e)
		}

		away(t, 1, 0)
		p.plan(t, endReclaimed, endReclaimed)
		if r, e, code = p.task(t, bg, "--retry-lost", "2", "--within", "3h"); code != 1 || r.ErrorCode != "no_target" || !strings.Contains(r.Error, "no rerun is left (--retry-lost 2)") {
			t.Errorf("not back: exit %d\n%+v\n%s", code, r, e)
		}

		// The larger size's machine, asked for after a kill for memory.
		slept = away(t, 0, 1)
		p.plan(t, `: >"$D/gone"; `+endOOM)
		if r, e, code = p.task(t, bg, "--grow-on-oom", "--retry-lost", "2", "--within", "2h"); code != 0 || !slices.Equal(p.asked(t), []string{"c1m2", "c2m4"}) || !slices.Equal(*slept, []time.Duration{10 * min}) {
			t.Errorf("larger: exit %d, waited %v\n%+v\n%s", code, *slept, r, e)
		}

		away(t, 0, 0)
		p.plan(t)
		p.write(t, "gone", "")
		if r, e, code = p.task(t, bg, "--size", "c1m2", "--retry-lost", "2", "--within", "2h"); code != 1 || len(r.Attempts) != 1 {
			t.Errorf("a first run: exit %d\n%+v\n%s", code, r, e)
		}
	})

	// --timeout is cut when an attempt starts, before a machine is asked: one
	// whose lifetime cap (1h) could not hold all of it still takes the task.
	t.Run("the time cut before a machine is asked", func(t *testing.T) {
		fakeRoomClock(t)
		p.plan(t)
		if r, e, code := p.task(t, bg, "--timeout", "90m", "--retry-lost", "1", "--within", "45m"); code != 0 {
			t.Fatalf("exit %d\n%+v\n%s", code, r, e)
		}
	})

	t.Run("a box lost before its agent starts", func(t *testing.T) {
		fakeRoomClock(t)
		p.plan(t)
		p.write(t, "dies", `"state":"reclaimed","why":"owner active"`)
		r, e, code := p.task(t, bg, "--retry-lost", "1", "--within", "2h")
		if code != 0 || len(r.Attempts) != 2 || r.Attempts[0].Lost == nil || p.read("count") != "1" {
			t.Fatalf("exit %d\n%+v\n%s", code, r, e)
		}
	})

	t.Run("usage", func(t *testing.T) {
		p.plan(t)
		for _, tc := range []struct {
			flags []string
			want  string
		}{
			{[]string{"--retry-lost", "1"}, "need --within"},
			{[]string{"--grow-on-oom"}, "need --within"},
			{[]string{"--retry-lost", "-1", "--within", "1h"}, "--retry-lost must be"},
			{[]string{"--retry-lost", "1", "--within", "0"}, "more than 0"},
			{[]string{"--retry-lost", "1", "--within", "6m"}, "at least 7m0s"},
			{[]string{"--retry-lost", "1", "--within", "1h", "--keep"}, "--keep is not taken"},
		} {
			if out, _, code := p.taskText(t, tc.flags...); code == 0 || !strings.Contains(out, tc.want) || p.read("acquired") != "" {
				t.Errorf("%v: exit %d %s", tc.flags, code, out)
			}
		}
	})
}

// taskText is task for a run refused before there is a result.
func (p *retryPool) taskText(t *testing.T, flags ...string) (string, string, int) {
	t.Helper()
	return func(o, e string, code int) (string, string, int) { return o + e, e, code }(p.m.runIn(t, "do it", p.args(flags...)...))
}

// Each attempt leases a credential of its own, and none outlives its sandbox.
func TestAgentTaskLeasesAgainForARerun(t *testing.T) {
	be := &leaseFake{}
	testLeaseBackend = be
	t.Cleanup(func() { testLeaseBackend = nil })
	p := newRetryPool(t, "c1m2")
	p.m.ok(t, "secrets", "grant", "add", "--kind", "provider-lease", "--name", "CLAUDE_CODE_OAUTH_TOKEN", "--role", "owner",
		"--scope", "box", "--ceiling", `{"providers":["claude"]}`)
	fakeRoomClock(t)
	p.plan(t, endReclaimed)
	o, e, code := p.m.runIn(t, "do it", "--json", "agent-task", "--image", "ref-image", "--prompt-file", "-", "--lease", "--timeout", "30m", "--retry-lost", "1", "--within", "2h")
	for range 100 {
		if _, released := be.count(); released == 2 {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if asked, released := be.count(); code != 0 || asked != 2 || released != 2 {
		t.Fatalf("exit %d, leased %d, released %d\n%s\n%s", code, asked, released, o, e)
	}
}

// The command's time is cut again when it starts, to what a long wait for
// room left of the budget, and it is not started with next to nothing.
func TestJobBudgetCutsTheCommand(t *testing.T) {
	slept := fakeRoomClock(t)
	o := boxJobOptions{timeout: time.Hour, finishGrace: time.Minute, runLeast: time.Minute}
	if d, err := o.commandTime(); d != time.Hour || err != nil || o.followFor() != time.Hour+time.Minute+jobKillGrace {
		t.Fatalf("no budget: %v %v, followed for %v", d, err, o.followFor())
	}
	o.budget = newJobBudget(clockNow(), 30*time.Minute)
	for _, tc := range []struct{ wait, run time.Duration }{{0, 28 * time.Minute}, {20 * time.Minute, 8 * time.Minute}, {7 * time.Minute, time.Minute}, {time.Second, 0}} {
		_ = clockSleep(context.Background(), tc.wait)
		d, err := o.commandTime()
		if d != tc.run || (err != nil) != (tc.run == 0) || o.followFor() > o.budget.left()-jobCollectFor-jobEndFor {
			t.Errorf("after waits %v: %v %v, want %v", *slept, d, err, tc.run)
		}
	}
}

// The budget goes on while this machine sleeps, and a wall clock set back
// gives it nothing: a wait for room and a hold end by the same clock.
func TestJobBudgetClocks(t *testing.T) {
	fakeRoomClock(t)
	old := wallNow
	t.Cleanup(func() { wallNow = old })
	var step time.Duration // how far the wall clock is from the monotonic one
	wallNow = func() time.Time { return clockNow().Add(step) }

	b := newJobBudget(clockNow(), time.Hour)
	start := b.now()
	_ = clockSleep(context.Background(), 10*time.Minute)
	for _, tc := range []struct{ step, left time.Duration }{{0, 50 * time.Minute}, {-5 * time.Hour, 50 * time.Minute}, {30 * time.Minute, 20 * time.Minute}, {2 * time.Hour, -70 * time.Minute}} {
		step = tc.step
		if got := b.left(); got != tc.left || b.now().Sub(start) != time.Hour-tc.left {
			t.Errorf("wall clock %v off: %v left, at %v, want %v left", tc.step, got, b.now().Sub(start), tc.left)
		}
	}

	step = 11 * time.Minute
	if o := (boxJobOptions{budget: b}); o.followLeft(time.Now().Add(2*time.Hour)) != 38*time.Minute {
		t.Errorf("a command is followed for %v", o.followLeft(time.Now().Add(2*time.Hour)))
	}
	// A hold this machine slept through is over when it wakes.
	roomSleep = nil
	wallNow = func() time.Time { step += 11 * time.Minute; return clockNow().Add(step) }
	began := time.Now()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := b.sleep(ctx, 10*time.Minute); err != nil || time.Since(began) > 10*time.Second {
		t.Errorf("a hold slept through: %v after %v", err, time.Since(began))
	}
}

// Only a refusal that names no machine of the pool, and is no wait for room,
// takes a rerun; an answer that may have made a box never does.
func TestAwayNow(t *testing.T) {
	gone := api.Errorf(api.CodeNotFound, "no run target a").WithData(computeapi.TargetNotListed{Name: "a"})
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"no machine fits", &computeclient.NoTarget{Err: api.Errorf(api.CodeUnavailable, "none")}, true},
		{"a named machine not listed", fmt.Errorf("place: %w", gone), true},
		{"full", &computeclient.NoTarget{Err: noRoomOn("a")}, false},
		{"no answer", api.Errorf(api.CodeUnavailable, "the machine does not answer"), false},
		{"no error", nil, false},
	} {
		if got := awayNow(tc.err); got != tc.want {
			t.Errorf("%s: %t", tc.name, got)
		}
	}
}
