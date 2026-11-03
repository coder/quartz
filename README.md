# Quartz

A Go time testing library for writing deterministic unit tests

Our high level goal is to write unit tests that

1. execute quickly
2. don't flake
3. are straightforward to write and understand

For tests to execute quickly without flakes, we want to focus on _determinism_: the test should run
the same each time, and it should be easy to force the system into a known state (no races) before
executing test assertions. `time.Sleep`, `runtime.Gosched()`, and
polling/[Eventually](https://pkg.go.dev/github.com/stretchr/testify/assert#Eventually) are all
symptoms of an inability to do this easily.

## Usage

### `Clock` interface

In your application code, maintain a reference to a `quartz.Clock` instance to start timers and
tickers, instead of the bare `time` standard library.

```go
import "github.com/coder/quartz"

type Component struct {
	...

	// for testing
	clock quartz.Clock
}
```

Whenever you would call into `time` to start a timer or ticker, call `Component`'s `clock` instead.

In production, set this clock to `quartz.NewReal()` to create a clock that just transparently passes
through to the standard `time` library.

### Mocking

In your tests, you can use a `*Mock` to control the tickers and timers your code under test gets.

```go
import (
	"testing"
	"github.com/coder/quartz"
)

func TestComponent(t *testing.T) {
	mClock := quartz.NewMock(t)
	comp := &Component{
		...
		clock: mClock,
	}
}
```

The `*Mock` clock starts at Jan 1, 2024, 00:00 UTC by default, but you can set any start time you'd like prior to your test.

```go
mClock := quartz.NewMock(t)
mClock.Set(time.Date(2021, 6, 18, 12, 0, 0, 0, time.UTC)) // June 18, 2021 @ 12pm UTC
```

#### Advancing the clock

Once you begin setting timers or tickers, you cannot change the time backward, only advance it
forward. You may continue to use `Set()`, but it is often easier and clearer to use `Advance()`.

For example, with a timer:

```go
fired := false

tmr := mClock.AfterFunc(time.Second, func() {
  fired = true
})
mClock.Advance(time.Second)
```

When you call `Advance()` it immediately moves the clock forward the given amount, and triggers any
tickers or timers that are scheduled to happen at that time. Any triggered events happen on separate
goroutines, so _do not_ immediately assert the results:

```go
fired := false

tmr := mClock.AfterFunc(time.Second, func() {
  fired = true
})
mClock.Advance(time.Second)

// RACE CONDITION, DO NOT DO THIS!
if !fired {
  t.Fatal("didn't fire")
}
```

`Advance()` (and `Set()` for that matter) return an `AdvanceWaiter` object you can use to wait for
all triggered events to complete.

```go
fired := false
// set a test timeout so we don't wait the default `go test` timeout for a failure
ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)

tmr := mClock.AfterFunc(time.Second, func() {
  fired = true
})

w := mClock.Advance(time.Second)
err := w.Wait(ctx)
if err != nil {
  t.Fatal("AfterFunc f never completed")
}
if !fired {
  t.Fatal("didn't fire")
}
```

The construction of waiting for the triggered events and failing the test if they don't complete is
very common, so there is a shorthand:

```go
w := mClock.Advance(time.Second)
err := w.Wait(ctx)
if err != nil {
  t.Fatal("AfterFunc f never completed")
}
```

is equivalent to:

```go
w := mClock.Advance(time.Second)
w.MustWait(ctx)
```

or even more briefly:

```go
mClock.Advance(time.Second).MustWait(ctx)
```

### Advance only to the next event

One important restriction on advancing the clock is that you may only advance forward to the next
timer or ticker event and no further. The following will result in a test failure:

```go
func TestAdvanceTooFar(t *testing.T) {
	ctx, cancel := context.WithTimeout(10*time.Second)
	defer cancel()
	mClock := quartz.NewMock(t)
	var firedAt time.Time
	mClock.AfterFunc(time.Second, func() {
		firedAt := mClock.Now()
	})
	mClock.Advance(2*time.Second).MustWait(ctx)
}
```

This is a deliberate design decision to allow `Advance()` to immediately and synchronously move the
clock forward (even without calling `Wait()` on returned waiter). This helps meet Quartz's design
goals of writing deterministic and easy to understand unit tests. It also allows the clock to be
advanced, deterministically _during_ the execution of a tick or timer function, as explained in the
next sections on Traps.

Advancing multiple events can be accomplished via looping. E.g. if you have a 1-second ticker

```go
for i := 0; i < 10; i++ {
	mClock.Advance(time.Second).MustWait(ctx)
}
```

will advance 10 ticks.

If you don't know or don't want to compute the time to the next event, you can use `AdvanceNext()`.

```go
d, w := mClock.AdvanceNext()
w.MustWait(ctx)
// d contains the duration we advanced
```

`d, ok := Peek()` returns the duration until the next event, if any (`ok` is `true`). You can use
this to advance a specific time, regardless of the tickers and timer events:

```go
desired := time.Minute // time to advance
for desired > 0 {
	p, ok := mClock.Peek()
	if !ok || p > desired {
		mClock.Advance(desired).MustWait(ctx)
		break
	}
	mClock.Advance(p).MustWait(ctx)
	desired -= p
}
```

### Traps

A trap allows you to match specific calls into the library while mocking, block their return,
inspect their arguments, then release them to allow them to return. They help you write
deterministic unit tests even when the code under test executes asynchronously from the test.

You set your traps prior to executing code under test, and then wait for them to be triggered.

```go
func TestTrap(t *testing.T) {
	ctx, cancel := context.WithTimeout(10*time.Second)
	defer cancel()
	mClock := quartz.NewMock(t)
	trap := mClock.Trap().AfterFunc()
	defer trap.Close() // stop trapping AfterFunc calls

	count := 0
	go mClock.AfterFunc(time.Hour, func(){
		count++
	})
	call := trap.MustWait(ctx)
	call.MustRelease(ctx)
	if call.Duration != time.Hour {
		t.Fatal("wrong duration")
	}

	// Now that the async call to AfterFunc has occurred, we can advance the clock to trigger it
	mClock.Advance(call.Duration).MustWait(ctx)
	if count != 1 {
		t.Fatal("wrong count")
	}
}
```

In this test, the trap serves 2 purposes. Firstly, it allows us to capture and assert the duration
passed to the `AfterFunc` call. Secondly, it prevents a race between setting the timer and advancing
it. Since these things happen on different goroutines, if `Advance()` completes before
`AfterFunc()` is called, then the timer never pops in this test.

Any untrapped calls immediately complete using the current time, and calling `Close()` on a trap
causes the mock clock to stop trapping those calls.

You may also `Advance()` the clock between trapping a call and releasing it. The call uses the
current (mocked) time at the moment it is released.

```go
func TestTrap2(t *testing.T) {
	ctx, cancel := context.WithTimeout(10*time.Second)
	defer cancel()
	mClock := quartz.NewMock(t)
	trap := mClock.Trap().Now()
	defer trap.Close() // stop trapping AfterFunc calls

	var logs []string
	done := make(chan struct{})
	go func(clk quartz.Clock){
		defer close(done)
		start := clk.Now()
		phase1()
		p1end := clk.Now()
		logs = append(fmt.Sprintf("Phase 1 took %s", p1end.Sub(start).String()))
		phase2()
		p2end := clk.Now()
		logs = append(fmt.Sprintf("Phase 2 took %s", p2end.Sub(p1end).String()))
	}(mClock)

	// start
	trap.MustWait(ctx).MustRelease(ctx)
	// phase 1
	call := trap.MustWait(ctx)
	mClock.Advance(3*time.Second).MustWait(ctx)
	call.MustRelease(ctx)
	// phase 2
	call = trap.MustWait(ctx)
	mClock.Advance(5*time.Second).MustWait(ctx)
	call.MustRelease(ctx)

	<-done
	// Now logs contains []string{"Phase 1 took 3s", "Phase 2 took 5s"}
}
```

### Tags

When multiple goroutines in the code under test call into the Clock, you can use `tags` to
distinguish them in your traps.

```go
trap := mClock.Trap.Now("foo") // traps any calls that contain "foo"
defer trap.Close()

foo := make(chan time.Time)
go func(){
	foo <- mClock.Now("foo", "bar")
}()
baz := make(chan time.Time)
go func(){
	baz <- mClock.Now("baz")
}()
call := trap.MustWait(ctx)
mClock.Advance(time.Second).MustWait(ctx)
call.MustRelease(ctx)
// call.Tags contains []string{"foo", "bar"}

gotFoo := <-foo // 1s after start
gotBaz := <-baz // ?? never trapped, so races with Advance()
```

Tags appear as an optional suffix on all `Clock` methods (type `...string`) and are ignored entirely
by the real clock. They also appear on all methods on returned timers and tickers.

### Contexts

`Clock` provides `WithDeadline`, `WithDeadlineCause`, `WithTimeout`, and `WithTimeoutCause` methods
that mirror the standard `context` package. With a `*Mock`, contexts created through the clock
expire on mock time:

```go
ctx, cancel := mClock.WithTimeout(context.Background(), 30*time.Second)
defer cancel()

mClock.Advance(30 * time.Second).MustWait(testCtx)
if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
	t.Fatal("expected deadline exceeded")
}
```

The context is also done when its parent is, including when a parent from `context.WithDeadline` or
`context.WithTimeout` reaches its deadline in wall time.

When `cancel()` returns, or `Advance(...).MustWait()` returns after the clock reaches the deadline,
the context is done, and so are the contexts derived from it, so the test can check them right away.
The exceptions are a context from `context.WithoutCancel`, which is never canceled, and a context
derived through a `Context` type with its own `Done` channel, which the `context` package cancels on
another goroutine.

When a cancellation starts at a parent from the `context` package, for example through its cancel
function or its wall-clock deadline, `ctx.Err()` reports it at once, but contexts derived from `ctx`
are canceled a moment later on another goroutine, and a `ctx.Done()` channel obtained earlier closes
only then. Wait on the derived context's `Done()` or on that earlier channel instead of checking the
derived context's `Err()`:

```go
parent, cancelParent := context.WithCancel(context.Background())
ctx, cancel := mClock.WithTimeout(parent, time.Minute)
defer cancel()
child, cancelChild := context.WithCancel(ctx)
defer cancelChild()

cancelParent()
select {
case <-child.Done():
case <-testCtx.Done():
	t.Fatal("timed out waiting for the derived context")
}
```

Contexts still live when the test ends are canceled with cause `quartz.ErrMockClockTestEnded`, and
contexts created after the test ended are returned already canceled with that cause.

Call the returned cancel function as you would for `context.WithTimeout`. It is idempotent and
removes the pending mock event. Cause variants preserve the cause for `context.Cause`.

#### Keep mock contexts inside the code under test

With a `*Mock`, `ctx.Deadline()` returns mock time, or the parent's deadline if earlier, just as
`context.WithDeadline` does. Code that compares deadlines against `time.Now()` treats mock time as
wall time: `net.Dialer` fails at once with `i/o timeout`, while `http.Client.Timeout` and a nested
`context.WithTimeout` follow the mock deadline instead of their own timeout. Keep mock contexts
inside the code under test and pass other packages a context from the `context` package. The `*Mock`
logs one warning (in test output, like other `t.Logf` output) at the first `Deadline` read from a
package other than the one that called `NewMock`, where `foo` and `foo_test` count as one.

Pass a plain context from the `context` package (such as one with a test-wide timeout) to Quartz's
own waits (`AdvanceWaiter.Wait`/`MustWait`, `Trap.Wait`/`MustWait`, `Call.Release`/`MustRelease`).
A mock context expires only when the `*Mock` advances or when a wall-clock parent expires, so by
itself it will not bound a blocked wait in wall time, and an `Advance` that expires the mock context
fails that same wait.

## Recommended Patterns

### Options

We use the Option pattern to inject the mock clock for testing, keeping the call signature in
production clean. The option pattern is compatible with other optional fields as well.

```go
type Option func(*Thing)

// WithTestClock is used in tests to inject a mock Clock
func WithTestClock(clk quartz.Clock) Option {
	return func(t *Thing) {
		t.clock = clk
	}
}

func NewThing(<required args>, opts ...Option) *Thing {
	t := &Thing{
		...
		clock: quartz.NewReal()
	}
	for _, o := range opts {
	  o(t)
	}
	return t
}
```

In tests, this becomes

```go
func TestThing(t *testing.T) {
	mClock := quartz.NewMock(t)
	thing := NewThing(<required args>, WithTestClock(mClock))
	...
}
```

### Tagging convention

Tag your `Clock` method calls as:

```go
func (c *Component) Method() {
	now := c.clock.Now("Component", "Method")
}
```

or

```go
func (c *Component) Method() {
	start := c.clock.Now("Component", "Method", "start")
	...
	end := c.clock.Now("Component", "Method", "end")
}
```

This makes it much less likely that code changes that introduce new components or methods will spoil
existing unit tests.

## Quartz and `testing/synctest`

Go 1.25 made [`testing/synctest`](https://pkg.go.dev/testing/synctest) stable. `synctest.Test` runs
a test function in a "bubble" where the `time` package uses a fake clock. Bubble time advances only
when every goroutine in the bubble is durably blocked: in a send, receive, or `select` on channels
created in the bubble, in `time.Sleep`, in `sync.Cond.Wait`, or in `sync.WaitGroup.Wait` after `Add`
was called in the bubble. A package-level `var wg sync.WaitGroup` cannot be associated with a
bubble, so waiting on it does not count. `synctest.Wait` blocks until every other goroutine in the
bubble is durably blocked. Go 1.27 adds `synctest.Sleep`, which calls `time.Sleep` and then
`synctest.Wait`, and `httptest.NewTestServer`, which serves HTTP over an in-memory network that
works in a bubble.

Which to use:

- If every goroutine in the test starts in the bubble and blocks only in those ways, use `synctest`
  with `quartz.NewReal()`. No `*Mock` is needed.
- If the test does real network I/O, for example against a database, use a `*Mock` outside a
  bubble. On Go 1.27, an HTTP test can instead create an `httptest.NewTestServer` inside the bubble
  and send requests with its `Client()`. A server created outside the bubble crashes the test binary
  with `fatal error: select on synctest channel from outside bubble`.
- If you need traps, or want to move one clock without moving every timer in the bubble, use a
  `*Mock`, inside or outside a bubble.

### `NewReal()` in a bubble

The real clock calls the `time` and `context` packages, so inside a bubble its `Now()`, timers,
tickers, and contexts use bubble time. `ctx.Deadline()` and `time.Now()` both report bubble time, so
the [`Deadline()` caveat](#deadline-reports-wall-time) for `*Mock` contexts does not apply.

```go
func TestTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		clk := quartz.NewReal()
		ctx, cancel := clk.WithTimeout(t.Context(), time.Minute)
		defer cancel()

		time.Sleep(time.Minute) // returns without waiting a wall-clock minute
		synctest.Wait()
		if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
			t.Fatal("expected deadline exceeded")
		}
	})
}
```

### `*Mock` in a bubble

A `*Mock` keeps its own time inside a bubble. Bubble time passing does not advance it, and
`Advance()` does not move bubble time. Mock timers fire and mock contexts expire only when you
advance the mock. Traps work as they do outside a bubble.

Create the `*Mock` with the `t` that `synctest.Test` passes to your function:

```go
synctest.Test(t, func(t *testing.T) {
	mClock := quartz.NewMock(t) // the bubble's t, not the outer test's t
	...
})
```

The `*Mock` registers cleanup functions on its `t`. Cleanup registered on the bubble's `t` runs
inside the bubble. Cleanup registered on the outer `t` runs outside the bubble, where it can operate
on channels created in the bubble and crash the test binary with
`fatal error: close of synctest channel from outside bubble` or
`fatal error: receive on synctest channel from outside bubble`. For example, this happens after any
`NewTimer` fires, even if its channel was read, and for a mock context derived from `t.Context()`,
even if it was canceled.

A parent created inside a bubble with `context.WithTimeout` or `context.WithDeadline` runs on bubble
time. If the test blocks on a mock context that it never advances, bubble time advances to the
parent's deadline and the parent cancels the child without waiting in wall time.

Inside a bubble, test timeouts such as `context.WithTimeout(context.Background(), 10*time.Second)`
in the examples above also run on bubble time. A stuck test gets the timeout error without waiting
10 seconds of wall time, but bubble time that passes for any other reason, such as `time.Sleep` in
the test or real timers in the code under test, also counts toward the timeout. Make the timeout
longer than all the bubble time the test lets pass. With a 10 second timeout,
`time.Sleep(time.Hour)` leaves the timeout expired, and a later `mClock.Advance(...).MustWait(ctx)`
or `trap.MustWait(ctx)` that has to wait fails the test.

### What stops bubble time

`synctest` does not count a goroutine blocked on network I/O, a system call, or a `sync.Mutex` as
durably blocked, so bubble time does not advance while any goroutine in the bubble waits on one. In
a bubble, a 10 millisecond `context.WithTimeout` does not cancel a 1 second query to a real
PostgreSQL server. Run such tests outside a bubble with a `*Mock`: `Advance()` expires mock contexts
while the query is in flight.

## Why another time testing library?

Writing good unit tests for components and functions that use the `time` package is difficult, even
though several open source libraries exist. In building Quartz, we took some inspiration from

- [github.com/benbjohnson/clock](https://github.com/benbjohnson/clock)
- Tailscale's [tstest.Clock](https://github.com/coder/tailscale/blob/main/tstest/clock.go)
- [github.com/aspenmesh/tock](https://github.com/aspenmesh/tock)

Quartz shares the high level design of a `Clock` interface that closely resembles the functions in
the `time` standard library, and a "real" clock passes thru to the standard library in production,
while a mock clock gives precise control in testing.

As mentioned in our introduction, our high level goal is to write unit tests that

1. execute quickly
2. don't flake
3. are straightforward to write and understand

For several reasons, this is a tall order when it comes to code that depends on time, and we found
the existing libraries insufficient for our goals.

### Preventing test flakes

The following example comes from the README from benbjohnson/clock:

```go
mock := clock.NewMock()
count := 0

// Kick off a timer to increment every 1 mock second.
go func() {
	ticker := mock.Ticker(1 * time.Second)
	for {
		<-ticker.C
		count++
	}
}()
runtime.Gosched()

// Move the clock forward 10 seconds.
mock.Add(10 * time.Second)

// This prints 10.
fmt.Println(count)
```

The first race condition is fairly obvious: moving the clock forward 10 seconds may generate 10
ticks on the `ticker.C` channel, but there is no guarantee that `count++` executes before
`fmt.Println(count)`.

The second race condition is more subtle, but `runtime.Gosched()` is the tell. Since the ticker
is started on a separate goroutine, there is no guarantee that `mock.Ticker()` executes before
`mock.Add()`. `runtime.Gosched()` is an attempt to get this to happen, but it makes no hard
promises. On a busy system, especially when running tests in parallel, this can flake, advance the
time 10 seconds first, then start the ticker and never generate a tick.

Let's talk about how Quartz tackles these problems.

In our experience, an extremely common use case is creating a ticker then doing a 2-arm `select`
with ticks in one and context expiring in another, i.e.

```go
t := time.NewTicker(duration)
for {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		err := do()
		if err != nil {
			return err
		}
	}
}
```

In Quartz, we refactor this to be more compact and testing friendly:

```go
t := clock.TickerFunc(ctx, duration, do)
return t.Wait()
```

This affords the mock `Clock` the ability to explicitly know when processing of a tick is finished
because it's wrapped in the function passed to `TickerFunc` (`do()` in this example).

In Quartz, when you advance the clock, you are returned an object you can `Wait()` on to ensure all
ticks and timers triggered are finished. This solves the first race condition in the example.

(As an aside, we still support a traditional standard library-style `Ticker`. You may find it useful
if you want to keep your code as close as possible to the standard library, or if you need to use
the channel in a larger `select` block. In that case, you'll have to find some other mechanism to
sync tick processing to your test code.)

To prevent race conditions related to the starting of the ticker, Quartz allows you to set "traps"
for calls that access the clock.

```go
func TestTicker(t *testing.T) {
	mClock := quartz.NewMock(t)
	trap := mClock.Trap().TickerFunc()
	defer trap.Close() // stop trapping at end
	go runMyTicker(mClock) // async calls TickerFunc()
	call := trap.MustWait(context.Background()) // waits for a call and blocks its return
	call.MustRelease(ctx) // allow the TickerFunc() call to return
	// optionally check the duration using call.Duration
	// Move the clock forward 1 tick
	mClock.Advance(time.Second).MustWait(context.Background())
	// assert results of the tick
}
```

Trapping and then releasing the call to `TickerFunc()` ensures the ticker is started at a
deterministic time, so our calls to `Advance()` will have a predictable effect.

Take a look at `TestExampleTickerFunc` in `example_test.go` for a complete worked example.

### Complex time dependence

Another difficult issue to handle when unit testing is when some code under test makes multiple
calls that depend on the time, and you want to simulate some time passing between them.

A very basic example is measuring how long something took:

```go
var measurement time.Duration
go func(clock quartz.Clock) {
	start := clock.Now()
	doSomething()
	measurement = clock.Since(start)
}(mClock)

// how to get measurement to be, say, 5 seconds?
```

The two calls into the clock happen asynchronously, so we need to be able to advance the clock after
the first call to `Now()` but before the call to `Since()`. Doing this with the libraries we
mentioned above means that you have to be able to mock out or otherwise block the completion of
`doSomething()`.

But, with the trap functionality we mentioned in the previous section, you can deterministically
control the time each call sees.

```go
trap := mClock.Trap().Since()
var measurement time.Duration
go func(clock quartz.Clock) {
	start := clock.Now()
	doSomething()
	measurement = clock.Since(start)
}(mClock)

c := trap.MustWait(ctx)
mClock.Advance(5*time.Second)
c.MustRelease(ctx)
```

We wait until we trap the `clock.Since()` call, which implies that `clock.Now()` has completed, then
advance the mock clock 5 seconds. Finally, we release the `clock.Since()` call. Any changes to the
clock that happen _before_ we release the call will be included in the time used for the
`clock.Since()` call.

As a more involved example, consider an inactivity timeout: we want something to happen if there is
no activity recorded for some period, say 10 minutes in the following example:

```go
type InactivityTimer struct {
	mu sync.Mutex
	activity time.Time
	clock quartz.Clock
}

func (i *InactivityTimer) Start() {
	i.mu.Lock()
	defer i.mu.Unlock()
	next := i.clock.Until(i.activity.Add(10*time.Minute))
	t := i.clock.AfterFunc(next, func() {
		i.mu.Lock()
		defer i.mu.Unlock()
		next := i.clock.Until(i.activity.Add(10*time.Minute))
		if next == 0 {
			i.timeoutLocked()
			return
		}
		t.Reset(next)
	})
}
```

The actual contents of `timeoutLocked()` doesn't matter for this example, and assume there are other
functions that record the latest `activity`.

We found that some time testing libraries hold a lock on the mock clock while calling the function
passed to `AfterFunc`, resulting in a deadlock if you made clock calls from within.

Others allow this sort of thing, but don't have the flexibility to test edge cases. There is a
subtle bug in our `Start()` function. The timer may pop a little late, and/or some measurable real
time may elapse before `Until()` gets called inside the `AfterFunc`. If there hasn't been activity,
`next` might be negative.

To test this in Quartz, we'll use a trap. We only want to trap the inner `Until()` call, not the
initial one, so to make testing easier we can "tag" the call we want. Like this:

```go
func (i *InactivityTimer) Start() {
	i.mu.Lock()
	defer i.mu.Unlock()
	next := i.clock.Until(i.activity.Add(10*time.Minute))
	t := i.clock.AfterFunc(next, func() {
		i.mu.Lock()
		defer i.mu.Unlock()
		next := i.clock.Until(i.activity.Add(10*time.Minute), "inner")
		if next == 0 {
			i.timeoutLocked()
			return
		}
		t.Reset(next)
	})
}
```

All Quartz `Clock` functions, and functions on returned timers and tickers support zero or more
string tags that allow traps to match on them.

```go
func TestInactivityTimer_Late(t *testing.T) {
	// set a timeout on the test itself, so that if Wait functions get blocked, we don't have to
	// wait for the default test timeout of 10 minutes.
	ctx, cancel := context.WithTimeout(10*time.Second)
	defer cancel()
	mClock := quartz.NewMock(t)
	trap := mClock.Trap.Until("inner")
	defer trap.Close()

	it := &InactivityTimer{
		activity: mClock.Now(),
		clock: mClock,
	}
	it.Start()

	// Trigger the AfterFunc
	w := mClock.Advance(10*time.Minute)
	c := trap.MustWait(ctx)
	// Advance the clock a few ms to simulate a busy system
	mClock.Advance(3*time.Millisecond)
	c.MustRelease(ctx) // Until() returns
	w.MustWait(ctx) // Wait for the AfterFunc to wrap up

	// Assert that the timeoutLocked() function was called
}
```

This test case will fail with our bugged implementation, since the triggered AfterFunc won't call
`timeoutLocked()` and instead will reset the timer with a negative number. The fix is easy, use
`next <= 0` as the comparison.
