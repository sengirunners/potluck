package computeclient

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
)

// Usage is GET /v0/usage: ended boxes' usage rows the caller may read,
// newest first; since and until (RFC 3339; "" for no bound) keep rows that
// ended at or after since and before until. A daemon of a build that does
// not read until answers with rows that ended at or after it: that answer
// is refused, never given as the span asked for.
func Usage(ctx context.Context, c *client.Client, since, until string) (computeapi.UsageList, error) {
	return usage(ctx, c, since, until, false)
}

// OwnUsage is Usage of the boxes the caller's own address acquired
// (?mine=1): the answer's Actor is that address. A daemon of a build that
// does not read mine lists everyone's and names no address: that answer is
// refused.
func OwnUsage(ctx context.Context, c *client.Client, since, until string) (computeapi.UsageList, error) {
	return usage(ctx, c, since, until, true)
}

func usage(ctx context.Context, c *client.Client, since, until string, mine bool) (computeapi.UsageList, error) {
	q := url.Values{}
	if mine {
		q.Set("mine", "1")
	}
	if since != "" {
		q.Set("since", since)
	}
	if until != "" {
		q.Set("until", until)
	}
	p := "/v0/usage"
	if len(q) > 0 {
		p += "?" + q.Encode()
	}
	var l computeapi.UsageList
	if err := c.Do(ctx, http.MethodGet, p, nil, &l); err != nil {
		return computeapi.UsageList{}, err
	}
	if mine && l.Actor == "" {
		return computeapi.UsageList{}, api.Errorf(api.CodeUnavailable, "the daemon's usage record does not say whose boxes it listed: its build is older than this client's")
	}
	if until != "" {
		end, _ := time.Parse(time.RFC3339Nano, until) // an until that is no time: no row ended before it
		for _, u := range l.Boxes {
			if at, _ := time.Parse(time.RFC3339Nano, u.Ended); !at.Before(end) {
				return computeapi.UsageList{}, api.Errorf(api.CodeUnavailable, "the daemon's usage record gave a row that ended at %q, not before %q as asked: its build is older than this client's", u.Ended, until)
			}
		}
	}
	return l, nil
}

// AreaMinuteLimits is GET /v0/usage/limits: the project's per-area sandbox
// minute limits.
func AreaMinuteLimits(ctx context.Context, c *client.Client) (computeapi.AreaMinuteLimits, error) {
	var l computeapi.AreaMinuteLimits
	return l, c.Do(ctx, http.MethodGet, "/v0/usage/limits", nil, &l)
}

// SetAreaMinuteLimit is PUT /v0/usage/limits/{area} (a whole-project owner
// or admin): minutes 0 removes the limit.
func SetAreaMinuteLimit(ctx context.Context, c *client.Client, area string, req computeapi.SetAreaMinuteLimitRequest) (computeapi.AreaMinuteLimits, error) {
	var l computeapi.AreaMinuteLimits
	return l, c.Do(ctx, http.MethodPut, "/v0/usage/limits/"+url.PathEscape(area), req, &l)
}
