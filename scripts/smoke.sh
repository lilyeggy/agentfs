#!/usr/bin/env bash
# End-to-end acceptance smoke test:
#   create -> write file -> state CAS conflict demo -> clone ->
#   kill -9 + restart persistence verification -> PASS
# Starts its own daemon on a temp DB/port and always cleans it up.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

PORT="${AGENTFS_SMOKE_PORT:-18791}"
BASE="http://127.0.0.1:${PORT}"
TMP="$(mktemp -d)"
DB="$TMP/smoke.db"
PID=""
BODY="$TMP/body"
HEADERS="$TMP/headers"

cleanup() {
  if [ -n "${PID}" ] && kill -0 "$PID" 2>/dev/null; then
    kill -9 "$PID" 2>/dev/null || true
    wait "$PID" 2>/dev/null || true
  fi
  rm -rf "$TMP"
}
trap cleanup EXIT

fail() {
  echo "SMOKE FAIL: $*" >&2
  if [ -f "$TMP/daemon.log" ]; then
    echo "--- daemon log ---" >&2
    cat "$TMP/daemon.log" >&2
  fi
  exit 1
}

# req METHOD URL [BODY] [extra curl args...]
# Sets STATUS, BODY (file), HEADERS (file).
req() {
  local method="$1" url="$2" data="${3-}"
  shift 3 2>/dev/null || shift $#
  local args=(-sS --max-time 5 -X "$method" -D "$HEADERS" -o "$BODY" -w '%{http_code}')
  if [ -n "$data" ]; then
    args+=(--data-binary "$data")
  fi
  STATUS="$(curl "${args[@]}" "$@" "$url")" || fail "curl $method $url failed"
}

header() {
  # header NAME FILE -> last matching header value (CR stripped)
  awk -v k="$1" 'BEGIN{IGNORECASE=1} { sub(/\r$/, "", $0); n=index($0, ":"); if (n>0 && tolower(substr($0,1,n-1))==tolower(k)) { v=substr($0,n+1); sub(/^[ \t]+/, "", v); out=v } } END{print out}' "$2"
}

wait_ready() {
  local ok=0
  for _ in $(seq 1 100); do
    if curl -fsS --max-time 1 "${BASE}/healthz" >/dev/null 2>&1; then
      ok=1
      break
    fi
    if [ -n "${PID}" ] && ! kill -0 "$PID" 2>/dev/null; then
      break
    fi
    sleep 0.1
  done
  [ "$ok" = "1" ] || fail "daemon did not become ready on ${BASE}"
}

start_daemon() {
  "$TMP/agentfsd" --addr "127.0.0.1:${PORT}" --db "$DB" --fuse-root="" >>"$TMP/daemon.log" 2>&1 &
  PID=$!
  wait_ready
}

stop_daemon_crash() {
  # SIGKILL simulates a hard process kill; SQLite WAL must recover on reopen.
  kill -9 "$PID" 2>/dev/null || true
  wait "$PID" 2>/dev/null || true
  PID=""
}

echo "== [1/8] build agentfsd =="
go build -o "$TMP/agentfsd" ./cmd/agentfsd || fail "build failed"

echo "== [2/8] start daemon (db=$DB) =="
start_daemon

echo "== [3/8] create workspace w1 (readonly_prefixes=[\"/.agent\"]) =="
req POST "${BASE}/v1/workspaces" '{"id":"w1","readonly_prefixes":["/.agent"]}' -H 'Content-Type: application/json'
[ "$STATUS" = "200" ] || fail "create status=$STATUS body=$(cat "$BODY")"
grep -q '"id":"w1"' "$BODY" || fail "create body=$(cat "$BODY")"
grep -q '"generation":1' "$BODY" || fail "create generation=$(cat "$BODY")"

echo "== [4/8] write file (mode 0755) and state; read back =="
# Payloads with leading "/" are kept in files so MSYS/Git-Bash does not rewrite
# them as Windows paths when passing arguments to native curl.
printf '#!/bin/sh\necho smoke\n' > "$TMP/script1"
printf '#!/bin/sh\necho w1-changed\n' > "$TMP/script2"
req PUT "${BASE}/v1/workspaces/w1/file?path=app/run.sh" "@$TMP/script1" -H 'X-Mode: 0755'
[ "$STATUS" = "200" ] || fail "put file status=$STATUS body=$(cat "$BODY")"
FILE_ETAG="$(header ETag "$HEADERS")"
[ -n "$FILE_ETAG" ] || fail "missing file ETag"
req GET "${BASE}/v1/workspaces/w1/read?path=app/run.sh"
[ "$STATUS" = "200" ] || fail "read status=$STATUS"
[ "$(cat "$BODY")" = "$(printf '#!/bin/sh\necho smoke')" ] || fail "read content=$(cat "$BODY")"
[ "$(header ETag "$HEADERS")" = "$FILE_ETAG" ] || fail "read etag mismatch"
[ "$(header X-Mode "$HEADERS")" = "0755" ] || fail "read mode=$(header X-Mode "$HEADERS")"

