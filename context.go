package quartz

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// ErrMockClockTestEnded is the context.Cause of a mock context that was still live when the test
// ended; its Err is context.Canceled. Each context is canceled by a cleanup registered when the
// context was created, so it is still live in cleanups registered after that, which run first. A
// context created after the cleanup registered by NewMock has run, in a cleanup registered before
// NewMock or by a goroutine that outlived the test, is returned already canceled with this cause.
var ErrMockClockTestEnded = errors.New("quartz: mock clock test ended")

func (m *Mock) WithDeadline(parent context.Context, d time.Time, tags ...string) (context.Context, context.CancelFunc) {
	c := newCall(clockFunctionWithDeadline, tags, withTime(d))
	return m.newMockCtx(parent, c, nil, func() time.Time { return d })
}

func (m *Mock) WithDeadlineCause(parent context.Context, d time.Time, cause error, tags ...string) (context.Context, context.CancelFunc) {
	c := newCall(clockFunctionWithDeadlineCause, tags, withTime(d), withCause(cause))
	return m.newMockCtx(parent, c, cause, func() time.Time { return d })
}

func (m *Mock) WithTimeout(parent context.Context, d time.Duration, tags ...string) (context.Context, context.CancelFunc) {
	c := newCall(clockFunctionWithTimeout, tags, withDuration(d))
	return m.newMockCtx(parent, c, nil, func() time.Time { return m.cur.Add(d) })
}

func (m *Mock) WithTimeoutCause(parent context.Context, d time.Duration, cause error, tags ...string) (context.Context, context.CancelFunc) {
	c := newCall(clockFunctionWithTimeoutCause, tags, withDuration(d), withCause(cause))
	return m.newMockCtx(parent, c, cause, func() time.Time { return m.cur.Add(d) })
}

// newMockCtx creates the context for call. deadlineLocked is evaluated with m.mu held after any
// traps release the call.
func (m *Mock) newMockCtx(parent context.Context, call *apiCall, cause error, deadlineLocked func() time.Time) (context.Context, context.CancelFunc) {
	// causeCtx holds values and the cancellation cause. It does not inherit parent's cancellation,
	// so only cancel() decides which error and cause the context reports.
	causeCtx, causeCancel := context.WithCancelCause(context.WithoutCancel(parent))
	dc := &mockDeadlineCtx{
		parent:      parent,
		causeCtx:    causeCtx,
		causeCancel: causeCancel,
		finished:    make(chan struct{}),
		cause:       cause,
		mock:        m,
		done:        make(chan struct{}),
	}

	m.mu.Lock()
	m.matchCallLocked(call)
	dc.deadline = deadlineLocked()
	pastDeadline := !dc.deadline.After(m.cur)
	// After the cleanup registered by NewMock has run, the cleanup below runs only after the
	// caller's cleanup returns, or never if the test has finished, so cancel the context now.
	testOver := m.testOver
	if !pastDeadline {
		m.addEventLocked(dc)
	}
	m.tb.Cleanup(func() { dc.cancel(context.Canceled, ErrMockClockTestEnded) })
	close(call.complete)
	m.mu.Unlock()

	// As in context.WithDeadline, a parent's earlier deadline is reported instead.
	dc.reportedDeadline = dc.deadline
	if pd, ok := parent.Deadline(); ok && pd.Before(dc.reportedDeadline) {
		dc.reportedDeadline = pd
	}

	if testOver {
		dc.cancel(context.Canceled, ErrMockClockTestEnded)
	} else if pastDeadline {
		dc.cancel(context.DeadlineExceeded, cause)
	}
	var stop func() bool
	// Register with the nearest mock context, also behind layers that forward Value such as
	// context.WithValue, so dc is canceled before that context's cancellation returns, as stdlib
	// children are. When Done differs, a layer between them, such as context.WithCancel, can
	// also be canceled on its own, as in stdlib's parentCancelCtx, so dc registers with parent as
	// well.
	p, ok := parent.Value(mockCtxKey{}).(*mockCtx)
	switch {
	case ok && parent.Done() == p.cancelCtx.Done():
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
		// If another goroutine canceled dc first, it may still be canceling cancelCtx and the mock
		// contexts registered with dc. Wait for that, as a stdlib cancel that loses a race does.
		// finished does not wait for the functions that unregister those contexts from their
		// parents, which can block in user code. cancelCtxCancel is then a no-op, called because
		// WithCancel requires it.
		<-dc.finished
		<-cancelCtx.Done()
		cancelCtxCancel()
	}
}

