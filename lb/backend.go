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
}
