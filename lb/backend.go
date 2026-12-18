package main

import (
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sync/atomic"
	"time"
)

// Backend is one server behind the balancer, and the proxy that talks to it.
type Backend struct {
	URL    *url.URL
	Proxy  *httputil.ReverseProxy
	Weight int // relative share of traffic; used by the weighted strategy, at least 1

	breaker *breaker     // circuit breaker fed by real requests
	alive   atomic.Bool  // the health check's verdict
	active  atomic.Int64 // requests in flight right now
}

// usable reports whether the backend may be sent a request now: the health
// check says it is up and its circuit is not open.
func (b *Backend) usable() bool {
	return b.alive.Load() && b.breaker.usable()
}

// setBreaker replaces the circuit breaker with one that has other settings.
// Call it before the backend serves requests.
func (b *Backend) setBreaker(threshold int, cooldown time.Duration) {
	b.breaker = newBreaker(b.URL.Host, threshold, cooldown)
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
	b := &Backend{
		URL:    target,
		Weight: 1,
		Proxy: &httputil.ReverseProxy{
			Rewrite: func(r *httputil.ProxyRequest) {
				r.SetURL(target)
				r.SetXForwarded()
			},
			Transport: transport,
		},
	}
	b.breaker = newBreaker(target.Host, defaultBreakerFailures, defaultBreakerCooldown)
	// The backend sent response headers: it is alive, whatever the status.
	b.Proxy.ModifyResponse = func(*http.Response) error {
		b.breaker.success()
		return nil
	}
	return b
}
