package quartz

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

// ErrMockClockTestEnded is the context.Cause of a mock context that was still live when the test
// ended; its Err is context.Canceled. Each context is canceled by a cleanup registered when the
// context was created, so it is still live in cleanups registered after that, which run first. A
// context created after the cleanup registered by NewMock has run, in a cleanup registered before
// NewMock or by a goroutine that outlived the test, is returned already canceled with this cause.
var ErrMockClockTestEnded = errors.New("quartz: mock clock test ended")

// mockDeadlineCtx is the internal mock-clock context and scheduled event. It is wrapped in a stdlib
// cancelCtx inside mockCtx so derived contexts attach to that cancelCtx and cancel synchronously.
type mockDeadlineCtx struct {
	mock   *Mock
	parent context.Context

	// causeCtx stores the cancellation cause so context.Cause finds it via Value(&cancelCtxKey).
	// Done must not return causeCtx.Done: stdlib would then attach cancelCtx to causeCtx and report
	// Canceled instead of DeadlineExceeded when the deadline fires.
	causeCtx    context.Context
	causeCancel context.CancelCauseFunc

	deadline         time.Time // set by Mock.addDeadlineCtx
	reportedDeadline time.Time // min(deadline, parent's deadline), set by start
	direct           bool      // parent.Done is that of the mock ancestor, set by start
	cause            error     // recorded on deadline expiry
	afterFunc        func()    // cancels mockCtx.cancelCtx, set by AfterFunc

	// cancelOnce runs cancelTree's work once; concurrent callers wait for it.
	cancelOnce sync.Once
	// Guarded by mock.mu. err is set before done closes and Err reads it after.
	err        error
	done       chan struct{}
	children   []*mockDeadlineCtx
	stopParent func() bool
}

func newMockDeadlineCtx(m *Mock, parent context.Context, cause error) *mockDeadlineCtx {
	// Detach causeCtx from parent's cancellation so only cancel() sets the cause.
	causeCtx, causeCancel := context.WithCancelCause(context.WithoutCancel(parent))
	return &mockDeadlineCtx{
		parent:      parent,
		causeCtx:    causeCtx,
		causeCancel: causeCancel,
		cause:       cause,
		mock:        m,
		done:        make(chan struct{}),
	}
}

func (dc *mockDeadlineCtx) start(pastDeadline, testOver bool) {
	parent := dc.parent
	dc.reportedDeadline = dc.deadline
	if pd, ok := parent.Deadline(); ok && pd.Before(dc.reportedDeadline) {
		dc.reportedDeadline = pd
	}

	if testOver {
		dc.cancel(context.Canceled, ErrMockClockTestEnded)
	} else if pastDeadline {
		dc.cancel(context.DeadlineExceeded, dc.cause)
	}
	done := parent.Done()
	if done == nil {
		return // parent is never canceled
	}
	var stop func() bool
	registered := true
	// Attach directly to the nearest mock ancestor for synchronous cancellation. If Done differs
	// (e.g. an intervening context.WithCancel), also watch parent.
	p, ok := parent.Value(mockCtxKey{}).(*mockCtx)
	switch {
	case ok && done == p.cancelCtx.Done():
		dc.direct = true
		stop, registered = p.deadlineCtx.registerChild(dc)
	case ok:
		var stopChild func() bool
		stopChild, registered = p.deadlineCtx.registerChild(dc)
		stopAfterFunc := context.AfterFunc(parent, dc.checkParent)
		stop = func() bool {
			stopped := stopChild()
			return stopAfterFunc() || stopped
		}
	default:
		stop = context.AfterFunc(parent, dc.checkParent)
	}
	if !registered {
		// p's cancelTree has started. Wait for it to cancel the layers between p and dc, then
		// cancel dc from its parent.
		p.deadlineCtx.cancelOnce.Do(func() {})
		dc.checkParent()
	}
	dc.mock.mu.Lock()
	dc.stopParent = stop
	canceled := dc.err != nil
	dc.mock.mu.Unlock()
	if canceled {
		stop()
	}
}

// AfterFunc lets context.WithCancel in Mock.newMockCtx attach mockCtx's cancelCtx to dc without a
// goroutine. The cancel function from newMockCtx cancels dc first, so stdlib never calls stop.
func (dc *mockDeadlineCtx) AfterFunc(f func()) (stop func() bool) {
	dc.afterFunc = f
	return func() bool { return false }
}

// registerChild tracks a mock descendant so dc cancels it synchronously. It reports false, and does
// not track child, if dc is already canceled.
func (dc *mockDeadlineCtx) registerChild(child *mockDeadlineCtx) (stop func() bool, ok bool) {
	dc.mock.mu.Lock()
	defer dc.mock.mu.Unlock()
	if dc.err != nil {
		return func() bool { return false }, false
	}
	dc.children = append(dc.children, child)
	return func() bool {
		dc.mock.mu.Lock()
		defer dc.mock.mu.Unlock()
		i := slices.Index(dc.children, child)
		if i < 0 {
			return false
		}
		dc.children = slices.Delete(dc.children, i, i+1)
		return true
	}, true
}

