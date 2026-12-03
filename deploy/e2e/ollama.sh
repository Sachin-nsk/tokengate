#!/usr/bin/env bash
# Local-model smoke test (ADR 0007): the gateway routes the ticket classifier to a real
# Ollama model, buffered and streamed, and meters it like any other upstream.
# Usage (repo root): bash deploy/e2e/ollama.sh        Needs Docker; pulls ~400 MB once.
set -euo pipefail

cd "$(dirname "$0")/.."            # deploy/
COMPOSE=(docker compose -f docker-compose.yml --profile local)
MODEL=qwen2.5:0.5b

restore() { git checkout -- policies.yaml 2>/dev/null || true; }
dump() {
  echo "::group::compose logs"
  "${COMPOSE[@]}" logs --no-color --tail 200 gateway ollama ollama-pull || true
  echo "::endgroup::"
}
trap 'status=$?; [ $status -ne 0 ] && dump; restore; exit $status' EXIT

ch() { "${COMPOSE[@]}" exec -T clickhouse clickhouse-client --user tokengate --password tokengate-dev -q "$1"; }
check() {
  local got; got=$(ch "$2")
  if [ "$got" != "1" ]; then echo "FAIL: $1 (got: $got)"; exit 1; fi
  echo "ok: $1"
}
wait_for() {
  local what=$1 secs=$2; shift 2
  for _ in $(seq "$secs"); do "$@" >/dev/null 2>&1 && { echo "ready: $what"; return 0; }; sleep 1; done
  echo "timeout waiting for $what"; exit 1
}
msg() { # msg <stream true|false>
  curl -fsS localhost:8080/v1/messages \
    -H 'X-Tokengate-Key: tg-dev-demo' -H 'X-Tokengate-Feature: ticket-classifier' \
    -H 'anthropic-version: 2023-06-01' -H 'content-type: application/json' \
    -d "{\"model\":\"claude-opus-5-5\",\"max_tokens\":16,\"stream\":$1,
         \"system\":\"Classify the support ticket into exactly one label: billing, bug, feature_request, account, other. Reply with the label only.\",
         \"messages\":[{\"role\":\"user\",\"content\":\"Ticket: I was charged twice this month (run $RANDOM)\"}]}"
}

echo "== start stack with Ollama"
"${COMPOSE[@]}" up -d --build gateway fake-upstream kafka kafka-init clickhouse clickhouse-migrate redis ollama ollama-pull
wait_for gateway 180 curl -fsS localhost:8080/healthz
pulled() { "${COMPOSE[@]}" exec -T ollama ollama list | grep -q "$MODEL"; }
wait_for "$MODEL pulled" 600 pulled

echo "== route the ticket classifier to $MODEL"
cp examples/policies.local.yaml policies.yaml
reloaded() { curl -fsS -H 'Authorization: Bearer dev-admin-token' localhost:8081/admin/v1/policies | grep -q v3-local; }
wait_for "policy reload" 30 reloaded

echo "== one buffered and one streamed request"
body=$(msg false); echo "$body"
grep -q "\"model\":\"$MODEL\"" <<<"$body" || { echo "FAIL: buffered answer did not come from $MODEL"; exit 1; }
grep -q '"usage"' <<<"$body" || { echo "FAIL: no usage in the buffered answer"; exit 1; }
echo "ok: buffered request served by $MODEL"
stream=$(msg true)
grep -q 'message_stop' <<<"$stream" || { echo "FAIL: stream did not complete"; echo "$stream"; exit 1; }
echo "ok: streamed request completed"

echo "== demo traffic for the classifier"
"${COMPOSE[@]}" --profile demo run --rm traffic -n 60 --rate 4 --concurrency 4 --seed 5 \
  --feature ticket-classifier --max-errors 0
sleep 15   # events flow through Kafka

check "local requests are metered on the ollama upstream" \
  "SELECT countIf(upstream = 'ollama' AND served_model = '$MODEL') > 0 FROM tokengate.llm_events FINAL"
check "local requests cost nothing at the default estimate, against a real baseline" \
  "SELECT sumIf(cost_usd, upstream = 'ollama') = 0 AND minIf(baseline_cost_usd, upstream = 'ollama') > 0 FROM tokengate.llm_events FINAL"
check "local costs are flagged as estimates, cache hits are not" \
  "SELECT countIf(upstream = 'ollama' AND NOT cost_estimate) = 0 AND countIf(response_cache = 'hit' AND cost_estimate) = 0 FROM tokengate.llm_events FINAL"
check "local usage was recorded" \
  "SELECT sumIf(input_tokens, upstream = 'ollama') > 0 AND sumIf(output_tokens, upstream = 'ollama') > 0 FROM tokengate.llm_events FINAL"

echo "== local route summary"
ch "SELECT served_model, upstream, route_reason, response_cache, cost_estimate, count() n, round(avg(total_ms)) avg_ms, sum(cost_usd) cost, sum(baseline_cost_usd) baseline FROM tokengate.llm_events FINAL WHERE feature = 'ticket-classifier' GROUP BY ALL ORDER BY n DESC FORMAT PrettyCompact"

echo "OLLAMA SMOKE PASSED"