// checkDoneContexts cancels contexts whose parents are done, so their pending events do not block
// Advance or show up in Peek.
func (m *Mock) checkDoneContexts() {
	m.mu.Lock()
	var ctxs []*mockDeadlineCtx
	for _, e := range m.all {
		if dc, ok := e.(*mockDeadlineCtx); ok {
			ctxs = append(ctxs, dc)
		}
	}
	m.mu.Unlock()
	for _, dc := range ctxs {
		dc.checkParent()
	}
}

type mockDeadlineCtx struct {
	mock   *Mock
	parent context.Context

	// causeCtx stores the cancellation cause so context.Cause() can find it via
	// Value(&cancelCtxKey). Done() must NOT return causeCtx.Done(): stdlib's parentCancelCtx
	// fast-path would then attach cancelCtx directly to causeCtx, and cancelCtx would read
	// causeCtx's context.Canceled Err() on deadline fire instead of ours.
	causeCtx    context.Context
	causeCancel context.CancelCauseFunc
	// deadline is when dc expires by itself. reportedDeadline is what Deadline returns: the earlier
	// of deadline and the parent's deadline.
	deadline         time.Time
	reportedDeadline time.Time
	// children holds the mock contexts registered through registerChild and is guarded by
	// mock.mu. finished is closed once dc and every mock context canceled with it are canceled. It
	// does not wait for cancel to unregister them from their parents.
	children []*mockDeadlineCtx
	finished chan struct{}

	// Cause recorded when the deadline fires.
	cause error

	// err, done, afterFuncs, and stopParent are guarded by mock.mu. err and done are written
	// together.
	err        error
	done       chan struct{}
	afterFuncs []*afterFunc
	stopParent func() bool
}

// afterFunc gives each registration a pointer identity for stop to find; funcs are not comparable.
type afterFunc struct{ f func() }

// AfterFunc lets the stdlib context behind dc's mockCtx register for cancellation instead of
// starting a goroutine that waits on Done (see context.afterFuncer). Registered functions run
// before the call that cancels dc returns, so that context and its descendants are done by the time
// cancel() or Advance().MustWait() returns.
func (dc *mockDeadlineCtx) AfterFunc(f func()) (stop func() bool) {
	dc.mock.mu.Lock()
	defer dc.mock.mu.Unlock()
	if dc.err != nil {
		// The caller may hold locks that f takes, so f must not run on this goroutine.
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
				// slices.Delete zeroes the vacated slot, so the backing array stops referencing
				// the stopped function and the done child context it may hold.
				dc.afterFuncs = slices.Delete(dc.afterFuncs, i, i+1)
				return true
			}
		}
		return false
	}
}

// registerChild registers child, a mock context created from dc's mockCtx directly or behind
// other layers, so dc's cancellation cancels it before the call that cancels dc returns. Unlike an
// AfterFunc registration, cancel unregisters child from its parents only after it has canceled
// every context registered with dc, directly or below.
func (dc *mockDeadlineCtx) registerChild(child *mockDeadlineCtx) (stop func() bool) {
	dc.mock.mu.Lock()
	defer dc.mock.mu.Unlock()
	if dc.err != nil {
		// checkParent takes mock.mu, which this goroutine holds.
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
		// slices.Delete zeroes the vacated slot, so the backing array stops referencing child.
		dc.children = slices.Delete(dc.children, i, i+1)
		return true
	}
}

