package runtarget

import (
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/authz"
)

func askFor(change func(*detachedAsk)) detachedAsk {
	scope := authz.All()
	a := detachedAsk{content: "x", project: "p", b: computeapi.RunTarget{Name: "a", Images: []string{"i"}}, node: "n",
		sub: authz.Subject{Address: "human:ana", TokenID: "t", Scope: scope, Cap: &authz.Cap{Project: "p"}}}
	if change != nil {
		change(&a)
	}
	return a
}

// TestDetachedPlaceIsTheCallersOwn: the place of a given-up job goes to the
// same ask alone, and to an attempt not given up before.
func TestDetachedPlaceIsTheCallersOwn(t *testing.T) {
	for name, x := range map[string]struct {
		change func(*detachedAsk)
		keeps  bool
	}{
		"the same":           {nil, true},
		"a later scope read": {func(a *detachedAsk) { a.sub.ScopeVersion = 9 }, true},
		"another content":    {func(a *detachedAsk) { a.content = "y" }, false},
		"another token":      {func(a *detachedAsk) { a.sub.TokenID = "u" }, false},
		"another session":    {func(a *detachedAsk) { a.sub.Session = "s" }, false},
		"another cap":        {func(a *detachedAsk) { a.sub.Cap = &authz.Cap{Project: "p", Limit: "l"} }, false},
		"fewer rights":       {func(a *detachedAsk) { a.sub.Scope = authz.Scope{} }, false},
		"another device":     {func(a *detachedAsk) { a.node = "m" }, false},
		"not the owner":      {func(a *detachedAsk) { a.owner = true }, false},
		"a changed binding":  {func(a *detachedAsk) { a.b.Images = []string{"j"} }, false},
	} {
		s := &Service{}
		j, one, _, _ := s.joinDetached("k", askFor(nil), "1")
		j.giveUp(one, false)
		got, two, fresh, err := s.joinDetached("k", askFor(x.change), "2")
		if err != nil || fresh == x.keeps || (got == j) != x.keeps || two == one {
			t.Errorf("%s: fresh %t, %v", name, fresh, err)
		}
		if _, err := j.begin(""); (err == nil) != x.keeps {
			t.Errorf("%s: the old job's turn: %v", name, err)
		}
		if !x.keeps {
			continue
		}
		if got.giveUp(two, false) || !got.giveUp(one, false) {
			t.Errorf("%s: given up once its row is being written, or the first turn stood again", name)
		}
	}
	s := &Service{}
	j, one, _, _ := s.joinDetached("k", askFor(nil), "1")
	if _, t2, _, _ := s.joinDetached("k", askFor(nil), "1b"); t2 != one || j.giveUp(one, true) {
		t.Error("one that joined has its own turn, or is left behind")
	}
	j.giveUp(one, false)
	for _, late := range []string{"1", "1b"} {
		if _, two, fresh, err := s.joinDetached("k", askFor(nil), late); two != nil || fresh || !notRecorded(err) {
			t.Errorf("attempt %s, given up and arriving again: %v", late, err)
		}
	}
}

func notRecorded(err error) bool { _, ok := computeapi.NotRecorded(err); return ok }

// TestDetachedPlaceRace: the worker's turn comes as its job is given up and
// asked again. Whoever wins, no ask is taken on by a worker that leaves
// without serving it, at most one row is written, under an attempt that was
// not given up, and a refusal answers its own attempt alone.
func TestDetachedPlaceRace(t *testing.T) {
	seen := map[string]int{}
	for i := 0; i < 20000; i++ {
		s := &Service{}
		ask := askFor(nil)
		refused := []string{"", "1", "2"}[i%3]
		j, one, _, _ := s.joinDetached("k", ask, "1")
		var row string
		var took error
		var wg sync.WaitGroup
		wg.Add(2)
		go func() { // the worker, its turn come
			defer wg.Done()
			if refused != "" && j.refusal(refused) {
				took = errHeld
			} else {
				row, took = j.begin(refused)
			}
			j.err, j.at = took, time.Now()
			s.leaveDetached("k", j)
		}()
		var got *detachedJob
		var two *detachedTurn
		var fresh, gone bool
		go func() {
			defer wg.Done()
			gone = j.giveUp(one, false)
			got, two, fresh, _ = s.joinDetached("k", ask, "2")
		}()
		wg.Wait()
		switch {
		case fresh: // the worker left, or had finished
			if row == "2" || took == nil && gone {
				t.Fatalf("%d: a second worker beside one that serves attempt 2: row %q, %v", i, row, took)
			}
			seen["left"]++
		case got != j || two == nil:
			t.Fatalf("%d: %v %v", i, got, two)
		case two == one: // joined attempt 1
			if gone || refused != "1" && row != "1" {
				t.Fatalf("%d: joined a turn that was given up: %q %v", i, row, took)
			}
			seen["joined"]++
		case refused == "2":
			if !errors.Is(took, errHeld) || row != "" {
				t.Fatalf("%d: the refused attempt, arrived again: row %q, %v", i, row, took)
			}
			seen["refusal"]++
		default:
			if took != nil || row != "2" || !gone {
				t.Fatalf("%d: taken on and not served: row %q, %v, given up %t", i, row, took, gone)
			}
			seen["kept"]++
		}
	}
	t.Log(fmt.Sprint(seen))
}

// TestDetachedRefusedTakesPlace: the attempt already refused arrives again,
// and is taken on after the worker found that refusal not to be its turn's:
// it is still answered by it, and no driver.
func TestDetachedRefusedTakesPlace(t *testing.T) {
	s := &Service{}
	j, one, _, _ := s.joinDetached("k", askFor(nil), "2")
	if j.refusal("1") {
		t.Fatal("another attempt's refusal")
	}
	j.giveUp(one, false)
	if got, _, _, err := s.joinDetached("k", askFor(nil), "1"); got != j || err != nil {
		t.Fatal(err)
	}
	if row, err := j.begin("1"); !errors.Is(err, errHeld) || row != "" {
		t.Errorf("%q %v", row, err)
	}
	if _, _, fresh, _ := s.joinDetached("k", askFor(nil), "3"); !fresh {
		t.Error("an ask taken on by a worker that is leaving")
	}
}
