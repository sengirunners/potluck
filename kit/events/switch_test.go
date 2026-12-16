package events

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/sengirunners/potluck/internal/parked"
	"github.com/sengirunners/potluck/kit/ids"
	"github.com/sengirunners/potluck/kit/store"
)

// A solo publish and the project's switch to the team pool never overlap.
// If a publish picked the solo pool and the switch then ran, the publish
// (bus lock held, waiting for the file's write lock on the solo pool) and a
// TeamTx on the new writer (write lock held, waiting for the bus lock) each
// held what the other needed until the solo busy timeout failed the publish
// 5 s later. Here a publish has picked its pool and waits for the bus lock
// (the test holds it) while the project switches: the switch must wait for
// the publish to finish.
func TestSoloPublishAndSwitchToTeamExclusive(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	p := ids.New()
	if _, err := st.CreateProject(ctx, p); err != nil {
		t.Fatal(err)
	}
	bus, err := New(ctx, st, "mini")
	if err != nil {
		t.Fatal(err)
	}

	bus.mu.Lock()
	locked := true
	defer func() {
		if locked {
			bus.mu.Unlock()
		}
	}()
	type result struct {
		id  string
		err error
	}
	published := make(chan result, 1)
	go func() {
		e, err := bus.Publish(ctx, Input{Type: "dev.zm.test", Subject: "solo", Project: p})
		published <- result{e.ID, err}
	}()
	parked.Wait(t, "events.(*Bus).Publish", "sync.(*Mutex).Lock")

	switched := make(chan error, 1)
	go func() { switched <- st.SetTeam(ctx, p, true) }()
	select {
	case err := <-switched:
		t.Fatalf("SetTeam returned (err %v) while a solo publish had picked the solo pool", err)
	case <-time.After(300 * time.Millisecond):
	}
	bus.mu.Unlock()
	locked = false

	r := <-published
	if r.err != nil {
		t.Fatalf("solo publish: %v", r.err)
	}
	if err := <-switched; err != nil {
		t.Fatalf("SetTeam: %v", err)
	}
	if !st.IsTeam(p) {
		t.Fatal("project did not switch to the team pool")
	}
	var n int
	if err := st.Writer(p).QueryRowContext(ctx, `SELECT count(*) FROM events WHERE id = ?`, r.id).Scan(&n); err != nil || n != 1 {
		t.Fatalf("published event stored %d times (%v)", n, err)
	}
	if err := bus.TeamTx(ctx, p, func(_ *sql.Tx, emit func(Input)) error {
		emit(Input{Type: "dev.zm.test", Subject: "team"})
		return nil
	}, nil); err != nil {
		t.Fatalf("TeamTx after the switch: %v", err)
	}
}
