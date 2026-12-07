// Package otherpkg makes Mock and context calls from a package other than the tests' own.
package otherpkg

import (
	"context"
	"time"

	"github.com/coder/quartz"
)

// NewMock calls quartz.NewMock from this package.
func NewMock(t quartz.TestingT) *quartz.Mock {
	return quartz.NewMock(t)
}

// WithDeadline calls clock.WithDeadline from this package, with a background parent.
func WithDeadline(clock quartz.Clock, d time.Time) (context.Context, context.CancelFunc) {
	return clock.WithDeadline(context.Background(), d)
}

// WithDeadlineUnder calls clock.WithDeadline(parent, d) from this package.
func WithDeadlineUnder(clock quartz.Clock, parent context.Context, d time.Time) (context.Context, context.CancelFunc) {
	return clock.WithDeadline(parent, d)
}

// ReadDeadline reads ctx's deadline from this package.
func ReadDeadline(ctx context.Context) (time.Time, bool) {
	return ctx.Deadline()
}

// DeadlineLogger is a quartz.Logger that reads the deadline of Context on every call.
type DeadlineLogger struct {
	Context context.Context
}

// Log reads the deadline of l.Context and discards its arguments.
func (l *DeadlineLogger) Log(...any) {
	_, _ = l.Context.Deadline()
}

// Logf reads the deadline of l.Context and discards its arguments.
func (l *DeadlineLogger) Logf(string, ...any) {
	_, _ = l.Context.Deadline()
}
