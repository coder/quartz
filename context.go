package quartz

import (
	"context"
	"errors"
	"slices"
	"sync"
	"time"
)

// ErrMockClockTestEnded is the context.Cause of a mock context that was still live when the
// TestingT passed to NewMock ran its cleanups; its Err is context.Canceled. Each context is
// canceled by a cleanup that it registers on that TestingT when it is created. Cleanups run last
// registered first, so cleanups registered on that TestingT after the context see it live, and
// cleanups registered before it see it canceled, unless they were already running when it was
// created. A subtest's cleanups run before its parent's, so when the TestingT passed to NewMock is
// the parent, the subtest's cleanups see the context live. A context created after the cleanup
// registered by NewMock has run, in a cleanup registered before NewMock or by a goroutine that
// outlived the test, is returned already canceled with this cause.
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
	cause            error     // recorded on deadline expiry
	afterFunc        func()    // cancels mockCtx.cancelCtx, set by AfterFunc before start

	// cancelOnce runs cancelTree's work once; concurrent callers wait for it.
	cancelOnce sync.Once
	// Guarded by mock.mu, as is testEndRef.dc. err is set before done closes and read without
	// mock.mu after.
	err        error
	done       chan struct{}
	children   []*mockDeadlineCtx
	stopParent func()
	testEndRef *mockDeadlineCtxRef
}

// mockDeadlineCtxRef refers to a mock context until cancel clears it.
type mockDeadlineCtxRef struct{ dc *mockDeadlineCtx }

func newMockDeadlineCtx(m *Mock, parent context.Context, cause error) *mockDeadlineCtx {
	// Detach causeCtx from parent's cancellation so only cancel() sets the cause.
	causeCtx, causeCancel := context.WithCancelCause(context.WithoutCancel(parent))
	dc := &mockDeadlineCtx{
		parent:      parent,
		causeCtx:    causeCtx,
		causeCancel: causeCancel,
		cause:       cause,
		mock:        m,
		done:        make(chan struct{}),
	}
	dc.testEndRef = &mockDeadlineCtxRef{dc: dc}
	return dc
}

func (dc *mockDeadlineCtx) start(pastDeadline, testOver bool) {
	parent := dc.parent
	dc.reportedDeadline = dc.deadline
	if pd, ok := parent.Deadline(); ok && pd.Before(dc.reportedDeadline) {
		dc.reportedDeadline = pd
	}

	if testOver {
		dc.cancel(context.Canceled, ErrMockClockTestEnded)
		return
	}
	if pastDeadline {
		dc.cancel(context.DeadlineExceeded, dc.cause)
		return
	}
	done := parent.Done()
	if done == nil {
		return // parent is never canceled
	}
	var stop func()
	registered := true
	// Attach directly to the nearest mock ancestor for synchronous cancellation. If Done differs
	// (e.g. an intervening context.WithCancel), also watch parent.
	p, ok := parent.Value(mockCtxKey{}).(*mockCtx)
	switch {
	case ok && done == p.cancelCtx.Done():
		stop, registered = p.deadlineCtx.registerChild(dc)
	case ok:
		var stopChild func()
		stopChild, registered = p.deadlineCtx.registerChild(dc)
		stopAfterFunc := context.AfterFunc(parent, dc.checkParent)
		stop = func() {
			if stopChild != nil {
				stopChild()
			}
			_ = stopAfterFunc()
		}
	default:
		stopAfterFunc := context.AfterFunc(parent, dc.checkParent)
		stop = func() { _ = stopAfterFunc() }
	}
	if !registered {
		// p's cancellation has started; wait for it to cancel any layers between p and dc, then
		// propagate cancellation from parent.
		p.deadlineCtx.cancelOnce.Do(func() {})
		dc.checkParent()
	}
	dc.mock.mu.Lock()
	if dc.err != nil {
		// cancelTree has already read stopParent, so stop here instead of storing it.
		dc.mock.mu.Unlock()
		if stop != nil {
			stop()
		}
		return
	}
	dc.stopParent = stop
	dc.mock.mu.Unlock()
}

// AfterFunc lets context.WithCancel in Mock.newMockCtx attach mockCtx's cancelCtx to dc without a
// goroutine. newMockCtx calls WithCancel before dc is scheduled or canceled, so AfterFunc runs
// once on a live dc and its stop function is never needed.
func (dc *mockDeadlineCtx) AfterFunc(f func()) (stop func() bool) {
	dc.afterFunc = f
	return func() bool { return false }
}

// registerChild tracks a mock descendant so dc cancels it synchronously. It returns nil, false if
// dc is already canceled.
func (dc *mockDeadlineCtx) registerChild(child *mockDeadlineCtx) (stop func(), ok bool) {
	dc.mock.mu.Lock()
	defer dc.mock.mu.Unlock()
	if dc.err != nil {
		return nil, false
	}
	dc.children = append(dc.children, child)
	return func() {
		dc.mock.mu.Lock()
		defer dc.mock.mu.Unlock()
		if i := slices.Index(dc.children, child); i >= 0 {
			dc.children = slices.Delete(dc.children, i, i+1)
		}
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
	// Read parent before cancelTree acquires mock.mu: a mock parent's Err may cancel it, which
	// takes mock.mu. If parent is already done, its error and cause win.
	if perr := dc.parent.Err(); perr != nil {
		err, cause = perr, context.Cause(dc.parent)
	}
	var stops []func()
	dc.cancelTree(err, cause, &stops)
	for _, stop := range stops {
		stop()
	}
}

// cancelTree cancels dc, cancelCtx, and dc's mock descendants once; concurrent callers wait for
// that work to finish. Parent stop functions are appended to stops for the caller to run afterward
// so a slow parent cannot delay other callers.
func (dc *mockDeadlineCtx) cancelTree(err, cause error, stops *[]func()) {
	dc.cancelOnce.Do(func() {
		if cause == nil {
			cause = err
		}
		dc.mock.mu.Lock()
		dc.err = err
		dc.testEndRef.dc = nil
		dc.mock.removeEventLocked(dc)
		dc.causeCancel(cause)
		close(dc.done)
		stop := dc.stopParent
		children := dc.children
		dc.children = nil
		dc.mock.mu.Unlock()

		// Cancel cancelCtx before children, which may read dc through mockCtx.
		dc.afterFunc()
		for _, child := range children {
			// Skip children whose parent is still live; their AfterFunc on parent cancels them
			// later. Layers between dc and child must not block in Err or Value because other
			// callers wait on cancelOnce.
			if perr := child.parent.Err(); perr != nil {
				child.cancelTree(perr, context.Cause(child.parent), stops)
			}
		}
		if stop != nil {
			*stops = append(*stops, stop)
		}
	})
}
