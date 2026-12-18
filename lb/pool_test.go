package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// dropper is a test server that either answers or, when drop is set, closes
// the connection without a word. The proxy sees that as a failed request
// that did reach the backend, so it is not retried.
type dropper struct {
	*httptest.Server
	drop atomic.Bool
}

func newDropper(t *testing.T) *dropper {
	t.Helper()
	d := &dropper{}
	d.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if d.drop.Load() {
			if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
				conn.Close()
			}
			return
		}
		fmt.Fprint(w, "ok")
	}))
	t.Cleanup(d.Close)
	return d
}

// singleBackendPool builds a pool of one backend whose circuit opens after 3
// failures, and whose clock the test controls.
func singleBackendPool(t *testing.T, d *dropper) (*Pool, *Backend, *fakeClock) {
	t.Helper()
	b := newBackend(d.URL)
	b.alive.Store(true)
	clk := newFakeClock()
	b.breaker = newBreaker(b.URL.Host, 3, testCooldown)
	b.breaker.now = clk.Now
	return newPool([]*Backend{b}, strategies["round-robin"]), b, clk
}

func wantCode(t *testing.T, pool *Pool, i, want int) {
	t.Helper()
	if code, body := get(t, pool, i); code != want {
		t.Fatalf("request %d: status %d (%q), want %d", i, code, body, want)
	}
}

func TestCircuitOpensThenRecoversThroughATrial(t *testing.T) {
	d := newDropper(t)
	pool, b, clk := singleBackendPool(t, d)

	d.drop.Store(true)
	for i := range 3 {
		wantCode(t, pool, i, http.StatusBadGateway) // the failures that open the circuit
	}
	if b.breaker.current() != circuitOpen {
		t.Fatalf("circuit is %v after 3 failures, want open", b.breaker.current())
	}
	wantCode(t, pool, 3, http.StatusServiceUnavailable) // open: not even tried

	d.drop.Store(false) // the backend recovers, but the cooldown is not over
	wantCode(t, pool, 4, http.StatusServiceUnavailable)

	clk.advance(testCooldown)
	wantCode(t, pool, 5, http.StatusOK) // the trial
	if b.breaker.current() != circuitClosed {
		t.Errorf("circuit is %v after a successful trial, want closed", b.breaker.current())
	}
	wantCode(t, pool, 6, http.StatusOK)
}

func TestFailedTrialOpensTheCircuitAgain(t *testing.T) {
	d := newDropper(t)
	pool, b, clk := singleBackendPool(t, d)

	d.drop.Store(true)
	for i := range 3 {
		wantCode(t, pool, i, http.StatusBadGateway)
	}
	clk.advance(testCooldown)
	wantCode(t, pool, 3, http.StatusBadGateway) // the trial goes through, and fails
	if b.breaker.current() != circuitOpen {
		t.Fatalf("circuit is %v after a failed trial, want open", b.breaker.current())
	}
	wantCode(t, pool, 4, http.StatusServiceUnavailable)
}

// One bad answer in the middle of good ones must not take a backend out.
func TestOneErrorDoesNotOpenTheCircuit(t *testing.T) {
	d := newDropper(t)
	pool, b, _ := singleBackendPool(t, d)

	for round := range 4 {
		d.drop.Store(true)
		wantCode(t, pool, round*10, http.StatusBadGateway)
		d.drop.Store(false)
		for i := 1; i <= 3; i++ {
			wantCode(t, pool, round*10+i, http.StatusOK)
		}
	}
	if b.breaker.current() != circuitClosed {
		t.Errorf("circuit is %v, want closed", b.breaker.current())
	}
}

// A client that hangs up says nothing about the backend.
func TestClientsHangingUpDoNotOpenTheCircuit(t *testing.T) {
	d := newDropper(t)
	pool, b, _ := singleBackendPool(t, d)

	for range 10 {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		req := httptest.NewRequest("GET", "/", nil).WithContext(ctx)
		pool.ServeHTTP(httptest.NewRecorder(), req)
	}
	if b.breaker.current() != circuitClosed {
		t.Errorf("circuit is %v after 10 canceled requests, want closed", b.breaker.current())
	}
	wantCode(t, pool, 0, http.StatusOK)
}

// The first refused connection is retried on a different backend even though
// the failed backend's circuit is still closed. With hash, the same key would
// otherwise pick the same dead backend again.
func TestRetryGoesToADifferentBackend(t *testing.T) {
	servers := backends(t, 3)
	pool := poolFor(servers, "hash")
	dead := pool.backends[1]
	servers[1].Close()

	ring := pool.balancer.(*ConsistentHash)
	for i := range 1000 {
		if ring.Get(fmt.Sprintf("10.0.%d.%d", i/250, i%250)) != dead {
			continue
		}
		wantCode(t, pool, i, http.StatusOK) // owned by the dead backend, answered by another
		if dead.breaker.current() != circuitClosed {
			t.Error("one failure should not have opened the circuit")
		}
		return
	}
	t.Fatal("no test key hashes to the dead backend")
}

// sequence is a balancer that always offers the same backends in the same order.
type sequence struct {
	order []*Backend
	next  atomic.Int32
}

func (q *sequence) Pick(*http.Request) *Backend {
	i := int(q.next.Add(1)) - 1
	return q.order[min(i, len(q.order)-1)]
}

// While one request is the trial, a request the balancer also offers to that
// backend must go elsewhere, not wait on it. The balancer here offers the
// backend whose trial is taken first, which is what happens when two requests
// pick it at the same moment.
func TestPickLooksElsewhereWhenTheTrialIsTaken(t *testing.T) {
	servers := backends(t, 2)
	var bs []*Backend
	for _, s := range servers {
		b := newBackend(s.URL)
		b.alive.Store(true)
		bs = append(bs, b)
	}
	clk := newFakeClock()
	bs[0].breaker = newBreaker(bs[0].URL.Host, 1, testCooldown)
	bs[0].breaker.now = clk.Now
	bs[0].breaker.failure() // open
	clk.advance(testCooldown)
	if !bs[0].breaker.tryAcquire() { // another request becomes the trial
		t.Fatal("the trial should have been available")
	}

	pool := newPool(bs, func([]*Backend) Balancer { return &sequence{order: bs} })
	if got := pool.pick(httptest.NewRequest("GET", "/", nil)); got != bs[1] {
		t.Errorf("picked %v, want the other backend", got)
	}
}
