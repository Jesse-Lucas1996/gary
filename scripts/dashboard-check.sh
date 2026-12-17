#!/usr/bin/env bash
# Scripted browser check of dashboard.html (unread counts and the usage numbers) against a throwaway hub on a
# temp database and a temp HOME: nothing touches the real hub or config. Needs node and playwright
# (NODE_PATH=<dir with node_modules/playwright>) with its chromium installed.
#   scripts/dashboard-check.sh [screenshot dir, default /tmp/gary-dashboard-check]
set -euo pipefail
cd "$(dirname "$0")/.."
OUT=${1:-/tmp/gary-dashboard-check}
WORK=$(mktemp -d)
mkdir -p "$OUT" "$WORK/home"
trap 'kill "$HUB" 2>/dev/null || true; rm -rf "$WORK"' EXIT
go build -o "$WORK/gary" . # with the real HOME, so the module cache is the usual one
export HOME="$WORK/home" XDG_CONFIG_HOME="$WORK/home/.config"
unset GARY_URL GARY_TOKEN
G="$WORK/gary"
"$G" token new >/dev/null
PORT=$((40000 + RANDOM % 20000))
"$G" serve --db "$WORK/g.db" --addr "127.0.0.1:$PORT" >"$WORK/serve.log" 2>&1 &
HUB=$!
export GARY_URL="http://127.0.0.1:$PORT" GARY_TOKEN="$(cat "$XDG_CONFIG_HOME/gary/token")" GARY_BIN="$G" OUT
for _ in $(seq 50); do curl -sf -o /dev/null -H "Authorization: Bearer $GARY_TOKEN" "$GARY_URL/api/state" && break; sleep 0.1; done
"$G" register orch-jesse --owner jesse --role orchestrator >/dev/null
"$G" register reader --owner jesse >/dev/null
for room in orch-jesse other; do
  "$G" channel new "$room" >/dev/null
  for a in orch-jesse reader; do "$G" channel join "$room" --agent "$a" >/dev/null; done
done
"$G" post orch-jesse --from orch-jesse "an old post, read before the check starts" >/dev/null
"${NODE:-node}" scripts/dashboard-check.mjs
