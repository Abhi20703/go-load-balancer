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
// a backend that is not usable (see Backend.usable) or the one that excluded(r)
// names, and returns nil when there is none.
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

// aliveOf returns the backends that are usable right now, except skip (the
// backend a retried request has just failed on; nil for none), using buf as
// storage. It is a snapshot: health checks and circuit breakers can change
// while a strategy picks, so a strategy must choose from one snapshot, not
// re-read the state. Callers pass a small array on their stack (buf[:0]) to
// avoid allocating.
func aliveOf(skip *Backend, backends, buf []*Backend) []*Backend {
	for _, b := range backends {
		if b != skip && b.usable() {
			buf = append(buf, b)
		}
	}
	return buf
}

// RoundRobin hands requests to the alive backends in turn. It rotates over
// the alive backends only, so when one dies its share is split evenly among
// the survivors. (Skipping the dead one while rotating over all of them gives
// the backend after it a double share.)
type RoundRobin struct {
	backends []*Backend
	next     atomic.Uint64
}

func NewRoundRobin(backends []*Backend) *RoundRobin {
	return &RoundRobin{backends: backends}
}

func (rr *RoundRobin) Pick(r *http.Request) *Backend {
	var buf [16]*Backend
	alive := aliveOf(excluded(r), rr.backends, buf[:0])
	if len(alive) == 0 {
		return nil
	}
	return alive[rr.next.Add(1)%uint64(len(alive))]
}

// LeastConn picks the alive backend with the fewest requests in flight.
// Ties are broken by starting at a different alive backend each time, so
// equally busy backends take turns.
type LeastConn struct {
	backends []*Backend
	next     atomic.Uint64
}

func NewLeastConn(backends []*Backend) *LeastConn {
	return &LeastConn{backends: backends}
}

func (lc *LeastConn) Pick(r *http.Request) *Backend {
	var buf [16]*Backend
	alive := aliveOf(excluded(r), lc.backends, buf[:0])
	if len(alive) == 0 {
		return nil
	}
	start := lc.next.Add(1)
	var best *Backend
	for i := range uint64(len(alive)) {
		b := alive[(start+i)%uint64(len(alive))]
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

func (p *P2C) Pick(r *http.Request) *Backend {
	var buf [16]*Backend
	alive := aliveOf(excluded(r), p.backends, buf[:0])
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

func (w *WeightedRoundRobin) Pick(r *http.Request) *Backend {
	skip := excluded(r)
	w.mu.Lock()
	defer w.mu.Unlock()
	best, total := -1, 0
	for i, b := range w.backends {
		if b == skip {
			continue // only for this retry: the backend's score is left alone
		}
		if !b.usable() {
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
