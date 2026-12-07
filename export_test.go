package quartz

import (
	"context"
	"time"
)

// ReadDeadline reads ctx's deadline from package quartz, the package that quartz_test tests.
func ReadDeadline(ctx context.Context) (time.Time, bool) {
	return ctx.Deadline()
}
