// SPDX-License-Identifier: MIT

package logguard

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
)

// faulty is a slog.Handler whose methods panic when told to.
type faulty struct {
	enabled, handle, report, attrs bool
	got                            *[]slog.Record
}

func (f faulty) Enabled(context.Context, slog.Level) bool {
	if f.enabled {
		panic("Enabled failed")
	}
	return true
}

func (f faulty) Handle(_ context.Context, r slog.Record) error {
	if f.report || (f.handle && r.Level != slog.LevelError) {
		panic("Handle failed")
	}
	*f.got = append(*f.got, r)
	return nil
}

func (f faulty) WithAttrs([]slog.Attr) slog.Handler {
	if f.attrs {
		panic("WithAttrs failed")
	}
	return f
}

func (f faulty) WithGroup(string) slog.Handler {
	if f.attrs {
		panic("WithGroup failed")
	}
	return f
}

// TestHandle: an entry whose Handle panics is lost and the failure is
// reported through the handler, with the value and the stack; when the
// report panics too it is lost, and the caller goes on in both cases.
func TestHandle(t *testing.T) {
	var got []slog.Record
	l := Logger(slog.New(faulty{handle: true, got: &got}), "canbus")
	l.Info("entry")
	if len(got) != 1 || got[0].Message != "canbus: log handler did not return normally" {
		t.Fatalf("records: %v", got)
	}
	attrs := map[string]string{}
	got[0].Attrs(func(a slog.Attr) bool { attrs[a.Key] = a.Value.String(); return true })
	if attrs["value"] != "Handle failed" || !strings.Contains(attrs["stack"], "goroutine ") {
		t.Errorf("report: %v", attrs)
	}
	err := l.Handler().Handle(context.Background(), slog.NewRecord(got[0].Time, slog.LevelInfo, "x", 0))
	if !errors.Is(err, ErrHandlerFailed) {
		t.Errorf("Handle: %v", err)
	}

	got = nil
	l = Logger(slog.New(faulty{report: true, got: &got}), "isotp")
	l.Info("entry")
	if len(got) != 0 {
		t.Errorf("records: %v", got)
	}
}

// TestEnabledAndAttrs: a panicking Enabled disables the entry; a
// panicking WithAttrs or WithGroup loses the attributes or the group and
// keeps the guard.
func TestEnabledAndAttrs(t *testing.T) {
	var got []slog.Record
	l := Logger(slog.New(faulty{enabled: true, got: &got}), "canbus")
	l.Info("entry")
	if len(got) != 0 {
		t.Errorf("records: %v", got)
	}
	g := Logger(slog.New(faulty{attrs: true, got: &got}), "canbus").Handler()
	if h := g.WithAttrs([]slog.Attr{slog.Int("k", 1)}); h != g {
		t.Errorf("WithAttrs: %T", h)
	}
	if h := g.WithGroup("g"); h != g {
		t.Errorf("WithGroup: %T", h)
	}
	ok := Logger(slog.New(faulty{got: &got}), "canbus").With("k", 1).WithGroup("g")
	if _, guarded := ok.Handler().(handler); !guarded {
		t.Errorf("a derived handler is not guarded: %T", ok.Handler())
	}
	if Logger(ok, "canbus") != ok {
		t.Error("a guarded logger was guarded again")
	}
	ok.Info("entry")
	if len(got) != 1 {
		t.Errorf("records: %v", got)
	}
}
