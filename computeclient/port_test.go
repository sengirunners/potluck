package computeclient

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/protocol"
)

// A daemon that has no port stream for the sandbox says not_implemented (a
// sandbox another machine serves, a driver without the verb) or not_found (a
// daemon from before the route): the connection is then one of port calls.
// Any other refusal is the answer, and no port call is made after it.
func TestDialRunTargetPortFallsBackToPortCalls(t *testing.T) {
	for _, tc := range []struct {
		code  string
		calls bool
	}{
		{api.CodeNotImplemented, true},
		{api.CodeNotFound, true},
		{api.CodeUnavailable, false},
		{api.CodeForbidden, false},
		{api.CodeBadRequest, false},
	} {
		t.Run(tc.code, func(t *testing.T) {
			var ops []string
			daemon := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				api.SetHeader(w.Header(), api.HeaderProtocol, api.WireProtocol)
				switch r.Method + " " + r.URL.Path {
				case "GET /v0/run_targets/box/handles/h1/port/8080":
					if r.Header.Get("Upgrade") != "potluck-port-stream" {
						t.Errorf("the stream was asked for with Upgrade %q", r.Header.Get("Upgrade"))
					}
					api.WriteError(w, api.Errorf(tc.code, "no stream"))
				case "POST /v0/run_targets/box/handles/h1/port":
					var req protocol.PortRequest
					_ = json.NewDecoder(r.Body).Decode(&req)
					ops = append(ops, req.Op)
					if req.Op == "open" && req.Port != 8080 {
						t.Errorf("port call opened port %d", req.Port)
					}
					api.WriteJSON(w, 200, protocol.PortResult{Stream: "s1"})
				default:
					t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
					api.WriteError(w, api.Errorf(api.CodeInternal, "unexpected"))
				}
			})
			c, err := DialRunTargetPort(context.Background(), client.WithHandler(daemon), "box", "h1", 8080)
			if !tc.calls {
				if !api.IsCode(err, tc.code) || len(ops) != 0 {
					t.Fatalf("dial: %v, port calls %v; want the daemon's %s and no port call", err, ops, tc.code)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			c.Close()
			if len(ops) == 0 || ops[0] != "open" {
				t.Fatalf("port calls %v, want an open first", ops)
			}
		})
	}
}