func (dc *mockDeadlineCtx) Deadline() (time.Time, bool) {
	return dc.reportedDeadline, true
}

// mockCtx is the context returned by Mock.WithDeadline and its variants. Done, Err, and Value
// delegate to cancelCtx (a stdlib context.WithCancel over deadlineCtx) so stdlib's parentCancelCtx
// attaches derived contexts to it directly.
type mockCtx struct {
	cancelCtx   context.Context
	deadlineCtx *mockDeadlineCtx
}

// mockCtxKey is the Value key under which a mockCtx returns itself.
type mockCtxKey struct{}

// Deadline returns the mock deadline. It calls warnForeignDeadlineRead directly so callerFunc(1)
// inspects Deadline's caller.
func (c *mockCtx) Deadline() (time.Time, bool) {
	d, ok := c.deadlineCtx.Deadline()
	c.deadlineCtx.mock.warnForeignDeadlineRead(d)
	return d, ok
}

// Done, Value, and Err check the parent first so cancellation of a non-mock parent is visible
// immediately without waiting for its AfterFunc goroutine. Value is included because context.Cause
// reads the cause through it.
func (c *mockCtx) Done() <-chan struct{} {
	c.checkParent()
	return c.cancelCtx.Done()
}

func (c *mockCtx) Value(key any) any {
	if key == (mockCtxKey{}) {
		return c
	}
	c.checkParent()
	return c.cancelCtx.Value(key)
}

func (c *mockCtx) Err() error {
	c.checkParent()
	return c.cancelCtx.Err()
}

func (c *mockCtx) checkParent() {
	c.deadlineCtx.checkParent()
	select {
	case <-c.deadlineCtx.done:
		// Wait for cancelCtx to catch up with deadlineCtx so Err/Value see the cancellation.
		<-c.cancelCtx.Done()
	default:
	}
}

func (dc *mockDeadlineCtx) Done() <-chan struct{} {
	return dc.done
}

func (dc *mockDeadlineCtx) Value(key any) any {
	return dc.causeCtx.Value(key)
}

func (dc *mockDeadlineCtx) Err() error {
	select {
	case <-dc.done:
		return dc.err
	default:
		return nil
	}
}

func (dc *mockDeadlineCtx) next() time.Time {
	return dc.deadline
}

func (dc *mockDeadlineCtx) fire(_ time.Time) {
	dc.cancel(context.DeadlineExceeded, dc.cause)
}

func (dc *mockDeadlineCtx) checkParent() {
	// Skip parent reads once canceled; otherwise a deep chain causes exponential parent reads.
	select {
	case <-dc.done:
		return
	default:
	}
	if dc.parent.Err() != nil {
		dc.cancel(context.Canceled, nil)
	}
}

func (dc *mockDeadlineCtx) cancel(err, cause error) {
	// Read parent before acquiring mock.mu: a mock parent's Err can cancel it, which takes mock.mu.
	// If parent is already done, its error and cause win.
	if perr := dc.parent.Err(); perr != nil {
		err, cause = perr, context.Cause(dc.parent)
	}
	var stops []func() bool
	dc.cancelTree(err, cause, &stops)
	for _, stop := range stops {
		stop()
	}
}

// cancelTree cancels dc, cancelCtx, and dc's mock descendants once; a concurrent call returns when
// they are canceled. Parent stop functions are appended to stops for the caller to run afterward,
// so a slow parent cannot delay other callers.
func (dc *mockDeadlineCtx) cancelTree(err, cause error, stops *[]func() bool) {
	dc.cancelOnce.Do(func() {
		if cause == nil {
			cause = err
		}
		dc.mock.mu.Lock()
		dc.err = err
		dc.mock.removeEventLocked(dc)
		dc.causeCancel(cause)
		close(dc.done)
		stop := dc.stopParent
		children := dc.children
		dc.children = nil
		dc.mock.mu.Unlock()

		// Cancel cancelCtx before the children, which may read dc through mockCtx.
		dc.afterFunc()
		for _, child := range children {
			if child.direct {
				// As stdlib cancels a child of a layer over a cancelCtx, cancel child with dc's
				// error and cause without calling the layers between them.
				child.cancelTree(err, cause, stops)
				continue
			}
			// Skip a child whose parent is still live; its AfterFunc on parent cancels it later.
			// These Err and Cause calls reach any Context layer between dc and child while other
			// callers wait, so such layers must not block in Err or Value.
			if perr := child.parent.Err(); perr != nil {
				child.cancelTree(perr, context.Cause(child.parent), stops)
			}
		}
		if stop != nil {
			*stops = append(*stops, stop)
		}
	})
}
