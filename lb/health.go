package main

import (
	"log"
	"net/http"
	"time"
)

// healthTracker turns a stream of health-check results into up/down decisions.
//
// One failed check does not take a backend down, and one passed check does
// not bring it back. A backend needs fall failed checks in a row to be marked
// down, and rise passed checks in a row to be marked up, so a single slow or
// lost check cannot make it flap. With fall = 1 and rise = 1 it behaves like
// a plain "last check wins" health check.
//
// The counters live here, not on the Backend, because only the health-check
// goroutine uses them.
type healthTracker struct {
	fall, rise    int
	fails, passes int // length of the current streak of failed or passed checks
	seen          bool
}

// observe records one check result and returns whether the backend should be
// alive now. alive is its current state, which a failed request can change
// at any time between checks.
func (h *healthTracker) observe(ok, alive bool) bool {
	if !h.seen {
		// The first check decides at once, so startup is not delayed.
		h.seen = true
		return ok
	}
	if ok {
		h.fails = 0
		if alive {
			h.passes = 0
			return true
		}
		h.passes++ // down: count passes toward coming back
		return h.passes >= h.rise
	}
	h.passes = 0
	if !alive {
		h.fails = 0
		return false
	}
	h.fails++ // up: count failures toward going down
	return h.fails < h.fall
}

// healthChecker asks every backend GET /health and applies the thresholds.
type healthChecker struct {
	pool     *Pool
	client   *http.Client
	trackers []healthTracker // one per backend, in the same order
}

func newHealthChecker(p *Pool, fall, rise int) *healthChecker {
	hc := &healthChecker{
		pool:     p,
		client:   &http.Client{Timeout: time.Second},
		trackers: make([]healthTracker, len(p.backends)),
	}
	for i := range hc.trackers {
		hc.trackers[i] = healthTracker{fall: fall, rise: rise}
	}
	return hc
}

// round checks every backend once.
func (hc *healthChecker) round() {
	for i, b := range hc.pool.backends {
		ok := isHealthy(hc.client, b)
		alive := b.alive.Load()
		if want := hc.trackers[i].observe(ok, alive); want != alive {
			b.alive.Store(want)
			log.Printf("%s is %s", b.URL.Host, upOrDown(want))
		}
	}
}

// run checks all backends now, and then again every interval.
func (hc *healthChecker) run(interval time.Duration) {
	for {
		hc.round()
		time.Sleep(interval)
	}
}

func isHealthy(client *http.Client, b *Backend) bool {
	resp, err := client.Get(b.URL.String() + "/health")
	if err != nil {
		return false
	}
	resp.Body.Close()
	return resp.StatusCode == http.StatusOK
}

func upOrDown(ok bool) string {
	if ok {
		return "up"
	}
	return "down"
}
