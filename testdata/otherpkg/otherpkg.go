// Package otherpkg makes Mock and context calls from a package other than the tests' own.
package otherpkg

import (
	"context"
	"time"

	"github.com/coder/quartz"
)

func NewMock(t quartz.TestingT) *quartz.Mock {
	return quartz.NewMock(t)
}

func WithDeadline(clock quartz.Clock, d time.Time) (context.Context, context.CancelFunc) {
	return clock.WithDeadline(context.Background(), d)
}

func ReadDeadline(ctx context.Context) (time.Time, bool) {
	return ctx.Deadline()
}
