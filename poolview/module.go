package poolview

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
	"github.com/sengirunners/potluck/kit/core"
	"github.com/sengirunners/potluck/kit/teamlink"
	"github.com/sengirunners/potluck/runtarget/rt"
)

// Path is the view's route: GET with ?format= one of Formats (default json).
const Path = "/v0/pool/view"

// DescribeWithin bounds each driver's describe of one of the pool machine's
// own bindings for one view (they are asked at once): a driver slower than
// this shows its boxes as not known. Another machine's bindings are read
// from its last advert, never asked and never bounded by this, so a machine
// that is away costs nothing and holds nothing up, and one slow local
// driver never makes a machine that is up read as down.
const DescribeWithin = 5 * time.Second

// JobsFunc answers project's (a ULID) jobs as sub may read them. A pool
// whose jobs it cannot tell (no broker for it here, or none sub may read)
// answers a nil set and one line saying why, as View.Unknown shows it.
type JobsFunc func(ctx context.Context, sub *authz.Subject, project string, now time.Time) (*JobSet, string, error)

const jobsService = "poolview.jobs"

// ProvideJobs makes f the view's source of jobs (the runner broker's New).
func ProvideJobs(d *core.Deps, f JobsFunc) { d.Provide(jobsService, f) }

func jobsFrom(d *core.Deps) JobsFunc {
	f, _ := d.Service(jobsService).(JobsFunc)
	return f
}

// Module serves the view.
type Module struct {
	d *core.Deps
	// Now and DescribeWithin are the clock and the describe bound (tests
	// change them).
	Now            func() time.Time
	DescribeWithin time.Duration
}

// New makes the module and registers its route's row for teamlink's proxy:
// a member's machine sends a read of a pool it joined to the pool's machine,
// which answers from its own services.
func New(d *core.Deps) *Module {
	if link := teamlink.From(d); link != nil {
		link.RegisterRoutes("poolview", RelayRoutes()...)
	}
	return &Module{d: d, Now: time.Now, DescribeWithin: DescribeWithin}
}

// RelayRoutes are the view's rows for teamlink's proxy.
func RelayRoutes() []teamlink.RouteRule {
	return []teamlink.RouteRule{{Pattern: "GET " + Path, Kind: teamlink.KindWrite, Hedge: teamlink.Once,
		Why: "the pool machine's own bindings are described by their drivers: a hedge doubles that work"}}
}

// Routes: GET /v0/pool/view.
func (m *Module) Routes(r *core.Router) {
	r = r.For("poolview")
	r.HandleFunc("GET "+Path, core.Authed, "read on the resolved project: its machines; the live sandboxes the caller may list (their own, or every one for the machine's owner and an owner or admin of the whole project); jobs of links in the caller's readable areas; ?format=json|prometheus", m.serve)
}

func (m *Module) serve(w http.ResponseWriter, r *http.Request) {
	f, ok := FormatNamed(r.URL.Query().Get("format"))
	if !ok {
		api.WriteError(w, api.Errorf(api.CodeBadRequest, "format is one of %s", FormatNames()))
		return
	}
	v, err := m.Read(r.Context())
	if err != nil {
		api.WriteError(w, err)
		return
	}
	b, err := f.Write(v)
	if err != nil {
		api.WriteError(w, err)
		return
	}
	w.Header().Set("Content-Type", f.ContentType)
	_, _ = w.Write(b)
}

// Read is the view of the project ctx resolves, as ctx's subject may see
// it. Each part comes from its owner with the caller's rights; a part that
// cannot be read is named in Unknown and left out, never shown as empty.
func (m *Module) Read(ctx context.Context) (View, error) {
	t, err := m.d.WriteTarget(ctx, "", authz.Read)
	if err != nil {
		return View{}, err
	}
	sub, pid, now := core.SubjectOf(ctx), t.Project.ID, m.Now().UTC()
	in := Input{Pool: t.Project.Slug, Machine: m.d.Config.Machine, Now: now}
	if rts := rt.From(m.d); rts == nil {
		in.Unknown = append(in.Unknown, "machines: this daemon serves no run targets", "sandboxes: this daemon serves no run targets")
	} else {
		// Each local describe is bounded, never the list: the other
		// machines' bindings are read whatever a local driver does.
		l, err := rts.PoolTargets(ctx, sub, pid, m.DescribeWithin)
		if err != nil {
			in.Unknown = append(in.Unknown, "machines: "+m.errText(ctx, err))
		} else {
			in.Targets, in.Filling = nonNil(l.Targets), l.Filling
			if in.Hosts, err = rts.PoolHosts(ctx, sub, pid); err != nil {
				in.Unknown = append(in.Unknown, "hosts: "+m.errText(ctx, err))
			}
		}
		boxes, cut, err := rts.LiveBoxes(ctx, sub, pid)
		switch {
		case err != nil:
			in.Unknown = append(in.Unknown, "sandboxes: "+m.errText(ctx, err))
		default:
			in.Sandboxes = nonNil(boxes)
			if cut {
				in.Unknown = append(in.Unknown, "sandboxes: more are live than the view lists (the newest are listed)")
			}
		}
	}
	if f := jobsFrom(m.d); f == nil {
		in.Unknown = append(in.Unknown, "jobs: this daemon has no runner broker")
	} else {
		set, why, err := f(ctx, sub, pid, now)
		switch {
		case err != nil:
			in.Unknown = append(in.Unknown, "jobs: "+m.errText(ctx, err))
		case set == nil:
			in.Unknown = append(in.Unknown, "jobs: "+why)
		default:
			in.Jobs = set
		}
	}
	return Join(in), nil
}

// errText is err's message as the caller is shown it: core.DaemonFault's
// rule, so a daemon's own failure (SQL, a path, another project's name)
// reaches only the machine's owner on the socket.
func (m *Module) errText(ctx context.Context, err error) string {
	var e *api.Error
	if errors.As(m.d.DaemonFault(ctx, "pool view", err), &e) {
		return e.Message
	}
	return "internal error"
}

// nonNil is xs, empty rather than nil: a part that was read.
func nonNil[T any](xs []T) []T {
	if xs == nil {
		return []T{}
	}
	return xs
}
