// SPDX-License-Identifier: MIT

// Package logguard keeps an application's slog.Handler from ending the
// goroutine of the library that logs through it. The bus reader, the
// ISO-TP receiver and the callers of Send log through the handler the
// application configured; a handler that panics would end the process
// there.
//
// A panic in the handler is recovered where the library called it: the
// entry is lost, the failure is reported once more through the handler,
// and the caller goes on. A runtime.Goexit cannot be stopped where it
// happens; the goroutines of the library that log contain it themselves
// (the bus reader and the ISO-TP receiver go on on a new goroutine).
package logguard

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"time"
)

// ErrHandlerFailed is returned by Handle when the handler did not return
// normally.
var ErrHandlerFailed = errors.New("log handler did not return normally")

// Logger returns l with its handler guarded; prefix names the library in
// the report of a failed handler ("canbus", "isotp"). A logger already
// guarded is returned as it is.
func Logger(l *slog.Logger, prefix string) *slog.Logger {
	if _, ok := l.Handler().(handler); ok {
		return l
	}
	return slog.New(handler{h: l.Handler(), msg: prefix + ": " + ErrHandlerFailed.Error()})
}

// handler stops the calls of h that panic.
type handler struct {
	h   slog.Handler
	msg string // the message of the report of a failed Handle
}

// Enabled is false when the handler's Enabled panics.
func (g handler) Enabled(ctx context.Context, level slog.Level) (on bool) {
	defer func() {
		if recover() != nil {
			on = false
		}
	}()
	return g.h.Enabled(ctx, level)
}

// Handle loses an entry whose handler panics and reports the failure
// through the handler, once.
func (g handler) Handle(ctx context.Context, r slog.Record) (err error) {
	defer func() {
		if v := recover(); v != nil {
			err = g.failed(ctx, v)
		}
	}()
	return g.h.Handle(ctx, r)
}

// failed reports a Handle that panicked with v through the handler
// itself; when that panics too, the report is lost.
func (g handler) failed(ctx context.Context, v any) error {
	r := slog.NewRecord(time.Now(), slog.LevelError, g.msg, 0)
	r.AddAttrs(slog.String("callback", "slog.Handler.Handle"), slog.String("value", fmt.Sprint(v)), slog.String("stack", string(debug.Stack())))
	func() {
		defer func() { _ = recover() }()
		_ = g.h.Handle(ctx, r)
	}()
	return fmt.Errorf("%w: %v", ErrHandlerFailed, v)
}

// WithAttrs keeps the handler as it is when its WithAttrs panics: the
// attributes are lost.
func (g handler) WithAttrs(attrs []slog.Attr) (h slog.Handler) {
	defer func() {
		if recover() != nil {
			h = g
		}
	}()
	return handler{h: g.h.WithAttrs(attrs), msg: g.msg}
}

// WithGroup keeps the handler as it is when its WithGroup panics: the
// group is lost.
func (g handler) WithGroup(name string) (h slog.Handler) {
	defer func() {
		if recover() != nil {
			h = g
		}
	}()
	return handler{h: g.h.WithGroup(name), msg: g.msg}
}
