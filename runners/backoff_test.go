package runners_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/kit/config"
	"github.com/sengirunners/potluck/runners"
)

// A job waiting for a box asks as often as a sandbox caller at first, never
// less often than doubling did, and never so often that a day of refusals
// reaches maxMints.
func TestWaitForABoxAsksByHowLongItWaited(t *testing.T) {
	f := newPoolFixture(t, func(*config.Runners) {}, box("a", "c1m2", "linux", "1", "full_retry_s", "30"))
	if w := f.link(t, inst, "good"); w.Code != http.StatusOK {
		t.Fatalf("link: %d %s", w.Code, w.Body)
	}
	f.svc.Retry, f.svc.WaitMax, f.svc.RefuseCool = 30*time.Second, 5*time.Minute, 2*time.Minute
	f.deliver(t, "workflow_job", jobEvent("queued", 8131, 151, "acme/app", true, "pool"))
	refused := func(n int) func() bool {
		return func() bool {
			j := f.jobs(t)[8131]
			return len(f.minted()) == n && j.State == "waiting" && strings.Contains(j.Why, "no box took it") && f.svc.Backing()
		}
	}
	eventually(t, "refused once", refused(1))
	for n := 2; n <= 8; n++ { // doubling would ask 4 times in these 4 min
		f.clock.advance(32 * time.Second)
		f.svc.Kick()
		eventually(t, "asked again after 32 s", refused(n))
	}

	tries := 0
	for waited := time.Duration(0); waited < 24*time.Hour; tries++ {
		waited += f.svc.RoomGap(waited)
	}
	if mints := tries * runners.PlaceMax; mints >= runners.MaxMints {
		t.Errorf("a day of refusals can mint %d runners, want under %d", mints, runners.MaxMints)
	}
	for _, c := range []struct {
		tries        int
		waited, want time.Duration
	}{{0, 0, 30 * time.Second}, {4, 5 * time.Minute, 30 * time.Second}, {9, time.Hour, 3 * time.Minute}, {99, 23 * time.Hour, 5 * time.Minute},
		{0, 2 * time.Hour, 30 * time.Second}, {1, time.Hour, time.Minute}} { // the last two waited for something else first
		if gap, err := f.svc.RoomTry(context.Background(), c.tries, c.waited); err != nil || gap != c.want {
			t.Errorf("try %d after %s: asks again in %s (%v), want %s", c.tries+1, c.waited, gap, err, c.want)
		}
	}
}

// One error after many waits for a box is retried within Retry: the backoff
// counts errors in a row, not the waits before them. Errors in a row double
// it and drop the delivery at the sixth.
func TestErrorAfterWaitsBacksOffByFailsNotTries(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	retry := 30 * time.Second
	f.svc.Retry, f.svc.WaitMax = retry, 5*time.Minute
	slack := 5 * time.Second // the fixture clock is the wall clock

	tries, fails := 0, 0
	for range 16 {
		n, gap, dropped, err := f.svc.SettleTry(ctx, "d1", tries, fails, true)
		if err != nil {
			t.Fatal(err)
		}
		if dropped || n != 0 || gap > 5*time.Minute+slack {
			t.Fatalf("wait %d: fails %d gap %s dropped %v, want fails 0 within WaitMax", tries+1, n, gap, dropped)
		}
		tries, fails = tries+1, n
	}
	for i := 1; i <= 6; i++ {
		n, gap, dropped, err := f.svc.SettleTry(ctx, "d1", tries, fails, false)
		if err != nil {
			t.Fatal(err)
		}
		if i == 6 {
			if !dropped || n != 6 {
				t.Fatalf("error %d: fails %d dropped %v, want dropped at 6", i, n, dropped)
			}
			break
		}
		want := retry << (i - 1)
		if dropped || n != i || gap > want+slack || gap < want-slack {
			t.Fatalf("error %d after %d tries: fails %d gap %s dropped %v, want fails %d gap %s", i, tries, n, gap, dropped, i, want)
		}
		tries, fails = tries+1, n
	}
}