func (dc *mockDeadlineCtx) Deadline() (time.Time, bool) {
	return dc.reportedDeadline, true
}

// mockCtx is the context that WithDeadline, WithTimeout, and their Cause variants return. Its Done,
// Err, and Value come from cancelCtx, the context.WithCancel(deadlineCtx) that newMockCtx creates.
// cancelCtx registers with deadlineCtx through deadlineCtx.AfterFunc, so it is canceled with
// deadlineCtx's error and cause before the call that cancels deadlineCtx returns. Stdlib finds
// cancelCtx through Done and Value and attaches derived contexts to it directly, also through
// layers that do not cancel, such as context.WithValue, so they are done when cancelCtx is.
type mockCtx struct {
	cancelCtx   context.Context
	deadlineCtx *mockDeadlineCtx
}

// mockCtxKey is the Value key under which a mockCtx returns itself, so newMockCtx can find
// the nearest mock context behind layers such as context.WithValue.
type mockCtxKey struct{}

func (c *mockCtx) Deadline() (time.Time, bool) {
	d, ok := c.deadlineCtx.Deadline()
	c.deadlineCtx.mock.warnForeignDeadlineRead(d)
	return d, ok
}

// warnForeignDeadlineRead logs a warning through the TestingT, so that WithLogger does not hide it,
// at the first read of a mock deadline d from a package other than m.pkg and quartz. Code there
// likely compares d with time.Now and fails with no hint of the cause, as net.Dialer fails with an
// i/o timeout. Claiming the warning before logging also keeps a Logf that reads a mock deadline
// from logging again. It must be called directly by the Deadline method that the reader called.
func (m *Mock) warnForeignDeadlineRead(d time.Time) {
	if m.deadlineWarned.Load() {
		return
	}
	reader := callerFunc(1)
	if funcPackage(reader) == m.pkg || strings.HasPrefix(reader, quartzPkgPrefix) {
		return
	}
	if !m.deadlineWarned.CompareAndSwap(false, true) {
		return
	}
	// Name the call in m.pkg that reached the reader, which the test writer can find.
	var via string
	var pcs [64]uintptr
	// Skip runtime.Callers, warnForeignDeadlineRead, mockCtx.Deadline, and the reader.
	frames := runtime.CallersFrames(pcs[:runtime.Callers(4, pcs[:])])
	for more := true; more; {
		var f runtime.Frame
		f, more = frames.Next()
		if funcPackage(f.Function) == m.pkg {
			via = fmt.Sprintf(", reached through %s (%s:%d),",
				f.Function, filepath.Base(f.File), f.Line)
			break
		}
	}
	// A read that races the end of the test can pass this check just before the cleanup sets
	// testEnded and log once no parent test is running either, where testing.T.Logf panics. The
	// cleanup does not wait for a warning in progress, so that window remains.
	if m.testEnded.Load() {
		return
	}
	m.tb.Logf("Mock Clock - %s%s read the deadline of a mock context. The deadline is mock "+
		"time (%s), so code that compares it with time.Now sees it as already past. Keep mock "+
		"contexts inside the code under test, and pass a context from the context package across "+
		"package boundaries.", reader, via, d)
}

// Done, Err, and Value check the parent first because stdlib contexts are done as soon as their
// parent is, but deadlineCtx may learn of its parent's cancellation from a goroutine. Only the
// cancellation of the mock context that deadlineCtx registered with reaches deadlineCtx on the
// canceling goroutine. A cancellation that starts anywhere else, such as at a parent from the
// context package or at a layer between deadlineCtx and that mock context, reaches deadlineCtx from
// a goroutine, as does one that happened before deadlineCtx registered. Value is included because
// context.Cause reads the cause through it. A Done channel obtained before the parent was canceled
// closes when that goroutine runs.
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

