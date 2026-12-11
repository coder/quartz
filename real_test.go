package quartz_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/coder/quartz"
)

func TestReal_Contexts(t *testing.T) {
	t.Parallel()

	clock := quartz.NewReal()
	parent := context.WithValue(context.Background(), ctxKey{}, "v")
	cause := errors.New("deadline cause")
	// A deadline in the past makes each context expire at creation, so its cause is visible.
	const offset = -time.Second
	tests := map[string]struct {
		newCtx    func() (context.Context, context.CancelFunc)
		wantCause error
	}{
		"WithDeadline": {
			newCtx: func() (context.Context, context.CancelFunc) {
				return clock.WithDeadline(parent, time.Now().Add(offset))
			},
			wantCause: context.DeadlineExceeded,
		},
		"WithDeadlineCause": {
			newCtx: func() (context.Context, context.CancelFunc) {
				return clock.WithDeadlineCause(parent, time.Now().Add(offset), cause)
			},
			wantCause: cause,
		},
		"WithTimeout": {
			newCtx: func() (context.Context, context.CancelFunc) {
				return clock.WithTimeout(parent, offset)
			},
			wantCause: context.DeadlineExceeded,
		},
		"WithTimeoutCause": {
			newCtx: func() (context.Context, context.CancelFunc) {
				return clock.WithTimeoutCause(parent, offset, cause)
			},
			wantCause: cause,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			before := time.Now()
			ctx, cancel := tt.newCtx()
			after := time.Now()
			defer cancel()

			earliest, latest := before.Add(offset), after.Add(offset)
			if d, ok := ctx.Deadline(); !ok || d.Before(earliest) || d.After(latest) {
				t.Errorf("expected deadline between %s and %s, got %s, %v", earliest, latest, d, ok)
			}
			if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
				t.Errorf("expected DeadlineExceeded, got %v", ctx.Err())
			}
			if got := context.Cause(ctx); !errors.Is(got, tt.wantCause) {
				t.Errorf("expected cause %v, got %v", tt.wantCause, got)
			}
			if got := ctx.Value(ctxKey{}); got != "v" {
				t.Errorf("expected the parent's value, got %v", got)
			}
		})
	}
}
