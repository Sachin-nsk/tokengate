# Case study: one demo run, end to end

**Read this first.** Every number below comes from the fake upstream, not from Claude.
The fake upstream returns real-shaped Messages API responses with usage derived from the
request, priced at the real list prices in `deploy/prices.yaml`. Its "quality" comes from a
deterministic model where each model tier can answer requests up to a certain
difficulty. The run shows that the **mechanism** works: metering, levers, shadow
evaluation, promotion and rollback. It is **not** evidence of how much any lever saves, or
how much quality it costs, on real Claude traffic. Those numbers (S2, S3) need a paid run,
which has not been agreed (see `docs/OPEN-QUESTIONS.md`).

Source: CI run `47106101175` (`e2e` and `load` jobs), 2026-12-03, reproducible with
`bash deploy/e2e/run.sh`.

## Setup

- Five synthetic features from `ai/src/tokengate_ai/workloads.py`, all calling
  `claude-opus-5-5` as an unoptimised app would.
- Phase 1: 400 requests with every feature on `passthrough` (the baseline period).
- Phase 2: `deploy/examples/policies.optimised.yaml` hot-reloaded, then 1,200 requests.
- The shadow judge replays sampled requests through the gateway; the promotion controller
  runs one pass at the end.

## 1. Savings mechanics (phase 2, USD)

Savings are measured per request against a counterfactual baseline: the same request
on the feature's baseline model with no caching (ADR 0006).

| Feature | Levers | Requests | Cost | Baseline | Saved |
|---|---|---:|---:|---:|---:|
| ticket-classifier | Haiku + low effort, exact response cache (468 hits) | 483 | 0.0001 | 0.1472 | 99.9 % |
| rag-qa | Sonnet, prompt caching of the shared manual | 260 | 0.5105 | 6.1178 | 91.7 % |
| summarizer | Haiku + low effort (failed quality, rolled back) | 138 | 0.0490 | 1.9616 | 97.5 % |
| support-chat | Learned router, still a candidate during the run | 223 | 0.5075 | 0.5075 | 0 % |
| code-review | Control group: Opus, prompt caching only | 96 | 0.3873 | 0.3873 | 0 % |
| **Total** | | 1,200 | 1.4544 | 9.1214 | 84.1 % |

The 84 % total is **not** a savings figure, for two reasons:

1. **The summarizer saving is not real.** Its cheap route lost on quality (below), so the
   controller rolled it back. Counting only routes that passed their gate gives
   1.4054 / 7.1598 = **80.4 % saved**. In production, the dashboards would show that saving
   disappearing after the rollback.
2. **The workload is synthetic.** The ticket queue is Zipf-distributed over 12 tickets, so
   97 % of classifier requests are exact repeats. Real cache hit rates depend entirely on
   the traffic.

Evaluation spend is reported separately (route_reason = shadow): 120 replays cost
$1.0176. The demo samples 25–50 % of routed requests so it reaches a decision quickly. A
production setting would sample a few percent.

## 2. Quality gate: one promotion, one rollback

| Feature | Mode | Candidate | Judged | Win-or-tie | Gate | Outcome |
|---|---|---|---:|---:|---|---|
| support-chat | candidate | Haiku | 33 | 0.970 | 0.90 over 30 | promoted (with Sonnet) |
| support-chat | candidate | Sonnet | 30 | 1.000 | | |
| summarizer | active | Haiku | 32 | 0.219 | 0.90 over 20 | **rolled back** |
| rag-qa | active | Sonnet | 22 | 1.000 | 0.90 over 40 | stays active, not enough samples |
| ticket-classifier | active | Haiku | 3 | 1.000 | 0.90 over 40 | stays active; cache hits are not sampled |

`support-chat` ran as a candidate. Clients got Opus answers while the judge checked what
Haiku and Sonnet would have said (exploration, ADR 0009). After its gate passed, the
controller promoted it through the admin API. `summarizer` sent long articles to Haiku at
low effort, which the simulated model gets wrong most of the time. The controller rolled
it back. Gateways apply an override at their next poll (every 5 s), which sends the
feature's traffic back to the requested model.

## 3. Learned router

After the run, `router-train` joined the verdicts with the request features the gateway
logged and fitted one logistic regression per candidate. For Haiku: 68 labelled
requests across features (62 % good), held-out accuracy 0.93, AUC 0.95. Sonnet was
skipped because all 52 of its samples were wins or ties, so there was nothing to learn. The gateway hot-loads the
exported JSON and scores requests in-process (`gateway/internal/router`).

## 4. Gateway overhead (S1)

k6 sent 24,002 requests at 400 requests/s, 30 % streamed, with the optimised policies and
Redis enabled. The fake upstream added a 50 ms latency.

| | p50 | p90 | p99 |
|---|---:|---:|---:|
| Gateway overhead (total − upstream time) | 0.22 ms | 0.45 ms | **0.89 ms** |
| End-to-end, as seen by k6 | 52.9 ms | 55.7 ms | 57.4 ms |

S1 (p99 overhead < 2 ms) is met. No requests failed. CI runs this on every push. The
runner is a shared 4-vCPU machine, so treat the numbers as an upper bound.

## 5. Dashboards

CI opens every provisioned dashboard in headless Chromium after the run, fails on any
panel error, and keeps full-page screenshots as a build artifact. The ones in
[`docs/img`](img) come from a later run of the same script, so their figures differ a
little from the tables above.

| Overview | Quality |
|---|---|
| ![Overview](img/grafana-overview.png) | ![Quality](img/grafana-quality.png) |
| **Routing** | **Gateway health** |
| ![Routing](img/grafana-routing.png) | ![Gateway health](img/grafana-gateway.png) |

## What is measured, and what is not

| Claim | Status |
|---|---|
| S1 overhead p99 < 2 ms | measured, every CI run |
| S4 fail open (Redis, Kafka down) | measured, every CI run: 200 of 200 requests succeed with Redis and Kafka stopped |
| Cost accounting from provider usage at list prices | tested (`pricing`, `pipeline`) |
| Savings on real Claude traffic (S2) | **not measured**: needs a paid run |
| Quality of routed Claude answers (S3) | **not measured**: needs a paid run |

## Limitations

- Baseline cost re-prices the served model's token counts on the baseline model.
  Tokenizers differ between models, so the baseline is an estimate of the same size, not
  an exact one (ADR 0006).
- The exact-match judge is right for labels and IDs, and wrong for free text. A real run
  would switch free-text features to the `llm` method, which costs money per judgement.
- Win-or-tie at 30–60 samples has a wide confidence interval. The gate parameters in
  the demo policies are set for a short demo, not for production.
