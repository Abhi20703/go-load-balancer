package main

import (
	"context"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"time"
)

// Backend is one server behind the balancer, and the proxy that talks to it.
type Backend struct {
	URL   *url.URL
	Proxy *httputil.ReverseProxy
	alive atomic.Bool
}

func newBackend(raw string) *Backend {
	target, err := url.Parse(raw)
	if err != nil {
		log.Fatal(err)
	}
	// Keep up to 100 idle connections to this backend, not the default 2,
	// so a busy balancer reuses connections instead of opening new ones.
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.MaxIdleConnsPerHost = 100
	return &Backend{
		URL: target,
		Proxy: &httputil.ReverseProxy{
			Rewrite: func(r *httputil.ProxyRequest) {
				r.SetURL(target)
				r.SetXForwarded()
			},
			Transport: transport,
		},
	}
}

// Pool picks a backend for every request, in turn.
type Pool struct {
	backends []*Backend
	next     atomic.Uint64
}

// pick returns the next backend that is alive, or nil if none is.
func (p *Pool) pick() *Backend {
	for range len(p.backends) {
		n := p.next.Add(1) - 1
		b := p.backends[n%uint64(len(p.backends))]
		if b.alive.Load() {
			return b
		}
	}
	return nil
}

func (p *Pool) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b := p.pick()
	if b == nil {
		http.Error(w, "no backend available", http.StatusServiceUnavailable)
		return
	}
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
		if r.Context().Value(retriedKey{}) != nil {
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

func main() {
	pool := &Pool{backends: []*Backend{
		newBackend("http://localhost:9001"),
		newBackend("http://localhost:9002"),
		newBackend("http://localhost:9003"),
	}}

	for _, b := range pool.backends {
		b.Proxy.ErrorHandler = pool.failed(b)
	}
	go pool.healthCheck(2 * time.Second)

	log.Println("load balancer on localhost:8080")
	log.Fatal(http.ListenAndServe("localhost:8080", pool))
}
