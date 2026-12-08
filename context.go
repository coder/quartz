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
	// inner holds values and the cancellation cause. It does not inherit parent's cancellation, so
	// only cancel() decides which error and cause the context reports.
	inner, innerCancel := context.WithCancelCause(context.WithoutCancel(parent))
	c := &deadlineCtx{
		parent:      parent,
		inner:       inner,
		innerCancel: innerCancel,
		finished:    make(chan struct{}),
		cause:       cause,
		mock:        m,
		done:        make(chan struct{}),
	}

	m.mu.Lock()
	m.matchCallLocked(call)
	c.deadline = deadlineLocked()
	pastDeadline := !c.deadline.After(m.cur)
	// After the cleanup registered by NewMock has run, the cleanup below runs only after the
	// caller's cleanup returns, or never if the test has finished, so cancel the context now.
	testOver := m.testOver
	if !pastDeadline {
		m.addEventLocked(c)
	}
	m.tb.Cleanup(func() { c.cancel(context.Canceled, ErrMockClockTestEnded) })
	close(call.complete)
	m.mu.Unlock()

	// As in context.WithDeadline, a parent's earlier deadline is reported instead.
	c.reportedDeadline = c.deadline
	if pd, ok := parent.Deadline(); ok && pd.Before(c.reportedDeadline) {
		c.reportedDeadline = pd
	}

	if testOver {
		c.cancel(context.Canceled, ErrMockClockTestEnded)
	} else if pastDeadline {
		c.cancel(context.DeadlineExceeded, cause)
	}
	var stop func() bool
	// Register with the nearest mock context, also behind layers that forward Value such as
	// context.WithValue, so c is canceled before that context's cancellation returns, as stdlib
	// children are. When Done differs, a layer between them, such as context.WithCancel, can
	// also be canceled on its own, as in stdlib's parentCancelCtx, so c registers with parent as
	// well.
	p, ok := parent.Value(mockContextKey{}).(*mockContext)
	switch {
	case ok && parent.Done() == p.std.Done():
		stop = p.c.registerChild(c)
	case ok:
		stopChild, stopAfterFunc := p.c.registerChild(c), context.AfterFunc(parent, c.checkParent)
		stop = func() bool {
			stopped := stopChild()
			return stopAfterFunc() || stopped
		}
	default:
		stop = context.AfterFunc(parent, c.checkParent)
	}
	c.mock.mu.Lock()
	c.stopParent = stop
	done := c.err != nil
	c.mock.mu.Unlock()
	if done {
		stop()
	}
	std, stdCancel := context.WithCancel(c)
	return &mockContext{std: std, c: c}, func() {
		c.cancel(context.Canceled, nil)
		// If another goroutine canceled c first, it may still be canceling std and the mock
		// contexts registered with c. Wait for that, as a stdlib cancel that loses a race does.
		// finished does not wait for the functions that unregister those contexts from their
		// parents, which can block in user code. stdCancel is then a no-op, called because
		// WithCancel requires it.
		<-c.finished
		<-std.Done()
		stdCancel()
	}
}

// checkDoneContexts cancels contexts whose parents are done, so their pending events do not block
// Advance or show up in Peek.
func (m *Mock) checkDoneContexts() {
	m.mu.Lock()
	var ctxs []*deadlineCtx
	for _, e := range m.all {
		if c, ok := e.(*deadlineCtx); ok {
			ctxs = append(ctxs, c)
		}
	}
	m.mu.Unlock()
	for _, c := range ctxs {
		c.checkParent()
	}
}