// checkParent cancels deadlineCtx if its parent is done, then waits for cancelCtx if deadlineCtx is
// done. cancelCtx is canceled after deadlineCtx: by the goroutine that canceled deadlineCtx, or by
// a goroutine that deadlineCtx.AfterFunc starts if deadlineCtx was canceled after
// context.WithCancel found deadlineCtx's Done open but before it called deadlineCtx.AfterFunc.
// Without the wait, Err could return nil after the parent's cancel returned, because
// deadlineCtx.checkParent returns at once while the parent's AfterFunc goroutine is canceling
// deadlineCtx.
func (c *mockCtx) checkParent() {
	c.deadlineCtx.checkParent()
	select {
	case <-c.deadlineCtx.done:
		<-c.cancelCtx.Done()
	default:
	}
}

// Done, Err, and Value report dc's own state without checking the parent; mockCtx checks it.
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
	// Advance().MustWait() waits for fire, so wait for mock descendants that other goroutines are
	// still canceling.
	<-dc.finished
}

// checkParent cancels dc if its parent is done. A canceled dc returns without reading the parent:
// cancel reads the parent again, and each read checks the grandparent the same way, so reading a
// canceled chain of mock contexts would cost parent reads exponential in its depth.
func (dc *mockDeadlineCtx) checkParent() {
	select {
	case <-dc.done:
		return
	default:
	}
	if dc.parent.Err() != nil {
		dc.cancel(context.Canceled, nil)
	}
}

// cancel cancels dc and the contexts registered with it, then unregisters them from their parents.
// It matches stdlib cancelCtx.cancel(): a nil cause defaults to err. If the parent is already done,
// its error and cause win, as they do when stdlib propagates cancellation.
func (dc *mockDeadlineCtx) cancel(err, cause error) {
	var stops []func() bool
	dc.cancelTree(err, cause, &stops)
	for _, stop := range stops {
		stop()
	}
}

// cancelTree cancels dc, then the contexts registered with it, and closes finished once they are
// done. It appends the functions that unregister dc and its mock descendants from their parents to
// stops instead of calling them: they call into the parents, which can block in user code, and
// callers of cancel() and fire wait for finished.
//
// cancelTree takes mock.mu. It reads the parent's error and cause before that, because parent.Err()
// also takes mock.mu when parent is a context from this Mock.
func (dc *mockDeadlineCtx) cancelTree(err, cause error, stops *[]func() bool) {
	if perr := dc.parent.Err(); perr != nil {
		err, cause = perr, context.Cause(dc.parent)
	}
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
	// Without mock.mu: derived contexts call dc.Err() while canceling. cancelCtx goes first:
	// children read dc through its mockCtx, which waits for cancelCtx, and a stdlib layer between
	// dc and a child is canceled through cancelCtx.
	for _, a := range afterFuncs {
		a.f()
	}
	// A child whose parent is canceled is part of this cancellation. If another goroutine is
	// already canceling it, for example stdlib's AfterFunc goroutine for a layer that cancelCtx
	// just canceled, it is pending: finished waits for it. Waiting here instead could deadlock,
	// because reading a child's parent can cancel an ancestor whose tree this goroutine is already
	// running. A child behind a layer that does not cancel with dc, such as context.WithoutCancel,
	// is not part of it even when it is being canceled.
	var pending []*mockDeadlineCtx
	for _, child := range children {
		// This goroutine calls Err and Value of the layers between dc and child, here and through
		// Cause in child.cancelTree, so they must not block. Stdlib calls a parent's Err and Value
		// on the canceling goroutine only for a parent with its own AfterFunc method; it attaches a
		// child of a layer over a cancelCtx to that cancelCtx instead.
		if child.parent.Err() == nil {
			continue
		}
		child.cancelTree(context.Canceled, nil, stops)
		if child.canceling() {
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

// canceling reports whether dc is canceled and its finished channel is still open.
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
