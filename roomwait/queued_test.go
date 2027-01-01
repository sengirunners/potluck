package roomwait_test

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
)

func queued() error {
	return api.Errorf(api.CodeUnavailable, "still queued and was given up").
		WithData(computeapi.AcquireRefused{Reason: computeapi.AcquireNotRecorded, On: "h"})
}

// An ask given up in its target's queue recorded nothing: it is asked again
// within the wait, first or after a no room, and the wait still ends at its
// bound, on Ctrl-C, and at once with --wait 0.
func TestWaitAsksAgainAfterTheQueue(t *testing.T) {
	for name, answers := range map[string][]error{
		"full, queued, granted":         {noRoom("h", "full", 30), queued(), nil},
		"queued, queued, full, granted": {queued(), queued(), noRoom("h", "full", 30), nil},
	} {
		c := &clock{t: time.Now()}
		var lines []string
		asks := 0
		err := c.wait(90*time.Minute, &lines).Do(context.Background(), func(context.Context) error { asks++; return answers[asks-1] })
		if err != nil || asks != len(answers) {
			t.Errorf("%s: %v after %d asks, lines %q", name, err, asks, lines)
		}
	}
	c := &clock{t: time.Now()}
	var lines []string
	asks := 0
	last := queued()
	err := c.wait(time.Minute, &lines).Do(context.Background(), func(context.Context) error { asks++; return last })
	if err != last || asks != 13 || !strings.HasPrefix(lines[len(lines)-1], "gave up waiting for room after 1m: h is busy") {
		t.Errorf("at the bound: %v after %d asks, %q", err, asks, lines)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c, asks = &clock{t: time.Now(), cancel: cancel, at: 1}, 0
	if err := c.wait(time.Hour, &lines).Do(ctx, func(context.Context) error { asks++; return last }); err != last || asks != 1 {
		t.Errorf("Ctrl-C: %v after %d asks", err, asks)
	}
	// Not waited on: --wait 0; a failure before the record that is no queue; an unknown outcome.
	for name, x := range map[string]struct {
		bound time.Duration
		err   error
	}{
		"--wait 0":  {0, last},
		"not begun": {time.Hour, api.Errorf(api.CodeInternal, "disk").WithData(computeapi.AcquireRefused{Reason: "not_begun"})},
		"unknown":   {time.Hour, errors.New("acquire k on h is unresolved")},
	} {
		c, asks = &clock{t: time.Now()}, 0
		if err := c.wait(x.bound, nil).Do(context.Background(), func(context.Context) error { asks++; return x.err }); err != x.err || asks != 1 || len(c.slept) != 0 {
			t.Errorf("%s: %v after %d asks", name, err, asks)
		}
	}
}

// Its place in the queue is lost if its turn comes while nobody asks, so an
// ask that waited there is followed by the next at once; one answered sooner
// by the next 5 seconds after it began, never faster.
func TestWaitAsksAtOnceAfterALongQueue(t *testing.T) {
	c := &clock{t: time.Now()}
	took := []time.Duration{time.Minute, 2 * time.Second, 5 * time.Second, 0, 0}
	asks := 0
	err := c.wait(90*time.Minute, new([]string)).Do(context.Background(), func(context.Context) error {
		c.t = c.t.Add(took[asks])
		if asks++; asks == len(took) {
			return nil
		}
		return queued()
	})
	if want := []time.Duration{0, 3 * time.Second, 0, 5 * time.Second}; err != nil || !slices.Equal(c.slept, want) {
		t.Errorf("%v, slept %v, want %v", err, c.slept, want)
	}
}
