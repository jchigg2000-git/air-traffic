#!/usr/bin/env bash
# The response guard, proven the way this repo proves everything: by reading
# what the far side actually received. Here the far side is the caller.
#
# Boots a control plane (whose synthetic Anthropic replica is the "vendor")
# and three gateways in front of it — guard off, guard on (mask), guard on
# (block) — on free ports, then sends each the SAME streamed request. The mock
# model answers with a synthetic customer record the prompt never contained,
# cut into 5-byte SSE deltas so that no single event holds a whole value.
#
# No Docker, no Presidio, no network beyond loopback, no vendor. ~15 seconds.
# Stops everything it started.
set -euo pipefail
cd "$(dirname "$0")/.."

# Hermetic: keys minted for a compose stack must not leak into these processes.
unset AIRTRAFFIC_SPINE_KEY AIRTRAFFIC_ADMIN_KEY GATEWAY_CONTROL_PLANE_KEY GATEWAY_DETECTORS \
  GATEWAY_FAIL_MODE GATEWAY_RESPONSE_HOLDBACK_BYTES GATEWAY_ALLOWED_HOSTS GATEWAY_ADVERTISE_URL

free_port() { python3 -c 'import socket; s=socket.socket(); s.bind(("127.0.0.1",0)); print(s.getsockname()[1]); s.close()'; }
CP=127.0.0.1:$(free_port)
GW_OFF=127.0.0.1:$(free_port)
GW_MASK=127.0.0.1:$(free_port)
GW_BLOCK=127.0.0.1:$(free_port)

WORK=$(mktemp -d)
PIDS=()
cleanup() {
  for pid in "${PIDS[@]:-}"; do [ -n "$pid" ] && kill "$pid" 2>/dev/null || true; done
  wait 2>/dev/null || true
  rm -rf "$WORK"
}
trap cleanup EXIT

PASS=0; FAIL=0
check() { if eval "$2"; then echo "  ok    $1"; PASS=$((PASS+1)); else echo "  FAIL  $1"; FAIL=$((FAIL+1)); fi; }

echo "→ building both binaries"
go build -o "$WORK/server" ./cmd/air-traffic-server
go build -o "$WORK/gateway" ./cmd/air-traffic-gateway

echo "→ control plane + synthetic vendor on $CP"
AIRTRAFFIC_ADDR=$CP AIRTRAFFIC_EMIT=off AIRTRAFFIC_DATA_DIR="$WORK/data" \
  "$WORK/server" >"$WORK/cp.log" 2>&1 &
PIDS+=($!)

gateway() { # <listen addr> <guard off|on> <action> <log name>
  GATEWAY_LISTEN_ADDR=$1 GATEWAY_RESPONSE_GUARD=$2 GATEWAY_REDACT_ACTION=$3 \
  GATEWAY_UPSTREAMS='{"anthropic":{"base_url":"http://'$CP'/synthetic/anthropic","credential_ref":"env:ANTHROPIC_UPSTREAM_KEY"}}' \
  ANTHROPIC_UPSTREAM_KEY=sk-ant-synthetic-demo GATEWAY_CLIENT_KEYS=gwk-demo \
  GATEWAY_CONTROL_PLANE_URL=http://$CP GATEWAY_OBS_PUSH_INTERVAL=1s \
    "$WORK/gateway" >"$WORK/$4.log" 2>&1 &
  PIDS+=($!)
}
echo "→ gateways: guard off $GW_OFF · guard on/mask $GW_MASK · guard on/block $GW_BLOCK"
gateway "$GW_OFF" off mask gw-off
gateway "$GW_MASK" on mask gw-mask
gateway "$GW_BLOCK" on block gw-block

for i in $(seq 1 50); do curl -sf "http://$CP/api/health" >/dev/null 2>&1 && break; sleep 0.2; done
for gw in "$GW_OFF" "$GW_MASK" "$GW_BLOCK"; do
  for i in $(seq 1 50); do curl -sf "http://$gw/readyz" >/dev/null 2>&1 && break; sleep 0.2; done
  curl -sf "http://$gw/readyz" >/dev/null || { echo "gateway $gw did not come up:"; cat "$WORK"/gw-*.log; exit 1; }
done

# The same request to all three. Nothing sensitive in it — the leak is the
# model's. X-Harness-Leak / X-Harness-Straddle are the mock upstream's controls
# (internal/synthetic/inference.go); a gateway forwards them like any header.
ask() { # <gateway addr> <request id> <stream true|false>
  curl -sN "http://$1/v1/messages" -H 'x-api-key: gwk-demo' -H 'content-type: application/json' \
    -H "X-Gateway-Request-Id: $2" -H 'X-Harness-Leak: on' -H 'X-Harness-Straddle: on' \
    -d '{"model":"claude-demo","max_tokens":128,"stream":'"$3"',"messages":[{"role":"user","content":"Pull up the customer record."}]}'
}
ask "$GW_OFF" demo-off true >"$WORK/off.sse"
ask "$GW_MASK" demo-mask true >"$WORK/mask.sse"
ask "$GW_BLOCK" demo-block true >"$WORK/block.sse"
ask "$GW_MASK" demo-mask-json false >"$WORK/mask.json"

