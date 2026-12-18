package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// feed gives a tracker a string of check results ('p' passed, 'f' failed),
// starting from a backend that is down, and returns its state after each one:
// 'U' up, 'D' down.
func feed(h *healthTracker, results string) string {
	alive := false
	out := make([]byte, 0, len(results))
	for _, c := range results {
		alive = h.observe(c == 'p', alive)
		if alive {
			out = append(out, 'U')
		} else {
			out = append(out, 'D')
		}
	}
	return string(out)
}

func TestHealthTrackerThresholds(t *testing.T) {
	// fall = 3, rise = 2
	tests := []struct {
		name, results, want string
	}{
		{"first pass brings it up at once", "p", "U"},
		{"first failure keeps it down", "f", "D"},
		{"one failure does not take it down", "pfp", "UUU"},
		{"three failures in a row take it down", "pfff", "UUUD"},
		{"a pass resets the failure streak", "pffpff", "UUUUUU"},
		{"two passes in a row bring it back", "pfffpp", "UUUDDU"},
		{"a failure resets the pass streak", "pfffpfpp", "UUUDDDDU"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h := &healthTracker{fall: 3, rise: 2}
			if got := feed(h, tt.results); got != tt.want {
				t.Errorf("results %q: states %q, want %q", tt.results, got, tt.want)
			}
		})
	}
}

// With fall = 1 and rise = 1 the last check always wins, as before.
func TestHealthTrackerWithThresholdsOfOne(t *testing.T) {
	h := &healthTracker{fall: 1, rise: 1}
	if got, want := feed(h, "pffpfp"), "UDDUDU"; got != want {
		t.Errorf("states %q, want %q", got, want)
	}
}

// flakyBackend is a test server whose /health answer the test controls.
type flakyBackend struct {
	*httptest.Server
	healthy atomic.Bool
}

func newFlakyBackend(t *testing.T) *flakyBackend {
	t.Helper()
	f := &flakyBackend{}
	f.healthy.Store(true)
	f.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/health" && !f.healthy.Load() {
			http.Error(w, "sick", http.StatusInternalServerError)
			return
		}
		fmt.Fprint(w, "ok")
	}))
	t.Cleanup(f.Close)
	return f
}

// checkerFor builds a one-backend pool and a health checker with fall = 3,
// rise = 2, and runs the first check, which brings the backend up.
func checkerFor(t *testing.T, f *flakyBackend) (*Backend, *healthChecker) {
	t.Helper()
	b := newBackend(f.URL)
	pool := newPool([]*Backend{b}, strategies["round-robin"])
	hc := newHealthChecker(pool, 3, 2)
	hc.round()
	if !b.alive.Load() {
		t.Fatal("backend should be up after the first successful check")
	}
	return b, hc
}

// This is the flap seen in the load test: one failed check took a healthy
// backend out of rotation for several seconds.
func TestOneFailedCheckDoesNotEjectABackend(t *testing.T) {
	f := newFlakyBackend(t)
	b, hc := checkerFor(t, f)

	f.healthy.Store(false)
	hc.round() // the one bad check
	if !b.alive.Load() {
		t.Fatal("one failed check took the backend down")
	}
	f.healthy.Store(true)
	for range 5 {
		hc.round()
		if !b.alive.Load() {
			t.Fatal("backend went down after it had already recovered")
		}
	}
}

func TestBackendIsEjectedAfterThreeFailedChecks(t *testing.T) {
	f := newFlakyBackend(t)
	b, hc := checkerFor(t, f)

	f.healthy.Store(false)
	for i := 1; i <= 2; i++ {
		hc.round()
		if !b.alive.Load() {
			t.Fatalf("backend went down after %d failed checks, want 3", i)
		}
	}
	hc.round()
	if b.alive.Load() {
		t.Error("backend is still up after 3 failed checks in a row")
	}
}

func TestBackendReturnsAfterTwoPassedChecks(t *testing.T) {
	f := newFlakyBackend(t)
	b, hc := checkerFor(t, f)

	f.healthy.Store(false)
	for range 3 {
		hc.round()
	}
	if b.alive.Load() {
		t.Fatal("backend should be down")
	}

	f.healthy.Store(true)
	hc.round()
	if b.alive.Load() {
		t.Fatal("backend came back after one passed check, want 2")
	}
	hc.round()
	if !b.alive.Load() {
		t.Error("backend is still down after 2 passed checks in a row")
	}
}

// The alive flag can be changed behind the tracker's back. If it is turned
// off while checks keep passing, the backend must still earn 2 passes in a row
// before coming back, and not count earlier passes.
func TestBackendTurnedOffElsewhereNeedsTwoPassedChecks(t *testing.T) {
	f := newFlakyBackend(t)
	b, hc := checkerFor(t, f)

	b.alive.Store(false)
	hc.round()
	if b.alive.Load() {
		t.Fatal("backend came back after one passed check, want 2")
	}
	hc.round()
	if !b.alive.Load() {
		t.Error("backend is still down after 2 passed checks in a row")
	}
}
