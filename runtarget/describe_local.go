package runtarget

// Describing this machine's own bindings for a list (GET /v0/run_targets
// ?describe=1, and a pool view's PoolTargets): every driver is asked at
// once, so one slow driver costs a list its own wait, not the sum of all.
// A pool view bounds each describe (describeWithin); the bound is never put
// on the rest of the list, so the other machines' bindings, read from their
// adverts, are listed whatever a local driver does.

import (
	"context"
	"sync"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
)

// describeWithinKey carries PoolTargets' bound on each local describe.
type describeWithinKey struct{}

// withDescribeWithin bounds each local describe of a list under ctx by d.
func withDescribeWithin(ctx context.Context, d time.Duration) context.Context {
	return context.WithValue(ctx, describeWithinKey{}, d)
}

// described is one binding's describe: its answer, or why there is none.
type described struct {
	d   *computeapi.RunTargetDescribe
	err error
}

// describeLocal describes bs (this machine's own bindings) at once, each
// within the bound ctx carries (none: the driver's own limit), in bs's order.
func (s *Service) describeLocal(ctx context.Context, bs []computeapi.RunTarget) []described {
	within, _ := ctx.Value(describeWithinKey{}).(time.Duration)
	out := make([]described, len(bs))
	var wg sync.WaitGroup
	for i, b := range bs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			dctx, cancel := ctx, context.CancelFunc(func() {})
			if within > 0 {
				dctx, cancel = context.WithTimeout(ctx, within)
			}
			defer cancel()
			d, err := s.describeOf(dctx, b)
			if err != nil && dctx.Err() != nil && ctx.Err() == nil {
				err = errDescribeSlow(b, within)
			}
			out[i] = described{d: d, err: err}
		}()
	}
	wg.Wait()
	return out
}

// errDescribeSlow is a local describe that did not answer within the bound.
func errDescribeSlow(b computeapi.RunTarget, within time.Duration) error {
	return api.Errorf(api.CodeUnavailable, "potluck-driver-%s did not describe %s within %s", b.Driver, b.Name, within)
}