req PUT "${BASE}/v1/workspaces/w1/state" '{"phase":"planning","step":0}' -H 'Content-Type: application/json' -H 'If-None-Match: *'
[ "$STATUS" = "200" ] || fail "put state status=$STATUS body=$(cat "$BODY")"
STATE_ETAG0="$(header ETag "$HEADERS")"
[ -n "$STATE_ETAG0" ] || fail "missing state etag"

echo "== [5/8] state CAS conflict demo (stale If-Match -> 409 state_conflict) =="
req PATCH "${BASE}/v1/workspaces/w1/state" '{"step":1}' -H 'Content-Type: application/json' -H 'If-Match: deadbeef'
[ "$STATUS" = "409" ] || fail "stale patch status=$STATUS body=$(cat "$BODY")"
grep -q '"code":"state_conflict"' "$BODY" || fail "stale patch body=$(cat "$BODY")"
grep -q "\"current_etag\":\"${STATE_ETAG0}\"" "$BODY" || fail "stale patch current_etag=$(cat "$BODY")"
req PATCH "${BASE}/v1/workspaces/w1/state" '{"phase":"editing","step":1}' -H 'Content-Type: application/json' -H "If-Match: ${STATE_ETAG0}"
[ "$STATUS" = "200" ] || fail "fresh patch status=$STATUS body=$(cat "$BODY")"
STATE_ETAG1="$(header ETag "$HEADERS")"
[ -n "$STATE_ETAG1" ] && [ "$STATE_ETAG1" != "$STATE_ETAG0" ] || fail "state etag did not change"
STATE_BODY="$(cat "$BODY")"
echo "conflict demonstrated; fresh patch etag=$STATE_ETAG1 body=$STATE_BODY"

echo "== [6/8] clone w1 -> w2 and check COW independence =="
req POST "${BASE}/v1/workspaces/w1/clone" '{"id":"w2"}' -H 'Content-Type: application/json'
[ "$STATUS" = "200" ] || fail "clone status=$STATUS body=$(cat "$BODY")"
grep -q '"generation":1' "$BODY" || fail "clone body=$(cat "$BODY")"
req PUT "${BASE}/v1/workspaces/w1/file?path=app/run.sh" "@$TMP/script2"
[ "$STATUS" = "200" ] || fail "w1 rewrite status=$STATUS"
W1_ETAG="$(header ETag "$HEADERS")"
[ "$W1_ETAG" != "$FILE_ETAG" ] || fail "etag did not change on rewrite"
req GET "${BASE}/v1/workspaces/w2/read?path=app/run.sh"
[ "$STATUS" = "200" ] || fail "w2 read status=$STATUS"
[ "$(cat "$BODY")" = "$(printf '#!/bin/sh\necho smoke')" ] || fail "w2 content changed by w1: $(cat "$BODY")"
[ "$(header X-Mode "$HEADERS")" = "0755" ] || fail "w2 mode=$(header X-Mode "$HEADERS")"
req PUT "${BASE}/v1/workspaces/w2/file?path=w2-only.txt" 'only-w2'
[ "$STATUS" = "200" ] || fail "w2 write status=$STATUS"

echo "== [7/8] kill -9 daemon and restart on the same database =="
stop_daemon_crash
start_daemon

echo "== [8/8] verify persistence after crash/restart =="
req GET "${BASE}/v1/workspaces/w1/read?path=app/run.sh"
[ "$STATUS" = "200" ] || fail "w1 read after restart status=$STATUS body=$(cat "$BODY")"
[ "$(cat "$BODY")" = "$(printf '#!/bin/sh\necho w1-changed')" ] || fail "w1 content after restart=$(cat "$BODY")"
[ "$(header ETag "$HEADERS")" = "$W1_ETAG" ] || fail "w1 etag after restart mismatch"
[ "$(header X-Mode "$HEADERS")" = "0755" ] || fail "w1 mode after restart=$(header X-Mode "$HEADERS")"

req GET "${BASE}/v1/workspaces/w1/state"
[ "$STATUS" = "200" ] || fail "state get after restart status=$STATUS"
[ "$(header ETag "$HEADERS")" = "$STATE_ETAG1" ] || fail "state etag after restart=$(header ETag "$HEADERS") want=$STATE_ETAG1"
[ "$(cat "$BODY")" = "$STATE_BODY" ] || fail "state body after restart=$(cat "$BODY") want=$STATE_BODY"

req GET "${BASE}/v1/workspaces/w2/read?path=app/run.sh"
[ "$STATUS" = "200" ] || fail "w2 read after restart status=$STATUS"
[ "$(cat "$BODY")" = "$(printf '#!/bin/sh\necho smoke')" ] || fail "w2 content after restart=$(cat "$BODY")"
req GET "${BASE}/v1/workspaces/w2/read?path=w2-only.txt"
[ "$STATUS" = "200" ] && [ "$(cat "$BODY")" = "only-w2" ] || fail "w2-only after restart status=$STATUS body=$(cat "$BODY")"

req PUT "${BASE}/v1/workspaces/w1/file?path=.agent/state.json" '{}'
[ "$STATUS" = "403" ] || fail "readonly prefix not enforced after restart: status=$STATUS"
grep -q '"code":"readonly_prefix"' "$BODY" || fail "readonly code=$(cat "$BODY")"

echo "SMOKE PASS"
