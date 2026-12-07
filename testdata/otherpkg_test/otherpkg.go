// Package otherpkg_test makes Mock and context calls from a package whose function names look like
// those of otherpkg's external test package, whose import path also ends in _test.
package otherpkg_test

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
