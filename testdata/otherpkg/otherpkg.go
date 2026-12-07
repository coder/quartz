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

// Forwarder is a Context that forwards each method to Parent in a method of its own, as
// hand-written wrappers do, instead of embedding Parent.
type Forwarder struct {
	Parent context.Context
}

// Deadline returns f.Parent.Deadline().
func (f Forwarder) Deadline() (time.Time, bool) {
	return f.Parent.Deadline()
}

// Done returns f.Parent.Done().
func (f Forwarder) Done() <-chan struct{} {
	return f.Parent.Done()
}

// Err returns f.Parent.Err().
func (f Forwarder) Err() error {
	return f.Parent.Err()
}

// Value returns f.Parent.Value(key).
func (f Forwarder) Value(key any) any {
	return f.Parent.Value(key)
}
