// load sends requests to a URL from many goroutines at once and reports what came back.
// It is a measuring tool for the video, not part of the load balancer.
//
//	go run ./tools/load -n 3000 -c 30 http://localhost:8080/
//	go run ./tools/load -d 6s -c 30 http://localhost:8080/
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync"
	"time"
)

type result struct {
	backend string
	failure string
	took    time.Duration
}

func main() {
	n := flag.Int("n", 0, "how many requests in total (0: run for -d)")
	c := flag.Int("c", 30, "how many at once")
	d := flag.Duration("d", 5*time.Second, "how long to run when -n is 0")
	timeout := flag.Duration("timeout", 10*time.Second, "give up on one request after this")
	flag.Parse()
	url := flag.Arg(0)

	client := &http.Client{
		Timeout:   *timeout,
		Transport: &http.Transport{MaxIdleConnsPerHost: *c},
	}

	jobs := make(chan struct{})
	results := make(chan result)
	var wg sync.WaitGroup
	for range *c {
		wg.Go(func() {
			for range jobs {
				results <- get(client, url)
			}
		})
	}
	start := time.Now()
	go func() {
		if *n > 0 {
			for range *n {
				jobs <- struct{}{}
			}
		} else {
			for time.Since(start) < *d {
				jobs <- struct{}{}
			}
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()

	var all []result
	for r := range results {
		all = append(all, r)
	}
	report(all, time.Since(start))
}

func get(client *http.Client, url string) result {
	start := time.Now()
	resp, err := client.Get(url)
	if err != nil {
		return result{failure: short(err), took: time.Since(start)}
	}
	body, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	took := time.Since(start)
	if err != nil {
		return result{failure: short(err), took: took}
	}
	if resp.StatusCode != http.StatusOK {
		return result{failure: resp.Status, took: took}
	}
	return result{backend: strings.TrimPrefix(strings.TrimSpace(string(body)), "hello from "), took: took}
}

// short keeps the part of an error a person can read at a glance.
func short(err error) string {
	switch {
	case errors.Is(err, os.ErrDeadlineExceeded), strings.Contains(err.Error(), "Client.Timeout"):
		return "timeout"
	case strings.Contains(err.Error(), "connection refused"):
		return "connection refused"
	case strings.Contains(err.Error(), "EOF"), strings.Contains(err.Error(), "connection reset"):
		return "connection closed"
	}
	return err.Error()
}

func report(all []result, took time.Duration) {
	byBackend := map[string]int{}
	byFailure := map[string]int{}
	var times []time.Duration
	for _, r := range all {
		if r.failure != "" {
			byFailure[r.failure]++
		} else {
			byBackend[r.backend]++
		}
		times = append(times, r.took)
	}
	slices.Sort(times)
	failed := 0
	for _, k := range byFailure {
		failed += k
	}
	fmt.Printf("requests %d in %s (%.0f/s)\n", len(all), took.Round(time.Millisecond), float64(len(all))/took.Seconds())
	fmt.Printf("ok %d · failed %d\n", len(all)-failed, failed)
	fmt.Printf("by backend: %s\n", counts(byBackend))
	if failed > 0 {
		fmt.Printf("failures: %s\n", counts(byFailure))
	}
	if len(times) > 0 {
		fmt.Printf("latency p50 %s · p99 %s · max %s\n", pct(times, 50), pct(times, 99), times[len(times)-1].Round(time.Millisecond))
	}
}

func counts(m map[string]int) string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s %d", k, m[k]))
	}
	if len(parts) == 0 {
		return "none"
	}
	return strings.Join(parts, " · ")
}

func pct(times []time.Duration, p int) time.Duration {
	i := len(times) * p / 100
	if i >= len(times) {
		i = len(times) - 1
	}
	d := times[i]
	if d < time.Millisecond {
		return d.Round(10 * time.Microsecond)
	}
	return d.Round(time.Millisecond)
}
