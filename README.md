# Go Load Balancer

An HTTP reverse-proxy load balancer written in Go, using only the standard library. It supports five pluggable balancing strategies, active health checks, per-backend circuit breakers, safe retries, connection pooling and graceful shutdown, and it runs on Windows and Linux.

## Features

- **Pluggable strategies** behind a small `Balancer` interface (`lb/balancer.go`). Adding a strategy means writing one type with one `Pick` method and registering it.
- **Five strategies:** `round-robin`, `least-conn`, `p2c` (power of two choices), `weighted` (smooth weighted round-robin, as used by nginx) and `hash` (consistent hashing).
- **Consistent-hash ring** with 150 virtual nodes per backend, built on a sorted slice and binary search. Adding or removing a backend moves only about 1/N of the keys.
- **Active health checks with thresholds:** `GET /health` on every backend every 2 seconds. A backend is marked down after 3 failed checks in a row and back up after 2 passed checks in a row, so one slow or lost check cannot make it flap.
- **Circuit breaker per backend:** failures seen on real traffic (refused connections, timeouts, resets) are counted. After 5 in a row the circuit opens and the backend gets no requests for 5 seconds. Then one request goes through as a trial: if the backend answers, the circuit closes; if not, it opens again. A client hanging up is not counted as a failure. See [How the circuit breaker works](#how-the-circuit-breaker-works).
- **Safe retries:** a request is retried once on a different backend than the one that failed, and only when the connection could not be opened, so it cannot be processed twice. Timeouts are not retried. The check works on any operating system because it looks for a failed dial instead of a platform-specific error code.
- **Connection pooling:** up to 100 idle connections per backend, and a 1-second limit for a backend to start answering.
- **Graceful shutdown:** on Ctrl+C or SIGTERM, requests already in flight finish before the process exits.
- **Even failover:** `round-robin` and `least-conn` rotate over the alive backends only, so a dead backend's share is split evenly among the survivors.
- **Tests and benchmarks:** table-driven tests across all strategies, race-detector runs, ring property tests, health-check threshold tests, circuit-breaker tests with a fake clock, and `Pick` benchmarks.

## Quick start

Requires the Go version declared in `go.mod`.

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
| `-health-interval` | time between health checks | `2s` |
| `-fall` | failed checks in a row before a backend is marked down | `3` |
| `-rise` | passed checks in a row before a backend is marked up | `2` |
| `-breaker-failures` | failed requests in a row before a backend's circuit opens | `5` |
| `-breaker-cooldown` | how long an open circuit sends no requests, before one trial request | `5s` |

In PowerShell, put the `-backends` value in quotes.

Tests and benchmarks:

```
go test -race ./lb
go test ./lb -run xxx -bench Pick -benchmem
```

## Architecture

```
client ──> Pool.ServeHTTP ──> Balancer.Pick(request) ──> Backend ──> ReverseProxy ──> server
              │                   skips a backend that is down (health check)
              │                   or whose circuit is open (circuit breaker)
              ├── health checker (every 2 s) marks backends up/down
              └── every answer or failure from a backend is reported to its circuit breaker
```

| File | Role |
|---|---|
| `lb/balancer.go` | the `Balancer` interface and four strategies: round-robin, least-conn, p2c, weighted |
| `lb/consistent_hash.go` | the hash ring and key functions (`KeyByClientIP`, `KeyByHeader`) |
| `lb/pool.go` | request handling, claiming a trial request, and retry on a failed dial |
| `lb/health.go` | health checks and the failure/pass thresholds |
| `lb/breaker.go` | the circuit breaker |
| `lb/backend.go` | one backend: its URL, proxy, weight, health flag, circuit breaker and in-flight count |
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

### How the circuit breaker works

The health check polls `/health` every few seconds. The circuit breaker watches real requests, so it reacts faster and sees problems that `/health` does not.

| State | Meaning | Moves on when |
|---|---|---|
| closed | requests flow normally | 5 failures in a row open it |
| open | the backend gets no requests | the 5-second cooldown ends, and the next request becomes the trial |
| half-open | exactly one trial request is in flight, and other requests go elsewhere | the trial gets an answer (closed) or fails (open again) |

- **What counts as a failure:** a request that got no answer from the backend, such as a refused connection, a timeout or a reset. Any HTTP answer, even a 500, counts as the backend being alive. A client that hangs up counts as nothing.
- **Retries skip the backend that just failed.** A retried request carries the failed backend with it, and every strategy steps past it, so a retry cannot land on the same dead backend while its circuit is still closed.
- **A lost trial cannot lock a backend out.** If the trial never reports back, it is given up on after another cooldown.
- **The check is cheap.** Balancers read the circuit state without taking a lock, and only a state change takes one.

## Results

**Setup:** Windows, Intel i3-7020U (2 cores, 4 threads). The load generator, the balancer and all three backends ran on the same machine, so only the comparison between strategies is meaningful, not the absolute numbers. The load generator was run as `-n 3000 -c 30`. Each row is the median run of three, by requests per second.

### Request routing

| Scenario | Strategy | a / b / c | Failed | p50 | p99 | max | req/s |
|---|---|---|---|---|---|---|---|
| All healthy | least-conn | 1023 / 964 / 1013 | 0 | 4 ms | 41 ms | 60 ms | 6105 |
| All healthy | round-robin | 1000 / 1000 / 1000 | 0 | 4 ms | 26 ms | 53 ms | 6190 |
| One slow (c = 300 ms) | least-conn | 1518 / 1462 / 20 | 0 | 3 ms | 49 ms | 348 ms | 4346 |
| One slow (c = 300 ms) | p2c | 1504 / 1472 / 24 | 0 | 3 ms | 38 ms | 333 ms | 3979 |
| One slow (c = 300 ms) | round-robin | 1000 / 1000 / 1000 | 0 | 3 ms | 314 ms | 345 ms | 284 |
| One dead (b stopped) | p2c | 1461 / 0 / 1539 | 0 | 4 ms | 28 ms | 47 ms | 6331 |
| One dead (b stopped) | round-robin, before the fix | 1000 / 0 / 2000 | 0 | 4 ms | 25 ms | 43 ms | 6149 |
| One dead (b stopped) | round-robin, after the fix | 1500 / 0 / 1500 | 0 | 4 ms | 29 ms | 55 ms | 6390 |

The two all-healthy rows are single runs, not medians. The load results were measured before the circuit breaker was added.

### Findings

- **A slow backend wrecks round-robin.** It rotates blindly, so the slow backend still receives a third of the traffic, and the run took about 10.5 s against about 0.7 s for `least-conn`, roughly 14 to 15 times slower. `least-conn` and `p2c` steer away from the slow backend, which received only 20 to 24 of 3000 requests.
- **p99 alone hides the problem.** When only 0.7% of requests reach the slow backend, p99 stays low. The per-backend split, the max and requests per second show it.
- **`p2c` ties `least-conn` here.** With only 3 backends, a random pair almost always contains a fast one. They should separate on larger pools, which has not been measured.
- **A dead backend causes no failed requests** for either strategy. The failing request is retried on another backend.
- **Round-robin skewed load after a failure.** With `b` dead, `c` received both its own turn and `b`'s: 1000 / 2000 instead of 1500 / 1500. Latency looked normal, so only the per-backend split exposed it. The cause was rotating over all backends and skipping the dead one. `round-robin` and `least-conn` (which had the same skew when loads tie) now rotate over the alive backends only. A unit test checks the 150 / 0 / 150 split, and it fails on the old code. Measured after the fix, the split was 1500 / 0 / 1500 in all three runs with no failed requests and no change in latency.
- **Health checks flapped.** In one `p2c` run, backend `c` was marked down for 4 seconds with no failed requests logged: a single failed check, with a 1-second timeout on a busy 4-thread machine, was enough. Backends now need 3 failed checks in a row to go down and 2 passed checks to come back. A test reproduces one failed check, and it fails with thresholds of 1. The load run itself was not repeated.

### Consistent hashing

The load generator sends every request from one IP, so `hash` would send everything to a single backend. That is correct behavior but not a useful load test, so the ring is verified with unit tests:

- Keys spread within 25% of even across 5 backends with 150 virtual nodes each.
- Removing 1 of 5 backends moves **19.7%** of keys (about 1/N), and no key on a healthy backend moves. Reproduce with `go test -v -run RemovingABackend ./lb`.
- A backend that is only marked down behaves the same way: only its keys move.

### Cost of one `Pick` call

`go test ./lb -bench Pick -benchmem`, parallel, 8 backends, same machine:

| Strategy | ns/op | allocs/op |
|---|---|---|
| p2c | 56 | 0 |
| round-robin | 59 | 0 |
| least-conn | 87 | 0 |
| weighted | 228 | 0 |
| hash | 271 | 0 |

These figures include the circuit breaker. Every pick checks each backend's health flag and circuit state, which added roughly 15 to 30 ns to round-robin, least-conn and p2c compared with the figures before the breaker (45, 64 and 28 ns). `hash` checks only the backend it lands on, and its change is within the run-to-run noise. `weighted` rose the most, probably because it takes a mutex while it scans. A proxied request costs far more than any of these, so a strategy should be chosen for how it balances, not for how fast `Pick` runs.

## Testing

- Every strategy is tested for skipping dead backends, returning `nil` when all backends are down, and concurrent use under `-race`.
- The pool tests run against every strategy: dead-backend retry, and `503` when all backends are down.
- `weighted` is checked for exact shares over each cycle, and `p2c` for avoiding a busy backend.
- The hash ring is tested for stickiness, even spread and minimal key movement.
- With a backend down, `round-robin` and `least-conn` must split the traffic evenly among the survivors.
- The circuit breaker is tested with a fake clock: opening after 5 failures in a row, a success resetting the streak, the cooldown, exactly one trial (also with 50 concurrent callers), closing and re-opening, a lost trial, and late results while open.
- Pool tests check that a circuit opens and recovers through a trial against a server that drops connections, that one error does not open it, that clients hanging up do not count, and that a retry goes to a different backend for every strategy.
- Health checks: the failure and pass streaks are tested on their own, and against a real test server whose `/health` answer the test controls (one failed check, three in a row, recovery, and a backend whose flag was turned off elsewhere).

## Limitations and known issues

- **The load generator is a closed loop.** It keeps 30 requests in flight, so a slow backend slows the generator itself. Real traffic arrives at its own rate and would build queues instead. The 14x figure belongs to this tool, not to production.
- **The circuit breaker is not load-tested.** It is covered by unit tests and by tests against servers that drop connections, but no load-test scenario was recorded for it.
- **It counts consecutive failures only.** A backend that fails 4 of every 5 requests never opens the circuit. A failure-rate window would catch that.
- **Only missing answers count.** A backend that answers every request with HTTP 500 is treated as alive.
- **The trial is a real user's request.** If the backend is hung, that user waits for the 1-second timeout and gets a 502, because timeouts are not retried.
- **A hung backend still costs failed requests.** Each of the first 5 timeouts in a row, and any requests already in flight, waits 1 second and returns a 502.
- **`weighted` and `hash` are unit-tested but were not load-tested.**
- **Backends are fixed at startup.** There is no hot reload.
- **Scope:** localhost only, no TLS, no rate limiting, and retries only failed dials. For production use, choose nginx, HAProxy, Envoy or a cloud balancer.

## Roadmap

- Load-test scenarios for the circuit breaker: a hung backend and intermittent failures.
- Trip on a failure rate over a window, and optionally count 5xx answers.
- Prometheus metrics, and reloading the backend list without dropping connections.

## Acknowledgements

The proxy, health-check, retry and shutdown foundations, and the `backend/`, `tools/load/` and `steps/` test bench, come from **[Build a Load balancer in Go](https://www.youtube.com/watch?v=KsxfNBJU4LI)** by **Unlearning Labs** (original README in [TUTORIAL.md](TUTORIAL.md), license in [LICENSE](LICENSE)). The `Balancer` interface, the strategies, the consistent-hash ring, the health-check thresholds, the circuit breaker, the tests, the benchmarks and the measurements above were developed on top of that base.