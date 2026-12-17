package main

import (
	"math/rand/v2"
	"net/http"
	"sync"
	"sync/atomic"
)

// Balancer decides which backend answers a request.
//
// Pick must be safe to call from many goroutines at once, must never return
// a backend that is marked down, and returns nil when none is alive.
type Balancer interface {
	Pick(r *http.Request) *Backend
}

// strategies maps the -strategy flag to a constructor. Adding a strategy
// means writing a type with a Pick method and adding one line here.
var strategies = map[string]func([]*Backend) Balancer{
	"round-robin": func(bs []*Backend) Balancer { return NewRoundRobin(bs) },
	"least-conn":  func(bs []*Backend) Balancer { return NewLeastConn(bs) },
	"p2c":         func(bs []*Backend) Balancer { return NewP2C(bs) },
	"weighted":    func(bs []*Backend) Balancer { return NewWeightedRoundRobin(bs) },
	"hash":        func(bs []*Backend) Balancer { return NewConsistentHash(bs, 150, KeyByClientIP) },
}

// RoundRobin hands requests to the backends in turn, skipping the dead ones.
// Weakness: the backend after a dead one gets a double share.
type RoundRobin struct {
	backends []*Backend
	next     atomic.Uint64
}

func NewRoundRobin(backends []*Backend) *RoundRobin {
	return &RoundRobin{backends: backends}
}

func (rr *RoundRobin) Pick(*http.Request) *Backend {
	n := uint64(len(rr.backends))
	start := rr.next.Add(1)
	for i := range n {
		if b := rr.backends[(start+i)%n]; b.alive.Load() {
			return b
		}
	}
	return nil
}

// LeastConn picks the alive backend with the fewest requests in flight.
// It starts looking at a different backend each time, so ties take turns.
type LeastConn struct {
	backends []*Backend
	next     atomic.Uint64
}

func NewLeastConn(backends []*Backend) *LeastConn {
	return &LeastConn{backends: backends}
}

func (lc *LeastConn) Pick(*http.Request) *Backend {
	var best *Backend
	start := lc.next.Add(1)
	for i := range uint64(len(lc.backends)) {
		b := lc.backends[(start+i)%uint64(len(lc.backends))]
		if !b.alive.Load() {
			continue
		}
		if best == nil || b.active.Load() < best.active.Load() {
			best = b
		}
	}
	return best
}

// P2C is "power of two choices": pick two alive backends at random and
// keep the one with fewer requests in flight. It looks at two backends
// instead of all of them, yet balances almost as well as least-conn, and
// many balancers running side by side do not all stampede the same backend.
type P2C struct {
	backends []*Backend
}

func NewP2C(backends []*Backend) *P2C {
	return &P2C{backends: backends}
}

func (p *P2C) Pick(*http.Request) *Backend {
	// A snapshot of who is alive: the alive flags can change while we pick.
	alive := make([]*Backend, 0, 16)
	for _, b := range p.backends {
		if b.alive.Load() {
			alive = append(alive, b)
		}
	}
	switch len(alive) {
	case 0:
		return nil
	case 1:
		return alive[0]
	}
	i := rand.IntN(len(alive))
	j := rand.IntN(len(alive) - 1)
	if j >= i { // j skips over i, so the two choices are different backends
		j++
	}
	a, b := alive[i], alive[j]
	if b.active.Load() < a.active.Load() {
		return b
	}
	return a
}

// WeightedRoundRobin sends traffic in proportion to Backend.Weight, and
// spreads a heavy backend's turns out instead of sending them in a burst.
// This is the "smooth" algorithm nginx uses.
type WeightedRoundRobin struct {
	mu       sync.Mutex
	backends []*Backend
	current  []int // running score of each backend
}

func NewWeightedRoundRobin(backends []*Backend) *WeightedRoundRobin {
	return &WeightedRoundRobin{backends: backends, current: make([]int, len(backends))}
}

func (w *WeightedRoundRobin) Pick(*http.Request) *Backend {
	w.mu.Lock()
	defer w.mu.Unlock()
	best, total := -1, 0
	for i, b := range w.backends {
		if !b.alive.Load() {
			w.current[i] = 0
			continue
		}
		weight := max(b.Weight, 1)
		w.current[i] += weight // every alive backend earns its weight each round
		total += weight
		if best == -1 || w.current[i] > w.current[best] {
			best = i
		}
	}
	if best == -1 {
		return nil
	}
	w.current[best] -= total // the winner pays for the round
	return w.backends[best]
}
