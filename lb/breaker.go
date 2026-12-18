package main

import (
	"fmt"
	"log"
	"sync"
	"sync/atomic"
	"time"
)

const (
	defaultBreakerFailures = 5
	defaultBreakerCooldown = 5 * time.Second
)

type breakerState int32

const (
	circuitClosed   breakerState = iota // normal: requests flow
	circuitOpen                         // too many failures: no requests until the cooldown ends
	circuitHalfOpen                     // cooldown over: one trial request decides what happens next
)

func (s breakerState) String() string {
	switch s {
	case circuitClosed:
		return "closed"
	case circuitOpen:
		return "open"
	}
	return "half-open"
}

// breaker is a circuit breaker for one backend. It watches real requests,
// where the health check only polls /health.
//
//	closed    requests flow. threshold failures in a row open the circuit.
//	open      no requests for cooldown. Then the next request is a trial.
//	half-open exactly one trial request is in flight. If it gets an answer,
//	          the circuit closes. If it fails, the circuit opens again.
//
// A failure is a request that got no answer from the backend: a refused
// connection, a timeout, a reset. Any HTTP answer, even a 500, counts as
// the backend being alive. A client that hangs up counts as nothing.
//
// The state is read without a lock on every request, by usable and
// tryAcquire's fast path. The lock only serializes state changes.
type breaker struct {
	name      string
	threshold int32
	cooldown  time.Duration
	now       func() time.Time // replaced by a fake clock in tests

	state   atomic.Int32 // a breakerState
	retryAt atomic.Int64 // unix nanoseconds. When open: the end of the cooldown. When half-open: when the trial is given up on.
	fails   atomic.Int32 // failures in a row while closed

	mu sync.Mutex // held while the state changes
}

func newBreaker(name string, threshold int, cooldown time.Duration) *breaker {
	return &breaker{name: name, threshold: int32(threshold), cooldown: cooldown, now: time.Now}
}

func (c *breaker) current() breakerState { return breakerState(c.state.Load()) }

// usable reports whether a request may be sent now, without claiming anything.
// Balancers use it to skip backends. A backend that is open past its cooldown
// is usable, because it is due a trial request.
func (c *breaker) usable() bool {
	if c.current() == circuitClosed {
		return true
	}
	return c.now().UnixNano() >= c.retryAt.Load()
}

// tryAcquire asks permission to send a request. When the circuit is closed
// the answer is always yes. When it is open past its cooldown, exactly one
// caller gets yes and becomes the trial; everyone else gets no until the
// trial is over. If a trial never reports back, it is given up on after
// another cooldown, so a lost report cannot shut a backend out for good.
func (c *breaker) tryAcquire() bool {
	if c.current() == circuitClosed {
		return true
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current() == circuitClosed {
		return true
	}
	now := c.now()
	if now.UnixNano() < c.retryAt.Load() {
		return false
	}
	c.state.Store(int32(circuitHalfOpen))
	c.retryAt.Store(now.Add(c.cooldown).UnixNano())
	log.Printf("%s circuit half-open: sending one trial request", c.name)
	return true
}

// success records that the backend answered.
func (c *breaker) success() {
	if c.current() == circuitClosed {
		if c.fails.Load() != 0 {
			c.fails.Store(0)
		}
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.current() {
	case circuitHalfOpen: // the trial passed
		c.state.Store(int32(circuitClosed))
		c.fails.Store(0)
		log.Printf("%s circuit closed: the trial request succeeded", c.name)
	case circuitClosed:
		c.fails.Store(0)
	}
	// Open: this is the answer to a request sent before the circuit opened.
	// It does not show the backend has recovered, so it is ignored.
}

// failure records a request that got no answer from the backend.
func (c *breaker) failure() {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch c.current() {
	case circuitClosed:
		if n := c.fails.Add(1); n >= c.threshold {
			c.trip(fmt.Sprintf("%d failures in a row", n))
		}
	case circuitHalfOpen:
		c.trip("the trial request failed")
	}
	// Open: a request sent before the circuit opened has failed late.
	// The cooldown is not extended.
}

// trip opens the circuit. The caller holds the lock.
func (c *breaker) trip(reason string) {
	c.state.Store(int32(circuitOpen))
	c.fails.Store(0)
	c.retryAt.Store(c.now().Add(c.cooldown).UnixNano())
	log.Printf("%s circuit open: %s, next trial in %v", c.name, reason, c.cooldown)
}

// release gives back a trial that never learned anything about the backend,
// because the client hung up. Another trial may start at once.
func (c *breaker) release() {
	if c.current() != circuitHalfOpen {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current() == circuitHalfOpen {
		c.state.Store(int32(circuitOpen))
		c.retryAt.Store(c.now().UnixNano())
	}
}
