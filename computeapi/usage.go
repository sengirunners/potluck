package computeapi

// BoxUsage is one ended box's usage row (GET /v0/usage; SPEC 20 "Boxes").
// RequestID is the box's request id as its handle has it (a tag of the
// actor, a dash, the request id the box was acquired with), in the caller's
// own rows only (another actor's row has none), so a client that chose it
// can tell which of its requests a row is.
// BillableMinutes is ceil(min(lease, driver minutes)); Billed is false for a
// reclaimed or lost box. No price: the team pool is free (12.5.8 adds rates).
type BoxUsage struct {
	Handle          string   `json:"handle"`
	Target          string   `json:"target"`
	Area            string   `json:"area,omitempty"`
	Actor           string   `json:"actor"`
	RequestID       string   `json:"request_id,omitempty"`
	Size            string   `json:"size,omitempty"`
	ImageDigest     string   `json:"image_digest,omitempty"`
	EndState        string   `json:"end_state"`
	Acquired        string   `json:"acquired,omitempty"`
	Ended           string   `json:"ended"`
	LeaseS          int      `json:"lease_s"`
	DriverUnit      string   `json:"driver_unit,omitempty"`
	DriverAmount    *float64 `json:"driver_amount,omitempty"`
	BillableMinutes int      `json:"billable_minutes"`
	Billed          bool     `json:"billed"`
}

// UsageList is GET /v0/usage: the newest 1000 rows the caller may read that
// ended at or after since and before until (each optional).
// BilledMinutes counts every billed row that matches, not only those listed;
// Truncated says more rows matched than were listed. Actor is in a list
// asked with mine: the caller's address as the daemon that keeps the rows
// records it, whose boxes' rows the list is and no other's. A daemon that
// sends none there does not read mine.
type UsageList struct {
	Project       string     `json:"project"`
	Boxes         []BoxUsage `json:"boxes"`
	BilledMinutes int        `json:"billed_minutes"`
	Truncated     bool       `json:"truncated,omitempty"`
	Actor         string     `json:"actor,omitempty"`
}

// AreaMinuteLimit caps the sandbox minutes one area of a project may use per
// calendar period (UTC): once its billed minutes for the period, counting its
// live sandboxes so far, reach Minutes, a new sandbox there is refused. A
// sandbox already running is not stopped. Kept in project.toml as
// [[box_minutes]] (the usage module's section).
type AreaMinuteLimit struct {
	Area    string `json:"area"`
	Minutes int    `json:"minutes"`
	Period  string `json:"period"` // day | week | month
}

// AreaMinuteLimits is GET /v0/usage/limits: the project's per-area limits.
type AreaMinuteLimits struct {
	Project string            `json:"project"`
	Limits  []AreaMinuteLimit `json:"limits"`
}

// SetAreaMinuteLimitRequest is PUT /v0/usage/limits/{area}; Minutes 0
// removes the area's limit.
type SetAreaMinuteLimitRequest struct {
	Minutes int    `json:"minutes"`
	Period  string `json:"period,omitempty"` // day | week | month; default month
}
