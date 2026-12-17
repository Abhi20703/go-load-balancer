# Go Load Balancer

An HTTP reverse-proxy load balancer written in Go, using only the standard library. It supports five pluggable balancing strategies, active health checks, safe retries, connection pooling and graceful shutdown, and it runs on Windows and Linux.

## Features

- **Pluggable strategies** behind a small `Balancer` interface (`lb/balancer.go`). Adding a strategy means writing one type with one `Pick` method and registering it.
- **Five strategies:** `round-robin`, `least-conn`, `p2c` (power of two choices), `weighted` (smooth weighted round-robin, as used by nginx) and `hash` (consistent hashing).
- **Consistent-hash ring** with 150 virtual nodes per backend, built on a sorted slice and binary search. Adding or removing a backend moves only about 1/N of the keys.
- **Active health checks:** `GET /health` on every backend every 2 seconds. A backend that refuses a connection is taken out of rotation immediately.
- **Safe retries:** a request is retried once on another backend, and only when the connection could not be opened, so it cannot be processed twice. Timeouts are not retried. The check works on any operating system because it looks for a failed dial instead of a platform-specific error code.
- **Connection pooling:** up to 100 idle connections per backend, and a 1-second limit for a backend to start answering.
- **Graceful shutdown:** on Ctrl+C or SIGTERM, requests already in flight finish before the process exits.
- **Tests and benchmarks:** table-driven tests across all strategies, race-detector runs, ring property tests and `Pick` benchmarks.

## Quick start

Requires Go 1.22 or newer.

Start three sample backends, each in its own terminal:

```
go run ./backend -name a -port 9001
go run ./backend -name b -port 9002
go run ./backend -name c -port 9003
```

Start one balancer. Stop it with Ctrl+C before starting another, because they share port 8080:

```
go run ./lb -strategy least-conn
go run ./lb -strategy weighted -backends "http://localhost:9001=5,http://localhost:9002,http://localhost:9003"
```

Send load:

```
go run ./tools/load -n 3000 -c 30 http://localhost:8080/
```

| Flag | Meaning | Default |
|---|---|---|
| `-strategy` | `round-robin`, `least-conn`, `p2c`, `weighted` or `hash` | `least-conn` |
| `-backends` | comma-separated backend URLs; add `=N` for a weight | `localhost:9001` to `9003` |
| `-addr` | address to listen on | `localhost:8080` |

In PowerShell, put the `-backends` value in quotes.

Tests and benchmarks:

```
go test -race ./lb
go test ./lb -run xxx -bench Pick -benchmem
```

## Architecture

```
client ──> Pool.ServeHTTP ──> Balancer.Pick(request) ──> Backend ──> ReverseProxy ──> server
              │                                              ▲
              └── health check (every 2 s) marks backends up/down
```

| File | Role |
|---|---|
| `lb/balancer.go` | the `Balancer` interface and four strategies: round-robin, least-conn, p2c, weighted |
| `lb/consistent_hash.go` | the hash ring and key functions (`KeyByClientIP`, `KeyByHeader`) |
| `lb/pool.go` | request handling, retry on failed dial, health checks |
| `lb/backend.go` | one backend: its URL, proxy, weight, alive flag and in-flight count |
| `lb/main.go` | flags, startup and graceful shutdown |
| `backend/`, `tools/load/` | sample backend server and load generator used for testing |

### Strategies

| Strategy | How it picks | Good for |
|---|---|---|
| `round-robin` | the next alive backend in turn | equal backends, uniform requests |
| `least-conn` | fewest requests in flight | uneven request cost, slow backends |
| `p2c` | two random alive backends, then the less busy one | large pools, several balancers side by side |
| `weighted` | in proportion to a weight, spread smoothly | backends of different sizes |
| `hash` | the same key (client IP) goes to the same backend | caches, session affinity |

## Results

**Setup:** Windows, Intel i3-7020U (2 cores, 4 threads). The load generator, the balancer and all three backends ran on the same machine, so only the comparison between strategies is meaningful, not the absolute numbers. The load generator was run as `-n 3000 -c 30`. Each row is the median run of three, by requests per second.

### Request routing

