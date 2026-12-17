# Build a Load Balancer in Go

The code from the video, in the order it is written. Every step was run, and what it printed is
in `output/`: that is exactly what the terminals in the video show.

Standard library only. Needs Go 1.25 or newer (the video used go1.26.2 on Linux) and `curl`.

## What is here

| Path | What it is |
|---|---|
| `backend/` | a small server to balance: `-name`, `-port`, `-delay`. `GET /health`, `GET /stats` |
| `tools/load/` | sends many requests at once and reports who answered, failures and latency |
| `steps/` | the balancer at each step of the video, one whole program per folder |
| `lb/` | the finished balancer, with tests: `go test -race ./lb` |
| `run.sh` | runs every step and saves its output to `output/` |

## Follow along

```bash
mkdir lb && cd lb && go mod init lb
# copy backend/ and tools/ from this repo into it: they are the test bench, not the lesson
```

Three backends, each in its own terminal:

```bash
go run ./backend -name a -port 9001
go run ./backend -name b -port 9002
go run ./backend -name c -port 9003            # later: -delay 300ms, then -delay 1h
```

Your balancer, in `main.go` at the top of the folder:

```bash
go run .
curl localhost:8080/
go run ./tools/load -n 3000 -c 30 http://localhost:8080/
```

If something doesn't match, compare with the step: `diff main.go ../learn-go-load-balancer/steps/05-health/main.go`.

| Step | What changes |
|---|---|
| `01-proxy` | a reverse proxy in front of one backend |
| `02-round-robin` | three backends, in turn. **A shared counter with a data race, on purpose** |
| `03-atomic` | the counter becomes `atomic.Uint64` |
| `04-pool` | keep 100 idle connections per backend instead of Go's default 2 |
| `05-health` | `GET /health` every 2 seconds; dead backends are skipped |
| `06-retry` | a failed request marks its backend down and is tried once more elsewhere |
| `07-least-conn` | pick the backend with the fewest requests in flight |
| `08-timeout` | one second to start answering. **Retries timeouts, which can do work twice, on purpose** |
| `09-retry-safe` | retry only when the connection was refused |
| `10-graceful` | finish requests in flight on Control C or SIGTERM |

## Reproduce every number

```bash
./run.sh      # about 5 minutes; needs ports 8080 and 9001-9003 free
```

Numbers depend on your machine. The shape should hold: one dead backend fails a third of the
requests, one slow backend sinks round robin, a hard stop drops what is in flight.

## This is teaching code

It listens on localhost, has no TLS, no limits, and retries only GET-style requests. Real load
balancers (nginx, HAProxy, Envoy, your cloud's) handle much more. Use one of those in production.
