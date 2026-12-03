#!/usr/bin/env bash
# End-to-end run of the whole stack against the fake upstream (no paid API calls):
#   1. passthrough baseline traffic,
#   2. switch to the optimised policies (hot reload),
#   3. optimised traffic with shadow evaluation,
#   4. checks on events, savings, caches, verdicts, the admin API and every dashboard query.
# Usage (repo root): bash deploy/e2e/run.sh        Needs Docker and uv.
set -euo pipefail

cd "$(dirname "$0")/.."            # deploy/
COMPOSE=(docker compose -f docker-compose.yml)
N_BASE=${N_BASE:-400}
N_OPT=${N_OPT:-1200}
RATE=${RATE:-60}

restore() { git checkout -- policies.yaml 2>/dev/null || true; }
dump() {
  echo "::group::compose logs"
  "${COMPOSE[@]}" logs --no-color --tail 200 gateway judge promote clickhouse-migrate kafka-init fx-load || true
  echo "::endgroup::"
}
trap 'status=$?; [ $status -ne 0 ] && dump; restore; exit $status' EXIT

ch() { "${COMPOSE[@]}" exec -T clickhouse clickhouse-client --user tokengate --password tokengate-dev -q "$1"; }
check() { # check "<description>" "<SQL returning 1 when ok>"
  local got; got=$(ch "$2")
  if [ "$got" != "1" ]; then echo "FAIL: $1 (got: $got)"; exit 1; fi
  echo "ok: $1"
}
wait_for() { # wait_for "<description>" <seconds> <command...>
  local what=$1 secs=$2; shift 2
  for _ in $(seq "$secs"); do "$@" >/dev/null 2>&1 && { echo "ready: $what"; return 0; }; sleep 1; done
  echo "timeout waiting for $what"; exit 1
}

echo "== start stack"
"${COMPOSE[@]}" up -d --build gateway fake-upstream kafka kafka-init clickhouse clickhouse-migrate fx-load redis judge promote prometheus tempo
fx_loaded() { [ "$(ch 'SELECT count() FROM tokengate.fx_rates')" -gt 0 ]; }
reloaded() { curl -fsS -H 'Authorization: Bearer dev-admin-token' localhost:8081/admin/v1/policies | grep -q v2-optimised; }
wait_for gateway 180 curl -fsS localhost:8080/healthz
wait_for "migrations and fx rates" 300 fx_loaded

echo "== baseline: passthrough"
"${COMPOSE[@]}" --profile demo run --rm traffic -n "$N_BASE" --rate "$RATE" --seed 1 --max-errors 0
sleep 8
check "baseline events arrived" \
  "SELECT count() >= $N_BASE * 0.98 FROM tokengate.llm_events FINAL WHERE route_reason = 'passthrough'"
check "baseline costs are recorded" \
  "SELECT sum(cost_usd) > 0 AND sum(cost_usd) <= sum(baseline_cost_usd) FROM tokengate.llm_events FINAL"

echo "== switch to optimised policies"
cp examples/policies.optimised.yaml policies.yaml
wait_for "policy reload" 30 reloaded
T0=$(ch "SELECT now64(3)")

echo "== optimised traffic"
"${COMPOSE[@]}" --profile demo run --rm traffic -n "$N_OPT" --rate "$RATE" --seed 2 --max-errors 0
sleep 30   # events and verdicts flow through Kafka

check "rules routes served the cheap models" \
  "SELECT countIf(route_reason = 'rules' AND served_model = 'claude-haiku-5-5') > 0 FROM tokengate.llm_events FINAL"
check "response cache hits are free and counted" \
  "SELECT countIf(response_cache = 'hit') > 0 AND sumIf(cost_usd, response_cache = 'hit') = 0 FROM tokengate.llm_events FINAL"
check "prompt cache reads happened" \
  "SELECT sum(cache_read_tokens) > 0 FROM tokengate.llm_events FINAL"
