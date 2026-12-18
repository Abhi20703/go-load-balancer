package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
)

// Pool owns the backends and hands every request to its Balancer.
type Pool struct {
	backends []*Backend
	balancer Balancer
}

// newPool wires a strategy to a set of backends and installs the
// failure handler on each backend's proxy.
func newPool(backends []*Backend, strategy func([]*Backend) Balancer) *Pool {
	p := &Pool{backends: backends, balancer: strategy(backends)}
	for _, b := range backends {
		b.Proxy.ErrorHandler = p.failed(b)
	}
	return p
}

func (p *Pool) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b := p.pick(r)
	if b == nil {
		http.Error(w, "no backend available", http.StatusServiceUnavailable)
		return
	}
	b.active.Add(1)
	defer b.active.Add(-1)
	b.Proxy.ServeHTTP(w, r)
}

// pick asks the balancer for a backend and claims the right to send to it.
// A backend whose circuit is open past its cooldown lets one request through
// as a trial; if another request has just taken that place, ask again.
func (p *Pool) pick(r *http.Request) *Backend {
	for range len(p.backends) {
		b := p.balancer.Pick(r)
		if b == nil {
			return nil
		}
		if b.breaker.tryAcquire() {
			return b
		}
	}
	return nil
}

// retriedFrom is the context key under which a retried request remembers the
// backend that just failed it. Its presence also means the request has already
// been retried once, and must not be retried again.
type retriedFrom struct{}

// excluded returns the backend that a retried request must not go to again,
// or nil for a first attempt. Balancers call it so the retry lands elsewhere
// even before the failed backend's circuit has opened.
func excluded(r *http.Request) *Backend {
	if r == nil {
		return nil
	}
	b, _ := r.Context().Value(retriedFrom{}).(*Backend)
	return b
}

// failed handles a request that got no answer from b: count the failure
// against b's circuit breaker, and try the request one more time on another
// backend when that is safe.
func (p *Pool) failed(b *Backend) func(http.ResponseWriter, *http.Request, error) {
	return func(w http.ResponseWriter, r *http.Request, err error) {
		if r.Context().Err() != nil || errors.Is(err, context.Canceled) {
			// The client hung up. That says nothing about the backend, so it is
			// not a failure, and a trial request is given back.
			b.breaker.release()
			return
		}
		log.Printf("%s failed: %v", b.URL.Host, err)
		b.breaker.failure()
		// Retry only when the request never reached the backend: the connection
		// could not even be opened (a "dial" error). After a timeout, the backend
		// may still be doing the work, and a retry would do it twice.
		// Checking for a dial error, not syscall.ECONNREFUSED, works on Windows too.
		var opErr *net.OpError
		neverReached := errors.As(err, &opErr) && opErr.Op == "dial"
		if !neverReached || r.Context().Value(retriedFrom{}) != nil {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		ctx := context.WithValue(r.Context(), retriedFrom{}, b)
		p.ServeHTTP(w, r.WithContext(ctx))
	}
}
