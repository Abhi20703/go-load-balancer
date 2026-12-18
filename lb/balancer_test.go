package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

// fakeBackends makes n alive backends that are never contacted: these tests
// only look at which backend a strategy picks.
func fakeBackends(n int) []*Backend {
	var bs []*Backend
	for i := range n {
		b := newBackend(fmt.Sprintf("http://10.1.0.%d:9000", i+1))
		b.alive.Store(true)
		bs = append(bs, b)
	}
	return bs
}

func TestPickSkipsDeadBackends(t *testing.T) {
	for name, mk := range strategies {
		t.Run(name, func(t *testing.T) {
			bs := fakeBackends(4)
			bs[0].alive.Store(false)
			bs[2].alive.Store(false)
			bal := mk(bs)
			for i := range 500 {
				r := httptest.NewRequest("GET", "/", nil)
				r.RemoteAddr = fmt.Sprintf("10.0.0.%d:1", i%250)
				b := bal.Pick(r)
				if b == nil || !b.alive.Load() {
					t.Fatalf("pick %d returned %v, want an alive backend", i, b)
				}
			}
			bs[1].alive.Store(false)
			bs[3].alive.Store(false)
			if b := bal.Pick(httptest.NewRequest("GET", "/", nil)); b != nil {
				t.Errorf("everything is down, but got %v", b.URL.Host)
			}
		})
	}
}

// Pick runs on every request goroutine while health checks flip alive flags.
// Run with -race.
func TestPickIsSafeUnderConcurrency(t *testing.T) {
	for name, mk := range strategies {
		t.Run(name, func(t *testing.T) {
			bs := fakeBackends(5)
			bal := mk(bs)
			var wg sync.WaitGroup
			for g := range 8 {
				wg.Add(1)
				go func() {
					defer wg.Done()
					r := httptest.NewRequest("GET", "/", nil)
					r.RemoteAddr = fmt.Sprintf("10.0.0.%d:1", g)
					for i := range 2000 {
						if b := bal.Pick(r); b != nil {
							b.active.Add(1)
							b.active.Add(-1)
						}
						if i%100 == 0 {
							bs[g%len(bs)].alive.Store(i%200 == 0)
						}
					}
				}()
			}
			wg.Wait()
		})
	}
}

// A backend whose circuit is open gets no requests, whatever the strategy.
func TestPickSkipsBackendsWithAnOpenCircuit(t *testing.T) {
	for name, mk := range strategies {
		t.Run(name, func(t *testing.T) {
			bs := fakeBackends(3)
			clk := newFakeClock() // frozen, so the cooldown never ends
			bs[0].breaker = newBreaker("a", 2, time.Minute)
			bs[0].breaker.now = clk.Now
			bs[0].breaker.failure()
			bs[0].breaker.failure()
			if bs[0].breaker.current() != circuitOpen {
				t.Fatal("circuit should be open")
			}
			bal := mk(bs)
			for i := range 300 {
				r := httptest.NewRequest("GET", "/", nil)
				r.RemoteAddr = fmt.Sprintf("10.0.0.%d:1", i%250)
				if b := bal.Pick(r); b == bs[0] || b == nil {
					t.Fatalf("pick %d returned %v, want a backend with a closed circuit", i, b)
				}
			}
		})
	}
}

// A retried request must not go back to the backend that just failed it,
// even when that backend's circuit is still closed.
func TestPickSkipsTheBackendARetryFailedOn(t *testing.T) {
	for name, mk := range strategies {
		t.Run(name, func(t *testing.T) {
			bs := fakeBackends(3)
			bal := mk(bs)
			for i := range 300 {
				r := httptest.NewRequest("GET", "/", nil)
				r.RemoteAddr = fmt.Sprintf("10.0.0.%d:1", i%250)
				failed := bs[i%3]
				r = r.WithContext(context.WithValue(r.Context(), retriedFrom{}, failed))
				if b := bal.Pick(r); b == failed || b == nil {
					t.Fatalf("pick %d returned %v, want a backend other than %s", i, b, failed.URL.Host)
				}
			}
		})
	}
}

// When one backend is down, the survivors must split its traffic evenly.
// Regression test: the backend right after the dead one used to get a double
// share (1000 / 0 / 2000 in the load test instead of 1500 / 0 / 1500).
func TestDeadBackendShareIsSplitEvenly(t *testing.T) {
	for _, name := range []string{"round-robin", "least-conn"} {
		t.Run(name, func(t *testing.T) {
			bs := fakeBackends(3)
			bs[1].alive.Store(false)
			bal := strategies[name](bs)
			r := httptest.NewRequest("GET", "/", nil)
			got := map[*Backend]int{}
			for range 300 {
				got[bal.Pick(r)]++
			}
			if got[bs[0]] != 150 || got[bs[1]] != 0 || got[bs[2]] != 150 {
				t.Errorf("a=%d b=%d c=%d, want 150 / 0 / 150", got[bs[0]], got[bs[1]], got[bs[2]])
			}
		})
	}
}

