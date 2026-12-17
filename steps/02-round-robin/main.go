package main

import (
	"log"
	"net/http"
	"net/http/httputil"
	"net/url"
)

// Backend is one server behind the balancer, and the proxy that talks to it.
type Backend struct {
	URL   *url.URL
	Proxy *httputil.ReverseProxy
}

func newBackend(raw string) *Backend {
	target, err := url.Parse(raw)
	if err != nil {
		log.Fatal(err)
	}
	return &Backend{
		URL: target,
		Proxy: &httputil.ReverseProxy{
			Rewrite: func(r *httputil.ProxyRequest) {
				r.SetURL(target)
				r.SetXForwarded()
			},
		},
	}
}

// Pool picks a backend for every request, in turn.
type Pool struct {
	backends []*Backend
	next     int
}

func (p *Pool) pick() *Backend {
	b := p.backends[p.next%len(p.backends)]
	p.next++
	return b
}

func (p *Pool) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p.pick().Proxy.ServeHTTP(w, r)
}

func main() {
	pool := &Pool{backends: []*Backend{
		newBackend("http://localhost:9001"),
		newBackend("http://localhost:9002"),
		newBackend("http://localhost:9003"),
	}}

	log.Println("load balancer on localhost:8080")
	log.Fatal(http.ListenAndServe("localhost:8080", pool))
}
