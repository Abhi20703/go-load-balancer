#!/usr/bin/env bash
# Runs every step of the tutorial in the order the video writes it, and keeps what each run
# printed in output/. The terminals on screen are these files, verbatim.
#
#   ./run.sh      needs Go 1.25+ and curl, and ports 8080 and 9001-9003 free
#
# Every number here comes from one machine over loopback. Your numbers will differ.
# The shape should not.
set -uo pipefail
cd "$(dirname "$0")"
OUT=$PWD/output
BIN=$(mktemp -d)
LB=""
cleanup() { [ -n "$LB" ] && kill "$LB" 2>/dev/null; for f in "$BIN"/pid-*; do [ -f "$f" ] && kill "$(cat "$f")" 2>/dev/null; done; rm -rf "$BIN"; }
trap cleanup EXIT
mkdir -p "$OUT"

cap() { local name=$1; shift; echo "== $name"; "$@" > "$OUT/$name.txt" 2>&1; cat "$OUT/$name.txt"; }

# A balancer or backend left over from an earlier run would answer instead of this one.
if ss -ltn 2>/dev/null | grep -qE ':(8080|900[1-3]) '; then
	echo "port 8080 or 9001-9003 is already in use; stop what is listening there first"; exit 1
fi

go build -o "$BIN/backend" ./backend || exit 1
go build -o "$BIN/load" ./tools/load || exit 1
for s in steps/*/; do go build -o "$BIN/$(basename "$s")" "./$s" || exit 1; done
go build -race -o "$BIN/02-race" ./steps/02-round-robin || exit 1

# backends DELAY_A DELAY_B DELAY_C: (re)start a, b and c on 9001-9003. "-" leaves one stopped.
# Each backend's PID is kept in a file, so stopping one never matches some other command line.
backends() {
	for f in "$BIN"/pid-*; do [ -f "$f" ] && kill "$(cat "$f")" 2>/dev/null; rm -f "$f"; done; sleep 0.3
	local i=1
	for d in "$@"; do
		local name; name=$(echo a b c | cut -d' ' -f$i)
		if [ "$d" != "-" ]; then
			"$BIN/backend" -name "$name" -port "900$i" -delay "$d" > "$BIN/backend-$name.log" 2>&1 &
			echo $! > "$BIN/pid-$name"
		fi
		i=$((i + 1))
	done
	sleep 0.5
}
kill_backend() { kill "$(cat "$BIN/pid-$1")"; rm -f "$BIN/pid-$1"; }
# balancer STEP: start a step as the balancer; its log goes to $BIN/lb.log
balancer() {
	stop_lb
	"$BIN/$1" > "$BIN/lb.log" 2>&1 &
	LB=$!
	for _ in $(seq 50); do curl -s -o /dev/null localhost:8080/health 2>/dev/null && break; sleep 0.1; done
	sleep 0.3
}
stop_lb() { [ -n "$LB" ] && { kill "$LB" 2>/dev/null; wait "$LB" 2>/dev/null; }; LB=""; }
load() { "$BIN/load" "$@" http://localhost:8080/; }
stats() { for p in 9001 9002 9003; do curl -s "localhost:$p/stats"; done; }
log_lines() { sed 's/^[0-9/]* [0-9:]* //' "$BIN/lb.log"; }

# The finished balancer under fire: c slow, and b stopped two seconds into a busy run.
final_run() {
	backends 0 0 300ms
	balancer 10-graceful
	(sleep 2; kill_backend b) &
	cap 11-final load -d 6s -c 30
	cap 11-final-log bash -c "sed 's/^[0-9/]* [0-9:]* //' '$BIN/lb.log'"
	stop_lb
}
if [ "${1:-}" = final ]; then final_run; exit 0; fi

go version > "$OUT/00-version.txt"; cat "$OUT/00-version.txt"

# What `go mod init lb` prints in an empty folder, and the go.mod it writes.
mkdir -p "$BIN/viewer/lb"
cap 01-mod-init bash -c "cd '$BIN/viewer/lb' && go mod init lb; echo; cat go.mod"

# ---- 1: one backend, one reverse proxy ------------------------------------------------------
backends 0 0 0
cap 01-backend bash -c "sed 's/^[0-9/]* [0-9:]* //' '$BIN/backend-a.log'"
cap 01-direct curl -s localhost:9001/
balancer 01-proxy
cap 01-proxy curl -s localhost:8080/
cap 01-proxy-headers curl -s -i localhost:8080/
stop_lb

# ---- 2: three backends, in turn -------------------------------------------------------------
balancer 02-race
cap 02-race-load load -n 3000 -c 30
stop_lb
cap 02-race bash -c "grep -c 'DATA RACE' '$BIN/lb.log' | sed 's/$/ race reports/'; grep -m1 -A6 'DATA RACE' '$BIN/lb.log' | sed 's|$PWD/steps/02-round-robin/|/home/you/lb/|'"
cap 02-uneven bash -c "for r in 1 2 3; do '$BIN/02-round-robin' >/dev/null 2>&1 & p=\$!; sleep 0.4; '$BIN/load' -n 30000 -c 50 http://localhost:8080/ | grep 'by backend'; kill \$p; wait \$p 2>/dev/null; done"
balancer 03-atomic
cap 02-even load -n 30000 -c 50
stop_lb

# ---- 4: reuse connections to the backends (Linux: TIME_WAIT counted with ss) -----------------
churn() { # STEP
	stop_lb
	# Linux keeps a closed connection in TIME_WAIT for 60 seconds: wait for earlier ones to clear.
	for _ in $(seq 70); do [ "$(ss -tan state time-wait | grep -cE ':900[1-3] ')" -eq 0 ] && break; sleep 1; done
	"$BIN/$1" > /dev/null 2>&1 & LB=$!; sleep 0.5
	local before; before=$(ss -tan state time-wait | grep -cE ':900[1-3] ')
	"$BIN/load" -n 30000 -c 50 http://localhost:8080/ | grep -E 'requests|latency'
	echo "connections closed and left in TIME_WAIT: $(( $(ss -tan state time-wait | grep -cE ':900[1-3] ') - before ))"
	stop_lb; sleep 1
}
cap 03-default churn 03-atomic
cap 03-pool churn 04-pool
balancer 04-pool

# ---- 3: one backend dies ---------------------------------------------------------------------
kill_backend b
cap 04-kill-b load -n 3000 -c 30
cap 04-proxy-log bash -c "grep -m2 'proxy error' '$BIN/lb.log' | sed 's/^[0-9/]* [0-9:]* //'; echo \"... \$(grep -c 'proxy error' '$BIN/lb.log') lines like this\""
stop_lb

# ---- 4: health checks ------------------------------------------------------------------------
window() { # STEP: 6 seconds of load, b killed after 2
	backends 0 0 0; balancer "$1"
	(sleep 2; kill_backend b) &
	load -d 6s -c 30
	sleep 0.2
}
cap 05-start bash -c "$(declare -f backends balancer stop_lb); BIN='$BIN'; backends 0 0 0; balancer 05-health; sed 's/^[0-9/]* [0-9:]* //' '$BIN/lb.log'; kill \$LB"
cap 05-window window 05-health
cap 05-log bash -c "log_lines() { sed 's/^[0-9/]* [0-9:]* //' '$BIN/lb.log'; }; log_lines | grep -v 'proxy error' ; echo \"(and \$(grep -c 'proxy error' '$BIN/lb.log') proxy errors)\""
stop_lb

# ---- 5: retry on the next backend -----------------------------------------------------------
cap 06-retry window 06-retry
cap 06-log bash -c "grep -c 'failed:' '$BIN/lb.log' | sed 's/$/ requests reached b after it died, and were retried/'; grep -m1 'failed:' '$BIN/lb.log' | sed 's/^[0-9/]* [0-9:]* //'"
stop_lb

# ---- 6: one slow backend ---------------------------------------------------------------------
backends 0 0 300ms
balancer 06-retry
cap 07-round-robin load -d 5s -c 30
balancer 07-least-conn
cap 07-least-conn load -d 5s -c 30
stop_lb

# ---- 7: a backend that never answers ---------------------------------------------------------
backends 0 0 1h
balancer 07-least-conn
cap 08-hang load -d 6s -c 30
backends 0 0 1h
balancer 08-timeout
cap 08-timeout load -d 6s -c 30
stop_lb

# ---- 8: a slow backend, and a retry that does the work twice --------------------------------
backends 0 0 1200ms; balancer 08-timeout
cap 09-twice bash -c "'$BIN/load' -n 3000 -c 30 http://localhost:8080/; echo; $(declare -f stats); stats"
backends 0 0 1200ms; balancer 09-retry-safe
cap 09-once bash -c "'$BIN/load' -n 3000 -c 30 http://localhost:8080/; echo; $(declare -f stats); stats"
stop_lb

# ---- 9: shutting down with requests in flight -----------------------------------------------
backends 500ms 500ms 500ms
# SIGTERM, as systemd or Kubernetes would send. (A script's background jobs ignore SIGINT, so
# Control C cannot be scripted here; step 09 handles both the same way.)
for pair in "09-retry-safe hard" "10-graceful graceful"; do
	set -- $pair
	balancer "$1"
	cap "10-$2" bash -c "('$BIN/load' -n 30 -c 30 http://localhost:8080/ > '$BIN/shut.txt') & l=\$!; sleep 0.2; kill -TERM $LB; wait \$l; cat '$BIN/shut.txt'"
	wait "$LB" 2>/dev/null; code=$?
	cap "10-$2-log" bash -c "sed 's/^[0-9/]* [0-9:]* //' '$BIN/lb.log' | grep -v ' is up'; echo '(exit status $code)'"
	LB=""
done

final_run

# ---- tests -----------------------------------------------------------------------------------
cap 11-test go test -race -count=1 -v ./lb
echo "done: $(ls "$OUT" | wc -l) files in output/"
