package mcp

import (
	"context"
	"encoding/json"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/poolview"
)

// poolViewMax and poolViewDefault bound the sandboxes and the jobs one
// pool_view answer lists: what fits an agent's context, as the other tools'
// pages do.
const (
	poolViewDefault = 50
	poolViewMax     = 500
)

type poolViewIn struct {
	Limit int `json:"limit,omitempty" jsonschema:"most sandboxes and most jobs listed: default 50, max 500"`
}

// PoolTools adds pool_view to tb: the pool's machines, the sandboxes the
// caller may see and its GitHub jobs, in one read (poolview). The answer is
// the view's JSON with its sandboxes and jobs cut to limit (newest
// sandboxes, open jobs first: the view's own order); "cut" says how many of
// each were left out. The counts (job_counts) are the whole view's.
func PoolTools(tb *Toolbox) {
	add(tb, "pool_view", readOnly, true, func(ctx context.Context, c *client.Client, in poolViewIn) (any, error) {
		switch {
		case in.Limit < 0 || in.Limit > poolViewMax:
			return nil, api.Errorf(api.CodeBadRequest, "limit is 1 to %d", poolViewMax)
		case in.Limit == 0:
			in.Limit = poolViewDefault
		}
		var v poolview.View
		if err := c.Do(ctx, "GET", poolview.Path, nil, &v); err != nil {
			return nil, err
		}
		return cutView(v, in.Limit)
	})
}

// cutView is v as pool_view answers it: its sandboxes and jobs at most n
// each, and "cut" naming how many of each were left out.
func cutView(v poolview.View, n int) (map[string]json.RawMessage, error) {
	cut := map[string]int{}
	if len(v.Sandboxes) > n {
		cut["sandboxes"], v.Sandboxes = len(v.Sandboxes)-n, v.Sandboxes[:n]
	}
	if len(v.Jobs) > n {
		cut["jobs"], v.Jobs = len(v.Jobs)-n, v.Jobs[:n]
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil, err
	}
	var out map[string]json.RawMessage
	if err := json.Unmarshal(b, &out); err != nil {
		return nil, err
	}
	if len(cut) > 0 {
		if out["cut"], err = json.Marshal(cut); err != nil {
			return nil, err
		}
	}
	return out, nil
}
