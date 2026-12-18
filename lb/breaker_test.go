package main

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock lets tests move time forward without sleeping.
type fakeClock struct{ t time.Time }

func newFakeClock() *fakeClock               { return &fakeClock{t: time.Unix(1_700_000_000, 0)} }
func (c *fakeClock) Now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

const testCooldown = 5 * time.Second

// newTestBreaker returns a breaker that opens after 3 failures in a row.
func newTestBreaker() (*breaker, *fakeClock) {
	clk := newFakeClock()
	c := newBreaker("test:1", 3, testCooldown)
	c.now = clk.Now
	return c, clk
}

func fail(c *breaker, n int) {
	for range n {
		c.failure()
	}
}

func TestBreakerStartsClosed(t *testing.T) {
	c, _ := newTestBreaker()
	if !c.usable() || !c.tryAcquire() || c.current() != circuitClosed {
		t.Error("a new breaker should let requests through")
	}
}

func TestBreakerOpensAfterThresholdFailuresInARow(t *testing.T) {
	c, _ := newTestBreaker()
	fail(c, 2)
	if c.current() != circuitClosed || !c.usable() {
		t.Fatal("2 failures should not open the circuit")
	}
	c.failure()
	if c.current() != circuitOpen {
		t.Fatal("3 failures in a row should open the circuit")
	}
	if c.usable() || c.tryAcquire() {
		t.Error("an open circuit let a request through")
	}
}

func TestBreakerSuccessResetsTheFailureStreak(t *testing.T) {
	c, _ := newTestBreaker()
	fail(c, 2)
	c.success()
	fail(c, 2)
	if c.current() != circuitClosed {
		t.Error("failures separated by a success were counted as one streak")
	}
	c.failure()
	if c.current() != circuitOpen {
		t.Error("3 failures in a row after the success should open the circuit")
	}
}

func TestBreakerStaysOpenUntilTheCooldownEnds(t *testing.T) {
	c, clk := newTestBreaker()
	fail(c, 3)
	clk.advance(testCooldown - time.Millisecond)
	if c.usable() || c.tryAcquire() {
		t.Fatal("the circuit let a request through before the cooldown ended")
	}
	clk.advance(time.Millisecond)
	if !c.usable() {
		t.Error("the backend should be due a trial once the cooldown ends")
	}
}

func TestBreakerAllowsExactlyOneTrial(t *testing.T) {
	c, clk := newTestBreaker()
	fail(c, 3)
	clk.advance(testCooldown)
	if !c.tryAcquire() {
		t.Fatal("the first request after the cooldown should be the trial")
	}
	if c.current() != circuitHalfOpen {
		t.Errorf("state %v, want half-open", c.current())
	}
	if c.usable() || c.tryAcquire() {
		t.Error("a second request was let through while the trial is in flight")
	}
}

func TestBreakerClosesWhenTheTrialSucceeds(t *testing.T) {
	c, clk := newTestBreaker()
	fail(c, 3)
	clk.advance(testCooldown)
	c.tryAcquire()
	c.success()
	if c.current() != circuitClosed || !c.usable() {
		t.Fatal("a successful trial should close the circuit")
	}
	fail(c, 2)
	if c.current() != circuitClosed {
		t.Error("the failure count was not reset when the circuit closed")
	}
}

func TestBreakerReopensWhenTheTrialFails(t *testing.T) {
	c, clk := newTestBreaker()
	fail(c, 3)
	clk.advance(testCooldown)
	c.tryAcquire()
	c.failure()
	if c.current() != circuitOpen {
		t.Fatal("a failed trial should open the circuit again")
	}
	clk.advance(testCooldown - time.Millisecond)
	if c.usable() {
		t.Error("the new cooldown should start when the trial fails")
	}
	clk.advance(time.Millisecond)
	if !c.tryAcquire() {
		t.Error("another trial should be allowed after the second cooldown")
	}
}

// A trial whose client hung up learned nothing, so another may start at once.
func TestBreakerReleaseGivesTheTrialBack(t *testing.T) {
	c, clk := newTestBreaker()
	fail(c, 3)
	clk.advance(testCooldown)
	c.tryAcquire()
	c.release()
	if !c.tryAcquire() {
		t.Error("the trial was not given back")
	}
}

func TestBreakerReleaseDoesNothingWhenClosed(t *testing.T) {
	c, _ := newTestBreaker()
	fail(c, 2)
	c.release()
	c.failure()
	if c.current() != circuitOpen {
		t.Error("release changed the failure count of a closed circuit")
	}
}

// If a trial never reports back, the backend must not be shut out for good.
func TestBreakerGivesUpOnATrialThatNeverReports(t *testing.T) {
	c, clk := newTestBreaker()
	fail(c, 3)
	clk.advance(testCooldown)
	c.tryAcquire() // the trial, which is then lost
	clk.advance(testCooldown - time.Millisecond)
	if c.tryAcquire() {
		t.Fatal("a second trial started while the first could still report")
	}
	clk.advance(time.Millisecond)
	if !c.tryAcquire() {
		t.Error("the lost trial was never given up on")
	}
}

// A request sent before the circuit opened can fail or succeed after it
// opened. Neither tells us anything new about the backend.
func TestBreakerIgnoresLateResultsWhileOpen(t *testing.T) {
	c, clk := newTestBreaker()
	fail(c, 3)
	clk.advance(2 * time.Second)
	c.failure() // a late failure must not extend the cooldown
	c.success() // a late success must not close the circuit
	if c.current() != circuitOpen {
		t.Fatalf("state %v, want open", c.current())
	}
	clk.advance(testCooldown - 2*time.Second)
	if !c.usable() {
		t.Error("the cooldown was extended by a late failure")
	}
}

// Many requests arrive at the moment the cooldown ends. One is the trial.
func TestBreakerOnlyOneConcurrentCallerGetsTheTrial(t *testing.T) {
	c, clk := newTestBreaker()
	fail(c, 3)
	clk.advance(testCooldown) // the clock is frozen from here on

	const callers = 50
	var granted atomic.Int32
	var ready, done sync.WaitGroup
	start := make(chan struct{})
	ready.Add(callers)
	done.Add(callers)
	for range callers {
		go func() {
			defer done.Done()
			ready.Done()
			<-start
			if c.tryAcquire() {
				granted.Add(1)
			}
		}()
	}
	ready.Wait()
	close(start)
	done.Wait()
	if n := granted.Load(); n != 1 {
		t.Errorf("%d callers got the trial, want exactly 1", n)
	}
}

// A mix of everything at once, for the race detector. Run with -race.
func TestBreakerIsSafeUnderConcurrency(t *testing.T) {
	c := newBreaker("test:1", 3, time.Millisecond)
	var wg sync.WaitGroup
	for g := range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range 2000 {
				c.usable()
				if c.tryAcquire() {
					switch (i + g) % 3 {
					case 0:
						c.failure()
					case 1:
						c.success()
					default:
						c.release()
					}
				}
			}
		}()
	}
	wg.Wait()
}
