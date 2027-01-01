package runtarget_test

import (
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/computeclient"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/ids"
)

// TestDetachedAttempt: a refused attempt that arrives again is answered its
// refusal, over a restart too; a new attempt asks the driver. Each answer
// names the attempt it is about.
func TestDetachedAttempt(t *testing.T) {
	r := detachedRig(t, "full")
	r.svc.SetDetachedWaits(20*time.Second, 30*time.Second) // a refusal is answered whole, however slow the driver starts
	c := r.member("ana")
	first := ids.New()
	if _, err := computeclient.StartDetachedAcquire(r.ctx, c, "a", first, detachedReq); !computeclient.MadeNothing(err) {
		t.Fatal(err)
	}
	r.restart()
	r.svc.SetDetachedWaits(20*time.Second, 30*time.Second)
	c = r.member("ana")
	p, err := computeclient.StartDetachedAcquire(r.ctx, c, "a", first, detachedReq)
	outcome(t, p, err, computeapi.AcquireOutcomeRefused)
	if p.Attempt != first || r.read(c, "a").Attempt != first {
		t.Errorf("%+v", p)
	}
	r.made(1, 0)
	second := ids.New()
	if _, err := computeclient.StartDetachedAcquire(r.ctx, c, "a", second, detachedReq); !computeclient.MadeNothing(err) {
		t.Fatal(err)
	}
	if got := r.read(c, "a").Attempt; got != second {
		t.Errorf("read names %q", got)
	}
	r.made(2, 0)
	for _, bad := range []string{"", `x",`, "a b"} {
		if _, err := computeclient.StartDetachedAcquire(r.ctx, c, "a", bad, detachedReq); !api.IsCode(err, api.CodeBadRequest) {
			t.Errorf("attempt %q: %v", bad, err)
		}
	}
	r.made(2, 0)
}

// TestDetachedQueuedRead: while an ask waits in the queue, a read says pending
// and names it, not the refusal on record, nor that it was never heard of.
func TestDetachedQueuedRead(t *testing.T) {
	r, c, other := refusedOnce(t, true)
	mine := ids.New()
	done := make(chan error, 1)
	go func() {
		_, err := computeclient.StartDetachedAcquire(r.ctx, c, "a", mine, detachedReq)
		done <- err
	}()
	fresh := detachedReq
	fresh.RequestID = "new"
	go func() { _, _ = computeclient.StartDetachedAcquire(r.ctx, c, "a", mine, fresh) }()
	time.Sleep(time.Second)
	for _, id := range []string{"k", "new"} {
		p, err := computeclient.RunTargetAcquireProgress(r.ctx, c, "a", id, "")
		outcome(t, p, err, computeapi.AcquireOutcomePending)
		if p.Attempt != mine {
			t.Errorf("%+v", p)
		}
	}
	r.made(2, 0)
	if err := <-other; err != nil {
		t.Error(err)
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
}
