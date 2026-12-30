#!/usr/bin/env bash
# One-command demo: build and start agentfsd (HTTP only), then exercise
# workspace creation with readonly_prefixes, file/state writes, tree/read,
# clone, and independent COW reads/writes. Always kills the daemon on exit.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$ROOT"

PORT="${PORT:-8790}"
BASE="http://127.0.0.1:${PORT}"
TMP="$(mktemp -d)"
PID=""
cleanup() {
  if [ -n "${PID}" ] && kill -0 "$PID" 2>/dev/null; then
    kill "$PID" 2>/dev/null || true
    for _ in $(seq 1 50); do
      kill -0 "$PID" 2>/dev/null || break
      sleep 0.1
    done
    kill -9 "$PID" 2>/dev/null || true
    wait "$PID" 2>/dev/null || true
  fi
  rm -rf "$TMP"
}
trap cleanup EXIT

echo "== building agentfsd =="
go build -o "$TMP/agentfsd" ./cmd/agentfsd

echo "== starting daemon on ${BASE} (HTTP only, db=$TMP/demo.db) =="
"$TMP/agentfsd" --addr "127.0.0.1:${PORT}" --db "$TMP/demo.db" --fuse-root="" >"$TMP/daemon.log" 2>&1 &
PID=$!

ready=0
for _ in $(seq 1 100); do
  if curl -fsS --max-time 1 "${BASE}/healthz" >/dev/null 2>&1; then
    ready=1
    break
  fi
  if ! kill -0 "$PID" 2>/dev/null; then
    echo "daemon exited early:" >&2
    cat "$TMP/daemon.log" >&2
    exit 1
  fi
  sleep 0.1
done
if [ "$ready" != "1" ]; then
  echo "daemon did not become ready:" >&2
  cat "$TMP/daemon.log" >&2
  exit 1
fi

echo "== 1. create workspace w1 with readonly_prefixes=[\"/.agent\"] =="
curl -fsS --max-time 5 -X POST "${BASE}/v1/workspaces" \
  -H 'Content-Type: application/json' \
  -d '{"id":"w1","readonly_prefixes":["/.agent"]}'
echo

echo "== 2. PUT file and state =="
curl -fsS --max-time 5 -X PUT "${BASE}/v1/workspaces/w1/file?path=notes/hello.txt" \
  --data-binary 'hello from agentfs demo'
echo
curl -fsS --max-time 5 -X PUT "${BASE}/v1/workspaces/w1/state" \
  -H 'Content-Type: application/json' -H 'If-None-Match: *' \
  -d '{"phase":"planning","step":0}'
echo

echo "== 3. read file, state, list and tree =="
curl -fsS --max-time 5 "${BASE}/v1/workspaces/w1/read?path=notes/hello.txt"
echo
curl -fsS --max-time 5 "${BASE}/v1/workspaces/w1/state"
echo
curl -fsS --max-time 5 "${BASE}/v1/workspaces/w1/list?path="
echo
curl -fsS --max-time 5 "${BASE}/v1/workspaces/w1/tree?path="
echo

echo "== 4. clone w1 -> w2 =="
curl -fsS --max-time 5 -X POST "${BASE}/v1/workspaces/w1/clone" \
  -H 'Content-Type: application/json' -d '{"id":"w2"}'
echo

echo "== 5. write w1 after clone; w2 must keep the original content =="
curl -fsS --max-time 5 -X PUT "${BASE}/v1/workspaces/w1/file?path=notes/hello.txt" \
  --data-binary 'changed only in w1'
echo
echo "-- w1:"
curl -fsS --max-time 5 "${BASE}/v1/workspaces/w1/read?path=notes/hello.txt"
echo
echo "-- w2 (still original):"
curl -fsS --max-time 5 "${BASE}/v1/workspaces/w2/read?path=notes/hello.txt"
echo

echo "== 6. write a new file in w2 and patch its state =="
curl -fsS --max-time 5 -X PUT "${BASE}/v1/workspaces/w2/file?path=w2-only.txt" \
  --data-binary 'only in w2'
echo
curl -fsS --max-time 5 -X PATCH "${BASE}/v1/workspaces/w2/state" \
  -H 'Content-Type: application/json' -d '{"step":1,"phase":"editing"}'
echo

echo "== 7. readonly_prefix check: generic PUT to .agent must be 403 =="
code="$(curl -sS --max-time 5 -o "$TMP/ro.json" -w '%{http_code}' -X PUT \
  "${BASE}/v1/workspaces/w1/file?path=.agent/state.json" --data-binary '{}')"
echo "HTTP ${code}: $(cat "$TMP/ro.json")"
if [ "$code" != "403" ]; then
  echo "expected 403 readonly_prefix" >&2
  exit 1
fi

echo "== DEMO PASS =="
