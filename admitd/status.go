package admitd

import (
	"time"

	"github.com/sengirunners/potluck/hostguard"
)

// Status is what a controller knows and last said, for a person or a
// monitor. It holds no token.
type Status struct {
	At     time.Time    `json:"at"`
	Host   Amount       `json:"host"`
	Config ConfigStatus `json:"config"`
	// Unsaved is why the lease file does not save; no new lease is granted
	// meanwhile.
	Unsaved string `json:"lease_file_error,omitempty"`
	// LookedAt is when the host was last looked at; left out before the
	// first look, when no lease is granted.
	LookedAt time.Time      `json:"looked_at,omitzero"`
	Guards   []GuardStatus  `json:"guards"`
	Boxes    BoxesStatus    `json:"boxes"`
	Leases   []LeaseStatus  `json:"leases"` // oldest first
	Tenants  []TenantStatus `json:"tenants"`
	// CooldownS is how long the wait after a guard took a lease back still
	// is, if every guard stays open.
	CooldownS int `json:"cooldown_s"`
	// LastRefusal is since this controller started; left out for none.
	LastRefusal *Refusal `json:"last_refusal,omitempty"`
}

// ConfigStatus is the config in effect.
type ConfigStatus struct {
	File      string    `json:"file"`
	SHA256    string    `json:"sha256"` // of the file's bytes when it was read
	AppliedAt time.Time `json:"applied_at"`
	// Error is why the files as they are now are not in effect; no new lease
	// is granted meanwhile.
	Error string `json:"error,omitempty"`
}

// GuardStatus is a guard at the last look.
type GuardStatus struct {
	Guard   hostguard.Name `json:"guard"`
	State   string         `json:"state"`             // hostguard.State's word
	Reading *float64       `json:"reading,omitempty"` // left out when there is none
	Close   float64        `json:"close"`
	Reopen  float64        `json:"reopen"`
	Error   string         `json:"error,omitempty"`   // why it is not known whether it is open
	Ignored bool           `json:"ignored,omitempty"` // over its limit, on a host not busy enough for it to count
}

// BoxesStatus is what the boxes hold and may hold.
type BoxesStatus struct {
	BoxesRoom
	Share  Amount `json:"share"`
	Listed int    `json:"listed"` // boxes in the last listing
}

// LeaseStatus is one lease.
type LeaseStatus struct {
	Lease  string `json:"lease"`
	Holder string `json:"holder"`
	Amount
	GrantedAt    time.Time `json:"granted_at"`
	ExpiresAt    time.Time `json:"expires_at"`
	WantedBackAt time.Time `json:"wanted_back_at,omitzero"`
	WantedFor    string    `json:"wanted_for,omitempty"`
}

// TenantStatus is a tenant and its last statement; without one StatedAt is
// left out and every amount is 0.
type TenantStatus struct {
	Name        string    `json:"name"`
	StatedAt    time.Time `json:"stated_at,omitzero"`
	Fresh       bool      `json:"fresh"` // whether leases may be granted on it still
	Held        Amount    `json:"held"`
	Need        Amount    `json:"need"`
	Spare       Amount    `json:"spare"`
	Room        Amount    `json:"room"`
	GrowMiB     int       `json:"grow_mib"`
	Pause       string    `json:"pause,omitempty"`
	PausedSince time.Time `json:"paused_since,omitzero"`
}

// Refusal is a request for a lease that was refused.
type Refusal struct {
	At     time.Time `json:"at"`
	Holder string    `json:"holder"`
	Amount
	Status int    `json:"status"`
	Reason string `json:"reason"`
	RetryS int    `json:"retry_s"`
}

// Status is the controller now.
func (c *Controller) Status() Status {
	c.mu.Lock()
	defer c.mu.Unlock()
	now, cfg := c.now(), c.core.Config
	s := Status{At: now, Host: c.core.Machine, LookedAt: c.view.At, LastRefusal: c.refusal,
		Config: ConfigStatus{File: c.opts.ConfigFile, SHA256: c.files.sha256, AppliedAt: c.applied, Error: message(c.badConfig)},
		Guards: []GuardStatus{}, Leases: []LeaseStatus{}, Tenants: []TenantStatus{}, Unsaved: message(c.unsaved),
		Boxes:     BoxesStatus{BoxesRoom: c.boxesRoom(), Share: cfg.Boxes.share(c.core.Machine), Listed: len(c.view.Usage.Boxes)},
		CooldownS: seconds(c.core.cooldownLeft(c.state, now))}
	for _, g := range c.view.Guards {
		x := GuardStatus{Guard: g.Guard, State: g.State.String(), Close: g.Limit.Close, Reopen: g.Limit.Reopen, Error: message(g.Err), Ignored: g.Ignored}
		if v, err := g.Reading.Value(); err == nil {
			x.Reading = &v
		}
		s.Guards = append(s.Guards, x)
	}
	for _, l := range c.state.oldest() {
		s.Leases = append(s.Leases, LeaseStatus{Lease: l.ID, Holder: l.Holder, Amount: l.size(), GrantedAt: l.Granted.Time,
			ExpiresAt: l.Expires.Time, WantedBackAt: l.WantedBack.Time, WantedFor: l.WantedFor})
	}
	for _, t := range cfg.Tenants {
		x := c.statement[t.Name]
		s.Tenants = append(s.Tenants, TenantStatus{Name: t.Name, StatedAt: x.At, Fresh: fresh(x.At, now, t.MaxAge),
			Held: x.Held, Need: x.Need, Spare: x.Spare, Room: x.Room, GrowMiB: x.GrowMiB, Pause: x.Pause, PausedSince: x.PausedSince})
	}
	return s
}

func message(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
