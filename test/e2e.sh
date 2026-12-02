#!/bin/sh
# e2e test runner: runs the image ./build.sh produces against the
# fixtures under test/e2e/fixtures and compares exact bytes. It never
# builds the image.
set -eu

ROOT=$(cd "$(dirname "$0")/.." && pwd)
IMAGE="$(basename "$ROOT"):test"
FIX="$ROOT/test/e2e/fixtures"
TMP=$(mktemp -d)
CIDS=""

cleanup() {
	for c in $CIDS; do
		docker rm -f "$c" >/dev/null 2>&1 || true
	done
	rm -rf "$TMP"
}
trap cleanup EXIT INT TERM

fail() {
	echo "FAIL: $1" >&2
	exit 1
}

pass() {
	echo "ok: $1"
}

docker image inspect "$IMAGE" >/dev/null 2>&1 ||
	fail "$IMAGE is missing; run ./build.sh first"

# the image must ship the same Caddy the module depends on
want=$(sed -n 's#.*caddyserver/caddy/v2[[:space:]]\(v[0-9][0-9.]*\).*#\1#p' "$ROOT/go.mod" | head -1)
got=$(docker run --rm "$IMAGE" version | tr ' ' '\n' | grep '^v[0-9]' | head -1)
[ "$want" = "$got" ] || fail "image has Caddy $got, go.mod wants $want"
pass "image Caddy $got matches go.mod"

# caddy validate: the good config is accepted, the broken one is not
docker run --rm -v "$FIX/validate:/etc/caddy:ro" "$IMAGE" \
	validate --config /etc/caddy/Caddyfile --adapter caddyfile >/dev/null 2>&1 ||
	fail "validate rejected the good Caddyfile"
pass "validate accepts the good Caddyfile"

if docker run --rm -v "$FIX/validate-broken:/etc/caddy:ro" "$IMAGE" \
	validate --config /etc/caddy/Caddyfile --adapter caddyfile >/dev/null 2>&1; then
	fail "validate accepted the broken Caddyfile"
fi
pass "validate rejects the broken Caddyfile"

