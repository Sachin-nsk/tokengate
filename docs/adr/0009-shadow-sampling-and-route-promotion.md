# 0009 — Shadow sampling and route promotion mechanics

Status: Accepted · 2026-12-03

## Context
ADR 0006 decides *that* optimised routes are shadow-evaluated and promoted by a quality
gate. This records *how*, because several choices touch the non-negotiables: prompts
must not be stored by default (invariant 3), nothing on the request path may call Python
(D2), and evaluation spend must be separable from production spend (D6).

## Decision
- **Sampling in the gateway.** A feature's `shadow_sample_rate` selects routed requests
  (rules or learned, never passthrough). The gateway publishes a sample to
  `tokengate.shadow_samples.v1` after the response is complete: the client request, the
  answer text, served and replay model. Streams are sampled too: the answer is collected
  from the deltas only when the request was selected. Cache hits and failures are not
  sampled.
- **Two modes.** *active*: the route serves traffic; the judge replays the client request
  on the baseline model. *candidate* (or rolled back): traffic stays on the requested
  model; the judge replays on the route's target. A candidate learned route replays on a
  random cheaper candidate (exploration), so every candidate gets labels before the
  router model exists.
- **Prompts only in transit.** The samples topic carries text and is configured with
  short retention; ClickHouse stores verdicts only (`shadow_scores`, no text).
- **Replays go through the gateway.** The judge calls the gateway with its own API key and
  `X-Tokengate-Shadow-Of: <request id>`. The header is honoured only for the judge key;
  such calls skip limits, caches and routing and are metered as `route_reason = shadow`,
  which every savings query excludes and the Quality dashboard reports as evaluation
  spend. The judge also enforces a daily budget.
- **Scoring.** Per feature: `exact`, `json` (required keys) or `llm` (pairwise, positions
  randomised, identical answers are ties without a call). Verdicts are from the optimised
  answer's point of view: win, tie, loss, error; errors count against the route.
- **Promotion state lives in Redis**, not in the policy file. The controller reads
  `quality_hourly`, applies each route's gate and writes overrides through the admin API
  (`PUT /admin/v1/routes/{feature}`); gateways poll the hash every 5 s. The policy file
  stays the operator's declared intent; an override is visible in the admin API and is
  removed with `DELETE`. A rolled-back route stays rolled back until an operator acts.

## Alternatives
- **Judge consumes `llm_events` and re-runs prompts from storage:** needs prompt
  storage, breaking invariant 3.
- **Gateway calls the judge synchronously:** a network hop on the request path (D2).
- **Controller edits `policies.yaml`:** mixes declared and automatic state and needs
  write access to config; Redis overrides are reversible and auditable via the API.

## Consequences
- With Redis down, overrides keep their last polled value and new ones cannot be set;
  traffic is unaffected (fail open).
- Shadow evaluation against the real API costs money; it stays off (sample rate 0) until a
  paid run is agreed (OPEN-QUESTIONS).
- Exploration evaluates candidates on live prompts, so a router trained on these labels
  reflects the real traffic mix.
