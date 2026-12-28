package vmhost

import (
	"context"
	"errors"
	"time"
)

// AdmissionClient is the driver's own client of a host's admission
// controller, for admission_server_test.go: a test in this package cannot
// import admitd, which imports this package.
type AdmissionClient struct{ a *admission }

func NewAdmissionClient(url, tokenFile string, ttlS int) (AdmissionClient, error) {
	a, err := newAdmission(config{AdmissionURL: url, AdmissionTokenFile: tokenFile, AdmissionTTL: ttlS})
	return AdmissionClient{a}, err
}

// Take is one lease's id, or in noRoom why the controller has no room now.
func (c AdmissionClient) Take(ctx context.Context, vcpu, memoryMiB int, holder string) (lease, noRoomNow string, err error) {
	l, err := c.a.take(ctx, vcpu, memoryMiB, holder)
	var nr noRoom
	if errors.As(err, &nr) {
		return "", nr.reason, nil
	}
	return l.Lease, "", err
}

// Renew is false once the controller wants the room back or knows no such
// lease: the driver then ends the box.
func (c AdmissionClient) Renew(ctx context.Context, lease string) (kept bool, until time.Time, err error) {
	until, err = c.a.renew(ctx, lease)
	if errors.Is(err, errLeaseGone) {
		return false, time.Time{}, nil
	}
	return err == nil, until, err
}

func (c AdmissionClient) Release(ctx context.Context, lease string) error {
	return c.a.release(ctx, lease)
}