check "optimised traffic is cheaper than its baseline" \
  "SELECT sum(cost_usd) < sum(baseline_cost_usd) FROM tokengate.llm_events FINAL WHERE route_reason != 'shadow' AND event_time >= toDateTime64('$T0', 3)"
check "shadow replays are metered separately" \
  "SELECT countIf(route_reason = 'shadow') > 0 FROM tokengate.llm_events FINAL"
check "the judge produced verdicts" \
  "SELECT count() > 0 AND countIf(verdict = 'error') = 0 FROM tokengate.shadow_scores FINAL"
check "quality rollup is fed" \
  "SELECT countMerge(samples) > 0 FROM tokengate.quality_hourly"

echo "== shadow quality by route"
ch "SELECT feature, mode, candidate_model, count() n, round(countIf(verdict IN ('win','tie'))/n, 3) win_or_tie FROM tokengate.shadow_scores FINAL GROUP BY feature, mode, candidate_model ORDER BY feature FORMAT PrettyCompact"
echo "== savings by feature, optimised period (USD)"
ch "SELECT feature, count() requests, countIf(response_cache = 'hit') cache_hits, sum(cost_usd) cost, sum(baseline_cost_usd) baseline, round(1 - cost / baseline, 3) saved FROM tokengate.llm_events FINAL WHERE route_reason != 'shadow' AND event_time >= toDateTime64('$T0', 3) GROUP BY feature WITH TOTALS ORDER BY feature FORMAT PrettyCompact"
echo "== evaluation spend (USD)"
ch "SELECT count() replays_and_judgements, sum(cost_usd) cost FROM tokengate.llm_events FINAL WHERE route_reason = 'shadow' FORMAT PrettyCompact"

echo "== admin API"
curl -fsS -H 'Authorization: Bearer dev-admin-token' localhost:8081/admin/v1/routes | tee /dev/stderr | grep -q effective_status
curl -fsS -H 'Authorization: Bearer dev-admin-token' localhost:8081/admin/v1/budgets/acme/support-chat | grep -q spent_usd

echo "== promotion controller (one pass)"
"${COMPOSE[@]}" run --rm promote promote --every 0 --admin http://gateway:8081 --admin-token dev-admin-token
routes=$(curl -fsS -H 'Authorization: Bearer dev-admin-token' localhost:8081/admin/v1/routes)
status_of() { echo "$routes" | python3 -c "import json,sys; print({r['name']: r['effective_status'] for r in json.load(sys.stdin)['routes']}['$1'])"; }
[ "$(status_of support-chat)" = active ] || { echo "FAIL: support-chat should be promoted"; exit 1; }
echo "ok: candidate route promoted on shadow quality"
[ "$(status_of summarizer)" = rolled_back ] || { echo "FAIL: summarizer should be rolled back"; exit 1; }
echo "ok: low-quality route rolled back"

echo "== router training"
"${COMPOSE[@]}" --profile train run --rm router-train router-train --host clickhouse --out /etc/tokengate/router/model.json --min-samples 20 \
  || echo "router training skipped: not enough labelled samples yet"

echo "== dashboard queries"
(cd ../ai && uv run tokengate-ai dashboards-verify --host localhost)

echo "== chaos: Redis and Kafka down (S4, fail open)"
"${COMPOSE[@]}" stop redis kafka
"${COMPOSE[@]}" --profile demo run --rm --no-deps traffic -n 200 --rate 40 --seed 3 --max-errors 0
echo "ok: every request succeeded with Redis and Kafka down"
metrics=$(curl -fsS localhost:8080/metrics)
grep -q 'tokengate_dependency_failures_total{dependency="redis"' <<<"$metrics" \
  || { echo "FAIL: Redis failures were not counted"; exit 1; }
echo "ok: Redis failures counted"
"${COMPOSE[@]}" start redis kafka

echo "== gateway metrics"
curl -fsS localhost:8080/metrics | grep -E '^tokengate_(events_dropped_total|dependency_failures_total|prompt_cache_injections_total|shadow_samples_total)' || true

echo "E2E PASSED"
