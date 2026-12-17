// backend is a small HTTP server to put behind the load balancer.
// It is teaching code: it only exists to give the balancer something to balance.
//
//	go run ./backend -name a -port 9001
//	go run ./backend -name c -port 9003 -delay 300ms
package main

import (
	"flag"
	"fmt"
	"log"
	"net/http"
	"sync/atomic"
	"time"
)

func main() {
	name := flag.String("name", "a", "the name this backend answers with")
	port := flag.Int("port", 9001, "the port to listen on")
	delay := flag.Duration("delay", 0, "how long every request takes")
	flag.Parse()

	var served atomic.Int64

	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, "ok")
	})
	mux.HandleFunc("GET /stats", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "%s served %d\n", *name, served.Load())
	})
	mux.HandleFunc("GET /", func(w http.ResponseWriter, r *http.Request) {
		served.Add(1)
		select {
		case <-time.After(*delay):
		case <-r.Context().Done():
			return // the caller gave up
		}
		fmt.Fprintf(w, "hello from %s\n", *name)
	})

	addr := fmt.Sprintf("localhost:%d", *port)
	log.Printf("backend %s on %s, delay %s", *name, addr, *delay)
	log.Fatal(http.ListenAndServe(addr, mux))
}
