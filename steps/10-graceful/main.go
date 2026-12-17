package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"
)

// Backend is one server behind the balancer, and the proxy that talks to it.
type Backend struct {
	URL    *url.URL
	Proxy  *httputil.ReverseProxy
	alive  atomic.Bool
	active atomic.Int64 // requests in flight right now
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
	// A backend gets one second to start answering. After that, we stop waiting.
	transport.ResponseHeaderTimeout = time.Second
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

// Pool picks a backend for every request.
type Pool struct {
	backends []*Backend
	next     atomic.Uint64
}

// pick returns the alive backend with the fewest requests in flight, or nil.
// It starts looking at a different backend each time, so ties take turns.
func (p *Pool) pick() *Backend {
	var best *Backend
	start := p.next.Add(1)
	for i := range len(p.backends) {
		b := p.backends[(start+uint64(i))%uint64(len(p.backends))]
		if !b.alive.Load() {
			continue
		}
		if best == nil || b.active.Load() < best.active.Load() {
			best = b
		}
	}
	return best
}

func (p *Pool) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	b := p.pick()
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
		// Retry only when the request never reached the backend. After a timeout,
		// the backend may still be doing the work: a retry would do it twice.
		if !errors.Is(err, syscall.ECONNREFUSED) || r.Context().Value(retriedKey{}) != nil {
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

	srv := &http.Server{Addr: "localhost:8080", Handler: pool}
	go func() {
		log.Println("load balancer on localhost:8080")
		if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
			log.Fatal(err)
		}
	}()

	// Wait for Control C, or for SIGTERM from whatever is stopping us.
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	<-ctx.Done()

	log.Println("shutting down: finishing the requests in flight")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := srv.Shutdown(shutdownCtx); err != nil {
		log.Println("shutdown:", err)
	}
	log.Println("stopped")
}
