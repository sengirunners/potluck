package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/poolview"
)

// pool_view answers a page of the view, as the other tools do: its
// sandboxes and jobs cut to limit (50 by default), what was cut said, the
// counts the whole view's.
func TestPoolViewIsBounded(t *testing.T) {
	v := poolview.View{Version: 1, Pool: "p", Machines: []poolview.Machine{{Name: "m", Up: true, Boxes: []poolview.Box{}}},
		Sandboxes: []poolview.Sandbox{}, Jobs: []poolview.Job{}, JobCounts: &poolview.JobCounts{Queued: 120}}
	for i := range 120 {
		v.Sandboxes = append(v.Sandboxes, poolview.Sandbox{Handle: fmt.Sprintf("box:t/%d", i), Target: "t", Machine: "m", State: "running"})
		v.Jobs = append(v.Jobs, poolview.Job{ID: int64(i), Phase: poolview.JobQueued, Repo: "acme/app"})
	}
	c := client.WithHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		api.SetHeader(w.Header(), api.HeaderProtocol, api.WireProtocol)
		if r.URL.Path != poolview.Path {
			t.Errorf("path %s", r.URL.Path)
		}
		api.WriteJSON(w, http.StatusOK, v)
	}))
	cs := connect(t, func(context.Context) (*client.Client, error) { return c, nil })
	for _, tc := range []struct {
		args map[string]any
		n    int
		cut  string
	}{{map[string]any{}, 50, `{"jobs":70,"sandboxes":70}`}, {map[string]any{"limit": 200}, 120, ""}, {map[string]any{"limit": 7}, 7, `{"jobs":113,"sandboxes":113}`}} {
		r, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "pool_view", Arguments: tc.args})
		if err != nil || r.IsError {
			t.Fatalf("%v: %+v %v", tc.args, r, err)
		}
		text := r.Content[len(r.Content)-1].(*sdk.TextContent).Text
		var got struct {
			Sandboxes []poolview.Sandbox `json:"sandboxes"`
			Jobs      []poolview.Job     `json:"jobs"`
			Counts    poolview.JobCounts `json:"job_counts"`
			Cut       json.RawMessage    `json:"cut"`
		}
		if err := json.Unmarshal([]byte(text[strings.Index(text, "{"):]), &got); err != nil {
			t.Fatalf("%v: %v\n%s", tc.args, err, text)
		}
		cut := strings.Join(strings.Fields(string(got.Cut)), "")
		if len(got.Sandboxes) != tc.n || len(got.Jobs) != tc.n || got.Counts.Queued != 120 || cut != tc.cut {
			t.Errorf("%v: %d sandboxes, %d jobs, counts %+v, cut %s", tc.args, len(got.Sandboxes), len(got.Jobs), got.Counts, got.Cut)
		}
	}
	if r, err := cs.CallTool(context.Background(), &sdk.CallToolParams{Name: "pool_view", Arguments: map[string]any{"limit": 501}}); err != nil || !r.IsError {
		t.Errorf("a limit past 500: %+v %v", r, err)
	}
}
