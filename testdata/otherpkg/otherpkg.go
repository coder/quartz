// Package otherpkg calls NewMock and reads deadlines from a package other than the tests' own.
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

// ReadDeadline reads ctx's deadline from this package.
func ReadDeadline(ctx context.Context) (time.Time, bool) {
	return ctx.Deadline()
}
