# Progress

## Week 0 — Repo and design
- [x] Repo created, plan, ADRs 0001–0006
- [x] Plan reviewed by the user

## Week 1 — Toolchain, CI, local stack
- [x] Install Go 1.27 and start Docker Desktop (local Go is blocked by Windows Application Control; builds run in Docker, see docs/DEV.md)
- [x] Go module + Python project skeletons with lint and test passing
- [x] GitHub Actions: lint, test, build, image scan (written; first run happens after push)
- [x] Compose: Kafka (KRaft), ClickHouse, Redis, Prometheus, Grafana, Tempo (all healthy, Grafana datasources connect)
- [x] Fake upstream (Anthropic-compatible mock)

## Week 2 — Passthrough proxy
- [x] Non-streaming and SSE streaming passthrough
- [x] API keys (hashed), feature tagging
- [x] Usage extraction, Prometheus metrics, OTel traces, graceful shutdown

## Week 3 — Metering pipeline
- [x] Events → Kafka → ClickHouse (verified end to end with Compose)
- [x] Cost and baseline cost, price table, FX table (ADR 0008)
- [x] Grafana Overview and Features dashboards (every panel query verified in CI and every dashboard rendered in headless Chromium)
- [x] Traffic generator
- [x] Baseline run (CI e2e job)

## Week 4 — Caching
- [x] Prompt-cache injector, cache-breaker detection
- [x] Exact response cache with SSE replay
- [x] Fail-open tests (Redis down, circuit breaker)
- [x] Chaos tests against the Compose stack (Redis and Kafka stopped, 0 failed requests, CI)

## Week 5 — Policies and routing rules
- [x] YAML policies with hot reload, capability-table validation
- [x] Rules router + effort, escalation on max_tokens / refusal / invalid JSON
- [x] Budgets, rate limits
- [x] Admin API (api/admin.openapi.yaml)

## Week 6 — Quality
- [x] Shadow sampling (gateway) and judge (Python), ADR 0009
- [x] Quality dashboard, automatic promote / rollback (controller + Redis overrides)

## Week 7 — Learned routing
- [x] Router serving in Go (feature extraction, logistic regression, hot reload)
- [x] Router training (Python), candidate exploration
- [x] Cascade with escalation, routing dashboard

## Week 8 — Proof
- [x] k6 load tests (S1: p99 overhead 0.89 ms at 400 req/s, CI)
- [x] Case study, README

## Hardening (2026-12-12 audit)
- [x] Shadow-judge replays are never escalated (a cheap candidate's answer was replaced by the baseline's, inflating win-or-tie)
- [x] Escalation restores the client's `output_config` instead of keeping the route's `effort: low`
- [x] Metric labels and the cache-breaker map are bounded: unknown models and features report as `other`
- [x] Startup warns when an upstream's `api_key_env` is empty (client credentials are then forwarded, as documented)
- [x] `/metrics` moved off the client port to `TOKENGATE_METRICS_ADDR` (default `:9102`)