# start <fixture> <port> <config> <adapter> [extra docker args...]
start() {
	name=$1
	port=$2
	conf=$3
	adapter=$4
	shift 4

	cid=$(docker run -d --rm -p "127.0.0.1:$port:$port" \
		-v "$FIX/$name:/etc/caddy:ro" "$@" "$IMAGE" run --config "$conf" $adapter 2>&1) ||
		fail "could not start $name: $cid"
	CIDS="$CIDS $cid"

	# docker publishes the port before Caddy listens, so wait for a real
	# answer from the fixture's unlimited readiness route
	i=0
	while [ "$i" -lt 100 ]; do
		if [ "$(curl -s -o /dev/null -w '%{http_code}' 			"http://127.0.0.1:$port/__ready" 2>/dev/null)" = 200 ]; then
			return 0
		fi
		i=$((i + 1))
		sleep 0.1
	done

	docker logs "$cid" 2>&1 | tail -5 >&2
	fail "$name did not listen on $port"
}

# req <port> [curl args...] -> status in $CODE, body in $TMP/body
req() {
	port=$1
	shift
	CODE=$(curl -s -o "$TMP/body" -w '%{http_code}' "$@" "http://127.0.0.1:$port/")
}

# hitrate: one request per second per client
start hitrate 18081 /etc/caddy/Caddyfile "--adapter caddyfile"
req 18081
[ "$CODE" = 200 ] || fail "hitrate: first request = $CODE, want 200"
[ "$(cat "$TMP/body")" = ok ] || fail "hitrate: first body = $(cat "$TMP/body")"
req 18081
[ "$CODE" = 429 ] || fail "hitrate: second request = $CODE, want 429"
[ "$(cat "$TMP/body")" = "rate limit exceeded" ] ||
	fail "hitrate: second body = $(cat "$TMP/body")"
pass "hitrate allows one request per second"

# probeban: the second probe inside the window is banned
start probeban 18082 /etc/caddy/Caddyfile "--adapter caddyfile"
req 18082
[ "$CODE" = 200 ] || fail "probeban: first request = $CODE, want 200"
req 18082
[ "$CODE" = 403 ] || fail "probeban: second request = $CODE, want 403"
[ "$(cat "$TMP/body")" = "too many probes" ] ||
	fail "probeban: second body = $(cat "$TMP/body")"
req 18082
[ "$CODE" = 403 ] || fail "probeban: third request = $CODE, want 403"
pass "probeban bans the client that probes twice"

# bodysize: a body larger than the cap is refused before it is read
printf '123456789' >"$TMP/nine"
printf '1234' >"$TMP/four"
start bodysize 18083 /etc/caddy/Caddyfile "--adapter caddyfile"
req 18083 -X POST --data-binary @"$TMP/nine"
[ "$CODE" = 413 ] || fail "bodysize: nine bytes = $CODE, want 413"
[ "$(cat "$TMP/body")" = "request body too large" ] ||
	fail "bodysize: nine byte body = $(cat "$TMP/body")"
req 18083 -X POST --data-binary @"$TMP/four"
[ "$CODE" = 200 ] || fail "bodysize: four bytes = $CODE, want 200"
pass "bodysize refuses a body over the cap"

# maxconn: one in-flight request per client, the next one is refused.
# a slow download keeps the first handler in flight
mkdir -p "$TMP/www-maxconn"
truncate -s 200M "$TMP/www-maxconn/big.bin"
start maxconn 18084 /etc/caddy/Caddyfile "--adapter caddyfile" -v "$TMP/www-maxconn:/srv/www:ro"
curl -s --limit-rate 10k -o /dev/null "http://127.0.0.1:18084/big.bin" &
slow=$!
sleep 2
req 18084
code=$CODE
kill "$slow" 2>/dev/null || true
wait "$slow" 2>/dev/null || true
[ "$code" = 429 ] || fail "maxconn: concurrent request = $code, want 429"
[ "$(cat "$TMP/body")" = "too many concurrent requests" ] ||
	fail "maxconn: concurrent body = $(cat "$TMP/body")"
pass "maxconn refuses a second concurrent request"

# bandwidth: response bytes are paced at the configured rate
mkdir -p "$TMP/www-bw"
truncate -s 300k "$TMP/www-bw/big.bin"
start bandwidth 18086 /etc/caddy/Caddyfile "--adapter caddyfile" -v "$TMP/www-bw:/srv/www:ro"
bw=$(curl -s -o "$TMP/bw" -w '%{http_code} %{time_total} %{size_download}' \
	"http://127.0.0.1:18086/big.bin")
bw_code=${bw%% *}
bw_rest=${bw#* }
bw_time=${bw_rest%% *}
bw_size=${bw_rest#* }
[ "$bw_code" = 200 ] || fail "bandwidth: status = $bw_code, want 200"
[ "$bw_size" = 307200 ] || fail "bandwidth: bytes = $bw_size, want 307200"
awk -v t="$bw_time" 'BEGIN{exit !(t >= 2)}' ||
	fail "bandwidth: took ${bw_time}s, want >= 2s"
pass "bandwidth paces response bytes"

# quota: the byte budget is spent per client, the next request is refused
start quota 18086 /etc/caddy/Caddyfile --adapter caddyfile
req 18086
[ "$CODE" = 200 ] || fail "quota: first request = $CODE, want 200"
req 18086
[ "$CODE" = 200 ] || fail "quota: second request = $CODE, want 200"
req 18086
[ "$CODE" = 429 ] || fail "quota: third request = $CODE, want 429"
[ "$(cat "$TMP/body")" = "quota exceeded" ] ||
	fail "quota: third body = $(cat "$TMP/body")"
pass "quota spends the byte budget per client"

# json: the module works through a JSON config too
start json 18085 /etc/caddy/config.json ""
req 18085 -X POST --data-binary @"$TMP/nine"
[ "$CODE" = 413 ] || fail "json: nine bytes = $CODE, want 413"
req 18085 -X POST --data-binary @"$TMP/four"
[ "$CODE" = 200 ] || fail "json: four bytes = $CODE, want 200"
[ "$(cat "$TMP/body")" = ok ] || fail "json: four byte body = $(cat "$TMP/body")"
pass "json config loads the limits module"

echo "e2e: all checks passed"