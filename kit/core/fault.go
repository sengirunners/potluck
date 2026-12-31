package core

import (
	"context"
	"errors"
	"log/slog"

	"github.com/sengirunners/potluck/kit/api"
	"github.com/sengirunners/potluck/kit/authz"
)

// MachineOwner reports whether ctx's caller is this machine's owner on its
// socket without a token.
func MachineOwner(ctx context.Context) bool {
	sub := SubjectOf(ctx)
	return IsLocal(ctx) && sub != nil && !sub.Remote && sub.Via == authz.ViaLocal
}

// DaemonFault is err as a route answers it. An *api.Error (errors.As) is
// said as it is. Any other error is this daemon's own failure (a database
// call, a queue): it is logged with its text (what says where; a caller
// that went away logs at Debug), the machine's owner on the socket, whose
// log that is, is answered the text too, and any other caller "internal
// error" alone: the text may name this machine's paths or other projects.
func (d *Deps) DaemonFault(ctx context.Context, what string, err error, attrs ...any) error {
	var e *api.Error
	if errors.As(err, &e) {
		return err
	}
	if d.Log != nil {
		level := slog.LevelError
		if ctx.Err() != nil {
			level = slog.LevelDebug
		}
		d.Log.Log(ctx, level, what+": internal error", append(attrs, "err", err)...)
	}
	if MachineOwner(ctx) {
		return api.Errorf(api.CodeInternal, "internal error: %v", err)
	}
	return api.Errorf(api.CodeInternal, "internal error")
}