| Scenario | Strategy | a / b / c | Failed | p50 | p99 | max | req/s |
|---|---|---|---|---|---|---|---|
| All healthy | least-conn | 1023 / 964 / 1013 | 0 | 4 ms | 41 ms | 60 ms | 6105 |
| One slow (c = 300 ms) | least-conn | 1518 / 1462 / 20 | 0 | 3 ms | 49 ms | 348 ms | 4346 |
| One slow (c = 300 ms) | p2c | 1504 / 1472 / 24 | 0 | 3 ms | 38 ms | 333 ms | 3979 |
| One slow (c = 300 ms) | round-robin | 1000 / 1000 / 1000 | 0 | 3 ms | 314 ms | 345 ms | 284 |
| One dead (b stopped) | p2c | 1461 / 0 / 1539 | 0 | 4 ms | 28 ms | 47 ms | 6331 |
| One dead (b stopped) | round-robin | 1000 / 0 / 2000 | 0 | 4 ms | 25 ms | 43 ms | 6149 |

The all-healthy row is a single run, not a median.

### Findings

- **A slow backend wrecks round-robin.** It rotates blindly, so the slow backend still receives a third of the traffic, and the run took about 10.5 s against about 0.7 s for `least-conn`, roughly 14 to 15 times slower. `least-conn` and `p2c` steer away from the slow backend, which received only 20 to 24 of 3000 requests.
- **p99 alone hides the problem.** When only 0.7% of requests reach the slow backend, p99 stays low. The per-backend split, the max and requests per second show it.
- **`p2c` ties `least-conn` here.** With only 3 backends, a random pair almost always contains a fast one. They should separate on larger pools, which has not been measured.
- **A dead backend causes no failed requests** for either strategy. The failing request is retried on another backend.
- **Round-robin skews load after a failure.** With `b` dead, `c` received both its own turn and `b`'s: 1000 / 2000 instead of 1500 / 1500. Latency looked normal, so only the per-backend split exposes it.

### Consistent hashing

The load generator sends every request from one IP, so `hash` would send everything to a single backend. That is correct behavior but not a useful load test, so the ring is verified with unit tests:

- Keys spread within 25% of even across 5 backends with 150 virtual nodes each.
- Removing 1 of 5 backends moves **19.7%** of keys (about 1/N), and no key on a healthy backend moves. Reproduce with `go test -v -run RemovingABackend ./lb`.
- A backend that is only marked down behaves the same way: only its keys move.

### Cost of one `Pick` call

`go test ./lb -bench Pick -benchmem`, parallel, 8 backends, same machine:

| Strategy | ns/op | allocs/op |
|---|---|---|
| p2c | 27 | 0 |
| round-robin | 50 | 0 |
| least-conn | 85 | 0 |
| weighted | 161 | 0 |
| hash | 270 | 0 |

These numbers reflect contention more than algorithm cost: `p2c` shares no state, `round-robin` and `least-conn` share one atomic counter, `weighted` takes a mutex, and `hash` computes a SHA-256 per request. A proxied request costs far more than any of them, so a strategy should be chosen for how it balances, not for how fast `Pick` runs.

## Testing

- Every strategy is tested for skipping dead backends, returning `nil` when all backends are down, and concurrent use under `-race`.
- The pool tests run against every strategy: dead-backend retry, and `503` when all backends are down.
- `weighted` is checked for exact shares over each cycle, and `p2c` for avoiding a busy backend.
- The hash ring is tested for stickiness, even spread and minimal key movement.

## Limitations and known issues

- **The load generator is a closed loop.** It keeps 30 requests in flight, so a slow backend slows the generator itself. Real traffic arrives at its own rate and would build queues instead. The 14x figure belongs to this tool, not to production.
- **One failed health check marks a backend down.** In one `p2c` run, backend `c` was marked down for 4 seconds with no failed requests logged. The cause was not confirmed, but a single check with a 1-second timeout on a busy 4-thread machine is a likely one. Production balancers require several failures in a row.
- **Round-robin skews load after a failure** (see above).
- **`weighted` and `hash` are unit-tested but were not load-tested.**
- **Backends are fixed at startup.** There is no hot reload.
- **Scope:** localhost only, no TLS, no rate limiting, and retries only failed dials. For production use, choose nginx, HAProxy, Envoy or a cloud balancer.

## Roadmap

- Require several failed health checks before marking a backend down, and several passes before marking it up.
- A circuit breaker and passive health checks.
- Fix the round-robin skew when a backend is dead.
- Prometheus metrics, and reloading the backend list without dropping connections.

## Acknowledgements

The proxy, health-check, retry and shutdown foundations, and the `backend/`, `tools/load/` and `steps/` test bench, come from **[Build a Load balancer in Go](https://www.youtube.com/watch?v=KsxfNBJU4LI&list=LL&index=1&t=140s)** by **Unlearning Labs** (original README in [TUTORIAL.md](TUTORIAL.md), license in [LICENSE](LICENSE)). The `Balancer` interface, the strategies, the consistent-hash ring, the tests, the benchmarks and the measurements above were developed on top of that base.