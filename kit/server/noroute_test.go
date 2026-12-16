package server_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/client"
	"github.com/sengirunners/potluck/kit/config"
	. "github.com/sengirunners/potluck/kit/server"
	"github.com/sengirunners/potluck/kit/teamlink"
	"github.com/sengirunners/potluck/wiring"
)

// A caller of a route the daemon does not have says the authority is older;
// a missing object on a route it has stays that answer.
func TestMissingRouteNamesAnOlderAuthority(t *testing.T) {
	cfg, err := config.LoadFrom(shortHome(t))
	if err != nil {
		t.Fatal(err)
	}
	cfg.Human, cfg.Machine = "ana", "mini"
	ctx, cancel := context.WithCancel(context.Background())
	dm, err := New(ctx, cfg, nil, wiring.Kit)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- dm.Serve(ctx) }()
	defer func() { cancel(); <-done }()
	c := client.NewUnix(cfg.SocketPath())
	if err := c.WaitReady(ctx, 5*time.Second); err != nil {
		t.Fatal(err)
	}
	x := &teamlink.Remote{}
	missing := c.Do(ctx, http.MethodPost, "/v0/no-such-route", nil, nil)
	// The mark itself, not the text fallback older daemons are known by.
	var me *api.Error
	if !errors.As(missing, &me) || !strings.Contains(string(me.Data), `"no_route":true`) {
		t.Fatalf("a missing route does not carry no_route in its data: %v", missing)
	}
	if err := teamlink.OlderFor(missing, x, "this"); !api.IsCode(err, api.CodeUnavailable) {
		t.Fatalf("missing route: %v (from %v)", err, missing)
	}
	object := c.Do(ctx, http.MethodGet, "/v0/projects/nope", nil, nil)
	if err := teamlink.OlderFor(object, x, "this"); !api.IsCode(err, api.CodeNotFound) {
		t.Fatalf("missing project: %v", err)
	}
	// What a daemon from before the mark answers.
	old := api.Errorf(api.CodeNotFound, "no route GET /v0/x").WithHint("see API.md")
	if err := teamlink.OlderFor(old, x, "this"); !api.IsCode(err, api.CodeUnavailable) {
		t.Fatalf("unmarked answer: %v", err)
	}
}