func TestWeightedRoundRobinFollowsWeights(t *testing.T) {
	bs := fakeBackends(3)
	bs[0].Weight, bs[1].Weight, bs[2].Weight = 5, 1, 1
	bal := NewWeightedRoundRobin(bs)
	r := httptest.NewRequest("GET", "/", nil)

	// Every 7 picks (5+1+1) is one full cycle with exactly the right shares.
	for cycle := range 100 {
		got := map[*Backend]int{}
		for range 7 {
			got[bal.Pick(r)]++
		}
		if got[bs[0]] != 5 || got[bs[1]] != 1 || got[bs[2]] != 1 {
			t.Fatalf("cycle %d: a=%d b=%d c=%d, want 5/1/1", cycle, got[bs[0]], got[bs[1]], got[bs[2]])
		}
	}
}

func TestP2CPrefersTheLessBusyBackend(t *testing.T) {
	bs := fakeBackends(3)
	bs[0].active.Store(100) // a is swamped
	bal := NewP2C(bs)
	r := httptest.NewRequest("GET", "/", nil)
	got := map[*Backend]int{}
	for range 3000 {
		got[bal.Pick(r)]++
	}
	// a can only be picked when paired with itself, which cannot happen.
	if got[bs[0]] != 0 {
		t.Errorf("busy backend was picked %d times, want 0", got[bs[0]])
	}
	// b and c are equally idle, so they share the load.
	for _, b := range bs[1:] {
		if got[b] < 1200 || got[b] > 1800 {
			t.Errorf("%s got %d of 3000, want about 1500", b.URL.Host, got[b])
		}
	}
}

// ---- consistent hashing ----

func keys(n int) []string {
	ks := make([]string, n)
	for i := range ks {
		ks[i] = fmt.Sprintf("user-%d", i)
	}
	return ks
}

func TestConsistentHashIsSticky(t *testing.T) {
	ring := NewConsistentHash(fakeBackends(5), 150, KeyByClientIP)
	for _, k := range keys(1000) {
		first := ring.Get(k)
		for range 3 {
			if ring.Get(k) != first {
				t.Fatalf("key %q moved between calls", k)
			}
		}
	}
}

func TestConsistentHashSpreadsKeysEvenly(t *testing.T) {
	const n, total = 5, 20000
	ring := NewConsistentHash(fakeBackends(n), 150, KeyByClientIP)
	count := map[*Backend]int{}
	for _, k := range keys(total) {
		count[ring.Get(k)]++
	}
	mean := total / n
	for b, c := range count {
		if c < mean*75/100 || c > mean*125/100 {
			t.Errorf("%s owns %d keys, want within 25%% of %d", b.URL.Host, c, mean)
		}
	}
}

// The reason to use a ring: removing one of N backends moves about 1/N of
// the keys, and only the removed backend's keys. A plain hash(key) % N
// would move almost all of them.
func TestConsistentHashRemovingABackendMovesOnlyItsKeys(t *testing.T) {
	const n, total = 5, 20000
	bs := fakeBackends(n)
	before := NewConsistentHash(bs, 150, KeyByClientIP)
	after := NewConsistentHash(bs[:n-1], 150, KeyByClientIP) // last one removed
	removed := bs[n-1]

	moved := 0
	for _, k := range keys(total) {
		was, is := before.Get(k), after.Get(k)
		if was != removed && was != is {
			t.Fatalf("key %q was on a healthy backend and moved anyway", k)
		}
		if was != is {
			moved++
		}
	}
	// About 1/5 of the keys, give or take.
	if moved < total*10/100 || moved > total*30/100 {
		t.Errorf("%d of %d keys moved, want about %d", moved, total, total/n)
	}
	t.Logf("removing 1 of %d backends moved %.1f%% of keys", n, 100*float64(moved)/total)
}

// A backend that is only marked down behaves the same: its keys go to the
// next alive backend, everyone else stays put.
func TestConsistentHashDeadBackendMovesOnlyItsKeys(t *testing.T) {
	bs := fakeBackends(5)
	ring := NewConsistentHash(bs, 150, KeyByClientIP)
	ks := keys(10000)
	owner := make([]*Backend, len(ks))
	for i, k := range ks {
		owner[i] = ring.Get(k)
	}
	bs[2].alive.Store(false)
	for i, k := range ks {
		now := ring.Get(k)
		if owner[i] != bs[2] && now != owner[i] {
			t.Fatalf("key %q moved from %s to %s while its backend was alive", k, owner[i].URL.Host, now.URL.Host)
		}
		if now == bs[2] {
			t.Fatalf("key %q still goes to the dead backend", k)
		}
	}
}

func TestKeyByClientIPDropsThePort(t *testing.T) {
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = "203.0.113.7:51234"
	if got := KeyByClientIP(r); got != "203.0.113.7" {
		t.Errorf("got %q, want the bare IP", got)
	}
}

// ---- benchmarks: go test -bench Pick -benchmem ----

func BenchmarkPick(b *testing.B) {
	reqs := make([]*http.Request, 1024)
	for i := range reqs {
		reqs[i] = httptest.NewRequest("GET", "/", nil)
		reqs[i].RemoteAddr = fmt.Sprintf("10.%d.%d.1:5000", i/250, i%250)
	}
	for name, mk := range strategies {
		b.Run(name, func(b *testing.B) {
			bal := mk(fakeBackends(8))
			b.ReportAllocs()
			b.RunParallel(func(pb *testing.PB) {
				i := 0
				for pb.Next() {
					bal.Pick(reqs[i%len(reqs)])
					i++
				}
			})
		})
	}
}
