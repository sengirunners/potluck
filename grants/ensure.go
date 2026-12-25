package grants

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"slices"
	"strings"

	"github.com/sengirunners/potluck/computeapi"
	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/config"
)

// sameJob is the row a job grant g (validated, its area set) is ensured as:
// found when a row of the same area, kind, name and job (repository in any
// case, workflow and ref exactly) matches g in everything else. A row of the
// same job that differs is a conflict naming it and what differs. Any other
// grant (not to a job) finds nothing: it is added every time.
func sameJob(ctx context.Context, q db, g computeapi.SecretGrant) (computeapi.SecretGrant, bool, error) {
	same, bad, err := jobRows(ctx, q, g)
	switch {
	case err != nil:
		return computeapi.SecretGrant{}, false, err
	case len(bad) > 0:
		// Every row of the same job must match for the add to answer one: a
		// second row that differs (an older duplicate, wider or narrower) is
		// a conflict, never hidden behind one that matches.
		return computeapi.SecretGrant{}, false, api.Errorf(api.CodeConflict,
			"grant %s is already this job's grant of this kind and name, and differs: %s", bad[0].Grant.ID, strings.Join(bad[0].Why, "; ")).
			WithHint("remove it first (`" + config.Command("secrets grant rm", bad[0].Grant.ID) + "`), or ask for it as it is")
	case same != nil:
		return *same, true, nil
	}
	return computeapi.SecretGrant{}, false, nil
}

// Differs is a stored job grant of the same job as one asked that differs
// from it, and what differs, in words naming no secret.
type Differs struct {
	Grant computeapi.SecretGrant
	Why   []string
}

// jobRows is the rows of the same job as job grant g (same area, kind and
// name, repository in any case, workflow, and ref exactly; a g that names no
// ref, PlanAnyRef's only, matches every ref): the first that is as g is, and
// every one that differs. A grant not to a job has none.
func jobRows(ctx context.Context, q db, g computeapi.SecretGrant) (*computeapi.SecretGrant, []Differs, error) {
	j := g.To.Job
	if j == nil {
		return nil, nil, nil
	}
	rows, _, err := load(ctx, q, `area=? AND kind=? AND name=?`, g.Area, g.Kind, g.Name)
	if err != nil {
		return nil, nil, err
	}
	var same *computeapi.SecretGrant
	var bad []Differs
	for i, r := range rows {
		o := r.To.Job
		if o == nil || !strings.EqualFold(o.Repo, j.Repo) || o.Workflow != j.Workflow || j.Ref != "" && o.Ref != j.Ref {
			continue
		}
		if d := differs(r, g); len(d) > 0 {
			bad = append(bad, Differs{Grant: r, Why: d})
		} else if same == nil {
			same = &rows[i]
		}
	}
	return same, bad, nil
}

// differs is what of have's (a stored row) is not as want's (a validated
// add), in words naming no secret.
func differs(have, want computeapi.SecretGrant) []string {
	var out []string
	// A row naming a job and an identity or role as well is not one a valid
	// add stores: corrupt, whatever else it says.
	if have.Corrupt || have.To.Identity != "" || have.To.IdentityID != "" || have.To.Role != "" {
		return []string{"the stored row is corrupt"}
	}
	if a, b := set(have.To.Job.Events), set(want.To.Job.Events); !slices.Equal(a, b) {
		out = append(out, "events "+list(a)+" there, "+list(b)+" asked")
	}
	if !sameJSON(have.Ceiling, want.Ceiling) {
		out = append(out, "ceiling "+string(have.Ceiling)+" there, "+string(want.Ceiling)+" asked")
	}
	if have.HostClass != want.HostClass {
		out = append(out, "host_class "+have.HostClass+" there, "+want.HostClass+" asked")
	}
	if a, b := set(have.Scopes), set(want.Scopes); !slices.Equal(a, b) {
		out = append(out, "scopes "+list(a)+" there, "+list(b)+" asked")
	}
	if a, b := set(have.Targets), set(want.Targets); !slices.Equal(a, b) {
		out = append(out, "targets "+list(a)+" there, "+list(b)+" asked")
	}
	return out
}

// set is v sorted with repeats dropped (nil for none).
func set(v []string) []string {
	if len(v) == 0 {
		return nil
	}
	out := slices.Clone(v)
	slices.Sort(out)
	return slices.Compact(out)
}

func list(v []string) string {
	if len(v) == 0 {
		return "(none)"
	}
	return strings.Join(v, ",")
}

// sameJSON is whether a and b are the same JSON value (key order and space
// aside). Numbers compare as written (json.Number: no float rounding), and
// a value that does not decode, or has an object with a key twice, is never
// the same as anything.
func sameJSON(a, b json.RawMessage) bool {
	x, err := strictJSON(a)
	if err != nil {
		return false
	}
	y, err := strictJSON(b)
	if err != nil {
		return false
	}
	return reflect.DeepEqual(x, y)
}

// strictJSON decodes one JSON value with numbers kept as json.Number,
// refusing a duplicate object key and anything after the value.
func strictJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	v, err := strictValue(dec)
	if err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("more than one JSON value")
	}
	return v, nil
}

func strictValue(dec *json.Decoder) (any, error) {
	t, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t {
	case json.Delim('{'):
		m := map[string]any{}
		for dec.More() {
			kt, err := dec.Token()
			if err != nil {
				return nil, err
			}
			k, _ := kt.(string)
			if _, dup := m[k]; dup {
				return nil, errors.New("duplicate key " + k)
			}
			if m[k], err = strictValue(dec); err != nil {
				return nil, err
			}
		}
		_, err := dec.Token() // }
		return m, err
	case json.Delim('['):
		l := []any{}
		for dec.More() {
			v, err := strictValue(dec)
			if err != nil {
				return nil, err
			}
			l = append(l, v)
		}
		_, err := dec.Token() // ]
		return l, err
	}
	return t, nil
}
