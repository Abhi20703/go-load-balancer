package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// backends starts n test servers that answer with their own name.
func backends(t *testing.T, n int) []*httptest.Server {
	t.Helper()
	var servers []*httptest.Server
	for i := range n {
		name := string(rune('a' + i))
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "hello from %s\n", name)
		}))
		t.Cleanup(s.Close)
		servers = append(servers, s)
	}
	return servers
}

// poolFor builds the pool the way main does: every backend alive, failures retried.
func poolFor(servers []*httptest.Server, strategy string) *Pool {
	var bs []*Backend
	for _, s := range servers {
		b := newBackend(s.URL)
		b.alive.Store(true)
		bs = append(bs, b)
	}
	return newPool(bs, strategies[strategy])
}

// get sends request number i through the pool and returns who answered.
// Each request comes from a different client IP, so the hash strategy
// spreads them instead of sending every one to the same backend.
func get(t *testing.T, pool *Pool, i int) (int, string) {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "/", nil)
	r.RemoteAddr = fmt.Sprintf("10.0.%d.%d:5000", i/250, i%250)
	pool.ServeHTTP(w, r)
	body, _ := io.ReadAll(w.Result().Body)
	return w.Code, strings.TrimSpace(string(body))
}

func TestRequestsAreSpreadEvenly(t *testing.T) {
	// These strategies are exact when requests arrive one at a time.
	for _, name := range []string{"round-robin", "least-conn", "weighted"} {
		t.Run(name, func(t *testing.T) {
			pool := poolFor(backends(t, 3), name)
			seen := map[string]int{}
			for i := range 30 {
				code, body := get(t, pool, i)
				if code != http.StatusOK {
					t.Fatalf("status %d", code)
				}
				seen[body]++
			}
			for _, who := range []string{"a", "b", "c"} {
				if got := seen["hello from "+who]; got != 10 {
					t.Errorf("%s answered %d of 30, want 10", who, got)
				}
			}
		})
	}
}

func TestDeadBackendIsRetried(t *testing.T) {
	for name := range strategies {
		t.Run(name, func(t *testing.T) {
			servers := backends(t, 3)
			pool := poolFor(servers, name)
			servers[1].Close() // b dies, and the pool has not noticed yet

			// 100 requests, so even the random strategy surely reaches b once.
			for i := range 100 {
				if code, body := get(t, pool, i); code != http.StatusOK {
					t.Fatalf("request %d: status %d, %q", i, code, body)
				}
			}
			// Five refused connections in a row open b's circuit (the default).
			if got := pool.backends[1].breaker.current(); got != circuitOpen {
				t.Errorf("b refused every connection, but its circuit is %v", got)
			}
		})
	}
}

func TestAllDownIs503(t *testing.T) {
	for name := range strategies {
		t.Run(name, func(t *testing.T) {
			pool := poolFor(backends(t, 2), name)
			for _, b := range pool.backends {
				b.alive.Store(false)
			}
			if code, _ := get(t, pool, 0); code != http.StatusServiceUnavailable {
				t.Errorf("status %d, want 503", code)
			}
		})
	}
}
