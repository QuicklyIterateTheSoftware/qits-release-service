// Package shutdown tells the work a process's own shutdown cancelled from
// work that failed (qits-5238). The background loops run on the process's
// lifetime, so a SIGTERM cancels whatever pass is under way, and its error
// is the shutdown, not a fault: it is logged at INFO. A cancelled context
// while the process lives is something else, a client gone away, and stays
// an ERROR. The process's lifetime decides, never the context at hand.
package shutdown

import (
	"context"
	"errors"
	"log/slog"
)

// Stopping reports whether err is the shutdown's own: life has ended, and
// either the call's ctx has ended too or err is a cancellation. The first
// holds where a wrapper dropped the cancellation from err's chain. A nil
// life never ends; a nil ctx is not ended; a nil err is no failure.
func Stopping(life, ctx context.Context, err error) bool {
	if err == nil || life == nil || life.Err() == nil {
		return false
	}
	return (ctx != nil && ctx.Err() != nil) || errors.Is(err, context.Canceled)
}

// Log logs msg with args at ERROR, or at INFO with reason=shutdown when err
// is the shutdown's own (Stopping).
func Log(log *slog.Logger, life, ctx context.Context, err error, msg string, args ...any) {
	if Stopping(life, ctx, err) {
		log.Info(msg, append(args[:len(args):len(args)], "reason", "shutdown")...)
		return
	}
	log.Error(msg, args...)
}
