package quartz

import (
	"context"
	"errors"
	"slices"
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
	// children is guarded by mock.mu. finished closes once dc and its mock descendants are
	// canceled, without waiting for parent stop calls.
	children []*mockDeadlineCtx
	finished chan struct{}

	cause error // recorded on deadline expiry

	// Guarded by mock.mu. err and done are written together.
	err        error
	done       chan struct{}
	afterFuncs []*afterFunc
	stopParent func() bool
}

func newMockDeadlineCtx(m *Mock, parent context.Context, cause error) *mockDeadlineCtx {
	// Detach causeCtx from parent's cancellation so only cancel() sets the cause.
	causeCtx, causeCancel := context.WithCancelCause(context.WithoutCancel(parent))
	return &mockDeadlineCtx{
		parent:      parent,
		causeCtx:    causeCtx,
		causeCancel: causeCancel,
		finished:    make(chan struct{}),
		cause:       cause,
		mock:        m,
		done:        make(chan struct{}),
	}
}

func (dc *mockDeadlineCtx) start(pastDeadline, testOver bool) (context.Context, context.CancelFunc) {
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
	var stop func() bool
	// Attach directly to the nearest mock ancestor for synchronous cancellation. If Done differs
	// (e.g. an intervening context.WithCancel), also watch parent.
	p, ok := parent.Value(mockCtxKey{}).(*mockCtx)
	switch {
	case ok && parent.Done() == p.cancelCtx.Done():
		dc.direct = true
		stop = p.deadlineCtx.registerChild(dc)
	case ok:
		stopChild, stopAfterFunc := p.deadlineCtx.registerChild(dc), context.AfterFunc(parent, dc.checkParent)
		stop = func() bool {
			stopped := stopChild()
			return stopAfterFunc() || stopped
		}
	default:
		stop = context.AfterFunc(parent, dc.checkParent)
	}
	dc.mock.mu.Lock()
	dc.stopParent = stop
	done := dc.err != nil
	dc.mock.mu.Unlock()
	if done {
		stop()
	}
	cancelCtx, cancelCtxCancel := context.WithCancel(dc)
	return &mockCtx{cancelCtx: cancelCtx, deadlineCtx: dc}, func() {
		dc.cancel(context.Canceled, nil)
		// Wait for an in-flight cancellation on another goroutine to finish canceling cancelCtx and
		// mock descendants (but not parent stop calls).
		<-dc.finished
		<-cancelCtx.Done()
		cancelCtxCancel()
	}
}

// afterFunc gives each registration pointer identity for stop to remove it.
type afterFunc struct{ f func() }

// AfterFunc implements context.afterFuncer so mockCtx's cancelCtx cancels synchronously when dc
// does, without a watcher goroutine.
func (dc *mockDeadlineCtx) AfterFunc(f func()) (stop func() bool) {
	dc.mock.mu.Lock()
	defer dc.mock.mu.Unlock()
	if dc.err != nil {
		// Run off-goroutine: the caller may hold locks that f acquires.
		go f()
		return func() bool { return false }
	}
	a := &afterFunc{f: f}
	dc.afterFuncs = append(dc.afterFuncs, a)
	return func() bool {
		dc.mock.mu.Lock()
		defer dc.mock.mu.Unlock()
		for i, x := range dc.afterFuncs {
			if x == a {
				dc.afterFuncs = slices.Delete(dc.afterFuncs, i, i+1)
				return true
			}
		}
		return false
	}
}

// registerChild tracks a mock descendant so dc cancels it synchronously.
func (dc *mockDeadlineCtx) registerChild(child *mockDeadlineCtx) (stop func() bool) {
	dc.mock.mu.Lock()
	defer dc.mock.mu.Unlock()
	if dc.err != nil {
		// checkParent takes mock.mu, which we hold.
		go child.checkParent()
		return func() bool { return false }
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
	}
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
	dc.mock.mu.Lock()
	defer dc.mock.mu.Unlock()
	return dc.err
}

func (dc *mockDeadlineCtx) next() time.Time {
	return dc.deadline
}

func (dc *mockDeadlineCtx) fire(_ time.Time) {
	dc.cancel(context.DeadlineExceeded, dc.cause)
	// Wait for descendants canceled concurrently before Advance().MustWait() returns.
	<-dc.finished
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
	// Read parent before acquiring mock.mu: parent.Err() takes mock.mu if parent is from this Mock.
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

// cancelTree cancels dc and its descendants, closing finished once all of them are canceled. Parent
// stop functions are deferred to stops so slow or blocking user parents cannot delay finished.
func (dc *mockDeadlineCtx) cancelTree(err, cause error, stops *[]func() bool) {
	if cause == nil {
		cause = err
	}
	dc.mock.mu.Lock()
	if dc.err != nil {
		dc.mock.mu.Unlock()
		return
	}
	dc.err = err
	dc.mock.removeEventLocked(dc)
	dc.causeCancel(cause)
	close(dc.done)
	stop := dc.stopParent
	afterFuncs := dc.afterFuncs
	dc.afterFuncs = nil
	children := dc.children
	dc.children = nil
	dc.mock.mu.Unlock()

	// Run without mock.mu because callbacks call dc.Err(). Run afterFuncs (which cancel cancelCtx)
	// before children, since children may read dc via mockCtx.
	for _, a := range afterFuncs {
		a.f()
	}
	var pending []*mockDeadlineCtx
	for _, child := range children {
		if child.direct {
			// As stdlib cancels a child of a layer over a cancelCtx, cancel child with dc's error
			// and cause without calling the layers between them.
			child.cancelTree(err, cause, stops)
		} else {
			// Skip children behind context.WithoutCancel (their parent is still live). Note: these
			// Err and Cause calls invoke Err/Value on any Context layer between dc and child while
			// waiters block on finished, so such layers must not block in Err or Value.
			perr := child.parent.Err()
			if perr == nil {
				continue
			}
			child.cancelTree(perr, context.Cause(child.parent), stops)
		}
		if child.canceling() {
			// Another goroutine is canceling child; defer waiting so we cannot deadlock.
			pending = append(pending, child)
		}
	}
	if len(pending) == 0 {
		close(dc.finished)
	} else {
		go func() {
			for _, child := range pending {
				<-child.finished
			}
			close(dc.finished)
		}()
	}
	if stop != nil {
		*stops = append(*stops, stop)
	}
}

func (dc *mockDeadlineCtx) canceling() bool {
	select {
	case <-dc.finished:
		return false
	default:
	}
	select {
	case <-dc.done:
		return true
	default:
		return false
	}
}