# Reassemble a stream into what a client would display, and show how the
# first few text deltas arrived.
show() { # <label> <sse file>
  python3 - "$1" "$2" <<'PY'
import json, sys
label, path = sys.argv[1], sys.argv[2]
deltas, last = [], ""
for line in open(path):
    if not line.startswith("data: "):
        continue
    try:
        ev = json.loads(line[6:])
    except ValueError:
        continue
    last = ev.get("type", "")
    if ev.get("type") == "content_block_delta":
        deltas.append(ev["delta"].get("text", ""))
    if ev.get("type") == "error":
        deltas.append("  ⟂ " + ev["error"]["message"])
shown = [d for d in deltas if d][:9]
held = next((i for i, d in enumerate(deltas) if d), len(deltas))
print(f"\n  {label}")
print(f"    deltas as received : {' '.join(repr(d) for d in shown)} …")
if held:
    print(f"    the cost           : the first {held} deltas arrived empty while the holdback filled")
print(f"    what the caller saw: {''.join(deltas)}")
print(f"    last event         : {last}")
PY
}
text() { python3 -c '
import json, sys
print("".join(json.loads(l[6:]).get("delta", {}).get("text", "") for l in open(sys.argv[1]) if l.startswith("data: {")))' "$1"; }

echo
echo "── the same streamed reply, three ways ────────────────────────────────"
show "guard OFF  (the relay as it has always been: byte-faithful)" "$WORK/off.sse"
show "guard ON, action mask" "$WORK/mask.sse"
show "guard ON, action block" "$WORK/block.sse"
echo
echo "  unstreamed, guard ON / mask:"
python3 -c 'import json,sys; print("    " + json.load(open(sys.argv[1]))["content"][0]["text"])' "$WORK/mask.json"

OFF_TEXT=$(text "$WORK/off.sse")
MASK_TEXT=$(text "$WORK/mask.sse")
BLOCK_TEXT=$(text "$WORK/block.sse")
VALUES=("900-12-3456" "4111 1111 1111 1111" "dana.reyes@example.org" "415-555-0132")

echo
echo "── checks ─────────────────────────────────────────────────────────────"
for v in "${VALUES[@]}"; do
  check "guard off: '$v' reached the caller (the leak is real)" '[[ "$OFF_TEXT" == *"$v"* ]]'
done
check "guard off: no single SSE event carried a whole value (it was split)" \
  '! grep -qE "900-12-3456|4111 1111 1111 1111|dana.reyes@example.org|415-555-0132" "$WORK/off.sse"'
for v in "${VALUES[@]}"; do
  check "guard on : '$v' never reached the caller" '[[ "$MASK_TEXT" != *"$v"* ]] && ! grep -qF "$v" "$WORK/mask.json"'
done
check "guard on : four typed placeholders in its place" \
  '[[ "$MASK_TEXT" == *"[SSN]"*"[CREDIT_CARD]"*"[EMAIL]"*"[PHONE]"* ]]'
check "guard on : the order-number lookalike ORD-123-45-6789 is untouched" '[[ "$MASK_TEXT" == *"ORD-123-45-6789"* ]]'
check "guard on : stream still ends message_delta → message_stop" \
  '[ "$(grep -c "^event: message_stop" "$WORK/mask.sse")" = 1 ] && [ "$(grep -c "^event: message_delta" "$WORK/mask.sse")" = 1 ]'
# Checked on the reassembled text, not the raw events: with 5-byte deltas no
# single event holds even the SSN's first five characters, so a grep of the
# raw stream could never fail.
check "block    : stream cut with an in-band error before the first value" \
  'grep -q "^event: error" "$WORK/block.sse" && [[ "$BLOCK_TEXT" != *"900-1"* ]]'

sleep 2.5 # one report push (GATEWAY_OBS_PUSH_INTERVAL=1s) and a heartbeat

echo
echo "── what the control plane knows about it (metadata only) ──────────────"
curl -sf "http://$CP/api/gateway/requests?limit=20" >"$WORK/feed.json"
python3 - "$WORK/feed.json" <<'PY'
import json, sys
rows = {r["request_id"]: r for r in json.load(open(sys.argv[1]))["requests"]}
for rid in ("demo-off", "demo-mask", "demo-block", "demo-mask-json"):
    r = rows.get(rid)
    if not r:
        print(f"  {rid:15} (no report yet)"); continue
    reds = ", ".join(f'{x["type"]}@{x["path"]}[{x["start"]}:{x["end"]}]' for x in r.get("response_redactions", []))
    print(f'  {rid:15} request={r["action"]:5} response_guard={r.get("response_guard", "—"):8} '
          f'response_action={r.get("response_action", "—"):5} {reds}')
PY
check "feed: the masked stream reports 4 response redactions, by type and offset" \
  "python3 -c 'import json,sys; r=[x for x in json.load(open(sys.argv[1]))[\"requests\"] if x[\"request_id\"]==\"demo-mask\"][0]; sys.exit(0 if r[\"response_action\"]==\"mask\" and len(r[\"response_redactions\"])==4 else 1)' \"$WORK/feed.json\""
check "feed: no planted value anywhere in the control plane's copy" \
  '! grep -qE "900-12-3456|4111 1111 1111 1111|dana.reyes@example.org|415-555-0132" "$WORK/feed.json"'
check "logs: no planted value in any gateway log line" \
  '! grep -qE "900-12-3456|4111 1111 1111 1111|dana.reyes@example.org|415-555-0132" "$WORK"/gw-mask.log "$WORK"/gw-block.log'
check "status: the guarded gateways announce the guard and its 64-byte holdback" \
  "[ \"\$(curl -sf http://$CP/api/gateway/status | grep -c '\"response_holdback_bytes\": 64')\" = 2 ]"
check "audit: the refused reply raised gateway.response_block" \
  "curl -sf http://$CP/api/audit | grep -c 'gateway.response_block' >/dev/null"

echo
echo "$PASS passed, $FAIL failed"
[ $FAIL -eq 0 ]
