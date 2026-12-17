package main

import (
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"time"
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
	b := p.balancer.Pick(r)
	if b == nil {
		http.Error(w, "no backend available", http.StatusServiceUnavailable)
		return
	}
	b.active.Add(1)
	defer b.active.Add(-1)
	b.Proxy.ServeHTTP(w, r)
}

// retriedKey marks a request that has already been tried once on another backend.
type retriedKey struct{}

// failed handles a request that could not reach b: mark b down at once,
// and try the request one more time on the next backend.
func (p *Pool) failed(b *Backend) func(http.ResponseWriter, *http.Request, error) {
	return func(w http.ResponseWriter, r *http.Request, err error) {
		log.Printf("%s failed: %v", b.URL.Host, err)
		b.alive.Store(false)
		// Retry only when the request never reached the backend: the connection
		// could not be made at all (a "dial" error). After a timeout, the backend
		// may still be doing the work, and a retry would do it twice.
		// Checking for a dial error, not syscall.ECONNREFUSED, works on Windows too,
		// where a refused connection is reported as "connectex", not ECONNREFUSED.
		var opErr *net.OpError
		neverReached := errors.As(err, &opErr) && opErr.Op == "dial"
		if !neverReached || r.Context().Value(retriedKey{}) != nil {
			http.Error(w, "bad gateway", http.StatusBadGateway)
			return
		}
		ctx := context.WithValue(r.Context(), retriedKey{}, true)
		p.ServeHTTP(w, r.WithContext(ctx))
	}
}

// healthCheck asks every backend GET /health, now and then every interval.
func (p *Pool) healthCheck(interval time.Duration) {
	client := &http.Client{Timeout: time.Second}
	for {
		for _, b := range p.backends {
			ok := isHealthy(client, b)
			if b.alive.Swap(ok) != ok {
				log.Printf("%s is %s", b.URL.Host, upOrDown(ok))
			}
		}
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
