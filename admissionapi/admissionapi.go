// Package admissionapi is the lease contract between Potluck and a host's
// admission controller: the wire types, the paths and what each status
// means. A host that runs other work beside Potluck (a CI pool, its owner's
// jobs) may name a controller Potluck must ask for room before every box.
// The contract is generic, JSON over HTTP, and nothing in it names a host.
// The client is vmhost/admission.go. Package admitd is a controller; another
// may be written in any language.
//
//	POST   <url>/leases              LeaseRequest {"vcpu", "memory_mib", "holder", "ttl_s"}
//	       201 (or 200 for a repeat of the same holder) Grant {"lease", "expires_at"}
//	       409 Refusal {"reason", "retry_s"}: no room now; the acquire answers unavailable with both
//	POST   <url>/leases/{lease}/renew RenewRequest {"ttl_s"}
//	       200 Renewal {"expires_at"}; 404 or 410: the controller wants the room back, and
//	       Potluck ends the box as reclaimed (never billed)
//	DELETE <url>/leases/{lease}      204, or 404 when it is gone already: both fine
//
// Any other status is a failed call, not an answer about room. Times are RFC
// 3339. When the client has a token, every call carries "Authorization:
// Bearer <token>".
//
// A lease is short, and its holder renews it well inside its TTL, so a dead
// holder frees its room within one TTL. A lease whose renewals fail until it
// lapses ends the box too: Potluck never runs on room the controller may have
// handed on.
package admissionapi

import (
	"net/http"
	"net/url"
	"time"
)

// LeasesPath is where a lease is asked for (POST), under the controller's
// base URL.
const LeasesPath = "/leases"

// LeasePath is one lease's path, to give it back (DELETE).
func LeasePath(lease string) string { return LeasesPath + "/" + url.PathEscape(lease) }

// RenewPath is where one lease is renewed (POST).
func RenewPath(lease string) string { return LeasePath(lease) + "/renew" }

// LeaseRequest asks for room for one box.
type LeaseRequest struct {
	// Holder is "zm:<target>/<run>" (the prefix is kept from an older name
	// of the program), unique per run, so a retried request answers the same
	// lease.
	Holder    string `json:"holder"`
	MemoryMiB int    `json:"memory_mib"`
	TTLS      int    `json:"ttl_s"`
	VCPU      int    `json:"vcpu"`
}

// Grant is a lease: room held until ExpiresAt.
type Grant struct {
	Lease     string    `json:"lease"`
	ExpiresAt time.Time `json:"expires_at"`
}

// Refusal is why there is no room now, and in how many seconds to ask again
// (0: the controller did not say).
type Refusal struct {
	Reason string `json:"reason"`
	RetryS int    `json:"retry_s"`
}

// RenewRequest extends a lease to TTLS seconds from now.
type RenewRequest struct {
	TTLS int `json:"ttl_s"`
}

// Renewal is a renewed lease's new end.
type Renewal struct {
	ExpiresAt time.Time `json:"expires_at"`
}

// Granted is whether a lease request's status grants one: 201 for a new
// lease, 200 for the one its holder has already.
func Granted(status int) bool {
	return status == http.StatusCreated || status == http.StatusOK
}

// NoRoom is whether a lease request's status is a Refusal.
func NoRoom(status int) bool { return status == http.StatusConflict }

// Renewed is whether a renewal's status extends the lease.
func Renewed(status int) bool { return status == http.StatusOK }

// Gone is whether a renewal's status says the lease is no more: unknown
// (404), or wanted back (410). Its holder must stop using the room.
func Gone(status int) bool {
	return status == http.StatusNotFound || status == http.StatusGone
}

// Released is whether a DELETE's status leaves the lease given back, by this
// call or before it.
func Released(status int) bool {
	return status == http.StatusNoContent || status == http.StatusOK || Gone(status)
}
