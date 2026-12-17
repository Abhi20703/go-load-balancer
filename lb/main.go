package main

import (
	"context"
	"errors"
	"flag"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

func main() {
	var (
		addr     = flag.String("addr", "localhost:8080", "address to listen on")
		strategy = flag.String("strategy", "least-conn", "round-robin, least-conn, p2c, weighted or hash")
		list     = flag.String("backends",
			"http://localhost:9001,http://localhost:9002,http://localhost:9003",
			"comma-separated backend URLs; add =N for a weight, e.g. http://localhost:9001=3")
	)
	flag.Parse()

	mk, ok := strategies[*strategy]
	if !ok {
		log.Fatalf("unknown strategy %q, choose one of: %s", *strategy, strings.Join(strategyNames(), ", "))
	}

	var backends []*Backend
	for _, item := range strings.Split(*list, ",") {
		raw, weight := item, 1
		if i := strings.LastIndex(item, "="); i >= 0 {
			w, err := strconv.Atoi(item[i+1:])
			if err != nil || w < 1 {
				log.Fatalf("bad weight in %q: want a whole number, 1 or more", item)
			}
			raw, weight = item[:i], w
		}
		b := newBackend(raw)
		b.Weight = weight
		backends = append(backends, b)
	}

	pool := newPool(backends, mk)
	go pool.healthCheck(2 * time.Second)

	srv := &http.Server{Addr: *addr, Handler: pool}
	go func() {
		log.Printf("load balancer on %s, strategy %s", *addr, *strategy)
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

func strategyNames() []string {
	names := make([]string, 0, len(strategies))
	for name := range strategies {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