type deadlineCtx struct {
	mock   *Mock
	parent context.Context

	// inner stores the cancellation cause so context.Cause() can find it via Value(&cancelCtxKey).
	// Done() must NOT return inner.Done(): stdlib's parentCancelCtx fast-path would then attach
	// std directly to inner, and std would read inner's context.Canceled Err() on deadline fire
	// instead of ours.
	inner       context.Context
	innerCancel context.CancelCauseFunc
	// deadline is when c expires by itself. reportedDeadline is what Deadline returns: the earlier
	// of deadline and the parent's deadline.
	deadline         time.Time
	reportedDeadline time.Time
	// children holds the mock contexts registered through registerChild and is guarded by
	// mock.mu. finished is closed once c and every mock context canceled with it are canceled. It
	// does not wait for cancel to unregister them from their parents.
	children []*deadlineCtx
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

// AfterFunc lets the stdlib context behind c's mockContext register for cancellation instead of
// starting a goroutine that waits on Done (see context.afterFuncer). Registered functions run
// before the call that cancels c returns, so that context and its descendants are done by the time
// cancel() or Advance().MustWait() returns.
func (c *deadlineCtx) AfterFunc(f func()) (stop func() bool) {
	c.mock.mu.Lock()
	defer c.mock.mu.Unlock()
	if c.err != nil {
		// The caller may hold locks that f takes, so f must not run on this goroutine.
		go f()
		return func() bool { return false }
	}
	a := &afterFunc{f: f}
	c.afterFuncs = append(c.afterFuncs, a)
	return func() bool {
		c.mock.mu.Lock()
		defer c.mock.mu.Unlock()
		for i, x := range c.afterFuncs {
			if x == a {
				// slices.Delete zeroes the vacated slot, so the backing array stops referencing
				// the stopped function and the done child context it may hold.
				c.afterFuncs = slices.Delete(c.afterFuncs, i, i+1)
				return true
			}
		}
		return false
	}
}

// registerChild registers child, a mock context created from c's mockContext directly or behind
// other layers, so c's cancellation cancels it before the call that cancels c returns. Unlike an
// AfterFunc registration, cancel unregisters child from its parents only after it has canceled
// every context registered with c, directly or below.
func (c *deadlineCtx) registerChild(child *deadlineCtx) (stop func() bool) {
	c.mock.mu.Lock()
	defer c.mock.mu.Unlock()
	if c.err != nil {
		// checkParent takes mock.mu, which this goroutine holds.
		go child.checkParent()
		return func() bool { return false }
	}
	c.children = append(c.children, child)
	return func() bool {
		c.mock.mu.Lock()
		defer c.mock.mu.Unlock()
		i := slices.Index(c.children, child)
		if i < 0 {
			return false
		}
		// slices.Delete zeroes the vacated slot, so the backing array stops referencing child.
		c.children = slices.Delete(c.children, i, i+1)
		return true
	}
}

func (c *deadlineCtx) Deadline() (time.Time, bool) {
	return c.reportedDeadline, true
}

// mockContext is the context that WithDeadline, WithTimeout, and their Cause variants return. Its
// Done, Err, and Value come from std, the context.WithCancel(c) that newMockCtx creates. std
// registers with c through c.AfterFunc, so it is canceled with c's error and cause before the
// call that cancels c returns. Stdlib finds std through Done and Value and attaches derived
// contexts to it directly, also through layers that do not cancel, such as context.WithValue, so
// they are done when std is.
type mockContext struct {
	std context.Context
	c   *deadlineCtx
}

// mockContextKey is the Value key under which a mockContext returns itself, so newMockCtx can find
// the nearest mock context behind layers such as context.WithValue.
type mockContextKey struct{}

func (v *mockContext) Deadline() (time.Time, bool) {
	d, ok := v.c.Deadline()
	v.c.mock.warnForeignDeadlineRead(d)
	return d, ok
}

// warnForeignDeadlineRead logs a warning through the TestingT, so that WithLogger does not hide it, at
// the first read of a mock deadline d from a package other than m.pkg and quartz. Code there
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
	// Skip runtime.Callers, warnForeignDeadlineRead, mockContext.Deadline, and the reader.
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
// parent is, but c may learn of its parent's cancellation from a goroutine. Only the cancellation
// of the mock context that c registered with reaches c on the canceling goroutine. A cancellation
// that starts anywhere else, such as at a parent from the context package or at a layer between c
// and that mock context, reaches c from a goroutine, as does one that happened before c
// registered. Value is included because context.Cause reads the cause through it. A Done channel
// obtained before the parent was canceled closes when that goroutine runs.
func (v *mockContext) Done() <-chan struct{} {
	v.checkParent()
	return v.std.Done()
}

func (v *mockContext) Value(key any) any {
	if key == (mockContextKey{}) {
		return v
	}
	v.checkParent()
	return v.std.Value(key)
}

func (v *mockContext) Err() error {
	v.checkParent()
	return v.std.Err()
}

// checkParent cancels c if its parent is done, then waits for std if c is done. std is canceled
// after c: by the goroutine that canceled c, or by a goroutine that c.AfterFunc starts if c was
// canceled after context.WithCancel found c's Done open but before it called c.AfterFunc. Without
// the wait, Err could return nil after the parent's cancel returned, because c.checkParent returns
// at once while the parent's AfterFunc goroutine is canceling c.
func (v *mockContext) checkParent() {
	v.c.checkParent()
	select {
	case <-v.c.done:
		<-v.std.Done()
	default:
	}
}

// Done, Err, and Value report c's own state without checking the parent; mockContext checks it.
func (c *deadlineCtx) Done() <-chan struct{} {
	return c.done
}

func (c *deadlineCtx) Value(key any) any {
	return c.inner.Value(key)
}

func (c *deadlineCtx) Err() error {
	c.mock.mu.Lock()
	defer c.mock.mu.Unlock()
	return c.err
}

func (c *deadlineCtx) next() time.Time {
	return c.deadline
}

func (c *deadlineCtx) fire(_ time.Time) {
	c.cancel(context.DeadlineExceeded, c.cause)
	// Advance().MustWait() waits for fire, so wait for mock descendants that other goroutines are
	// still canceling.
	<-c.finished
}

// checkParent cancels c if its parent is done. A canceled c returns without reading the parent:
// cancel reads the parent again, and each read checks the grandparent the same way, so reading a
// canceled chain of mock contexts would cost parent reads exponential in its depth.
func (c *deadlineCtx) checkParent() {
	select {
	case <-c.done:
		return
	default:
	}
	if c.parent.Err() != nil {
		c.cancel(context.Canceled, nil)
	}
}

// cancel cancels c and the contexts registered with it, then unregisters them from their parents.
// It matches stdlib cancelCtx.cancel(): a nil cause defaults to err. If the parent is already done,
// its error and cause win, as they do when stdlib propagates cancellation.
func (c *deadlineCtx) cancel(err, cause error) {
	var stops []func() bool
	c.cancelTree(err, cause, &stops)
	for _, stop := range stops {
		stop()
	}
}

// cancelTree cancels c, then the contexts registered with it, and closes finished once they are
// done. It appends the functions that unregister c and its mock descendants from their parents to
// stops instead of calling them: they call into the parents, which can block in user code, and
// callers of cancel() and fire wait for finished.
//
// cancelTree takes mock.mu. It reads the parent's error and cause before that, because parent.Err()
// also takes mock.mu when parent is a context from this Mock.
func (c *deadlineCtx) cancelTree(err, cause error, stops *[]func() bool) {
	if perr := c.parent.Err(); perr != nil {
		err, cause = perr, context.Cause(c.parent)
	}
	if cause == nil {
		cause = err
	}
	c.mock.mu.Lock()
	if c.err != nil {
		c.mock.mu.Unlock()
		return
	}
	c.err = err
	c.mock.removeEventLocked(c)
	c.innerCancel(cause)
	close(c.done)
	stop := c.stopParent
	afterFuncs := c.afterFuncs
	c.afterFuncs = nil
	children := c.children
	c.children = nil
	c.mock.mu.Unlock()
	// Without mock.mu: derived contexts call c.Err() while canceling. std goes first: children
	// read c through its view, which waits for std, and a stdlib layer between c and a child is
	// canceled through std.
	for _, a := range afterFuncs {
		a.f()
	}
	// A child whose parent is canceled is part of this cancellation. If another goroutine is
	// already canceling it, for example stdlib's AfterFunc goroutine for a layer that std just
	// canceled, it is pending: finished waits for it. Waiting here instead could deadlock, because
	// reading a child's parent can cancel an ancestor whose tree this goroutine is already running.
	// A child behind a layer that does not cancel with c, such as context.WithoutCancel, is not
	// part of it even when it is being canceled.
	var pending []*deadlineCtx
	for _, child := range children {
		// This goroutine calls Err and Value of the layers between c and child, here and through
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
		close(c.finished)
	} else {
		go func() {
			for _, child := range pending {
				<-child.finished
			}
			close(c.finished)
		}()
	}
	if stop != nil {
		*stops = append(*stops, stop)
	}
}

// canceling reports whether c is canceled and its finished channel is still open.
func (c *deadlineCtx) canceling() bool {
	select {
	case <-c.finished:
		return false
	default:
	}
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}
