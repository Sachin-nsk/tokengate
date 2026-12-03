-- Schema tests. Run ONLY against a throwaway ClickHouse (CI service container): they
-- truncate tables. Each check raises an exception on failure via throwIf.

TRUNCATE TABLE tokengate.llm_events;
TRUNCATE TABLE tokengate.cost_by_feature_hourly;
TRUNCATE TABLE tokengate.latency_by_route_hourly;
TRUNCATE TABLE tokengate.fx_rates;
TRUNCATE TABLE tokengate.shadow_scores;
TRUNCATE TABLE tokengate.quality_hourly;

-- 1. An event exactly as the gateway serialises it parses (unknown fields ignored,
--    missing router_features defaulted). The same request_id is delivered twice.
INSERT INTO tokengate.llm_events SETTINGS input_format_skip_unknown_fields = 1 FORMAT JSONEachRow
{"schema_version":1,"event_time":"2026-11-02 10:00:00.123","request_id":"0b6f3c1e-8d2a-4f7b-9c1d-2e3f4a5b6c7d","tenant":"acme","feature":"ticket-classifier","api_key_id":"demo","env":"test","upstream":"anthropic","requested_model":"claude-opus-5-5","served_model":"claude-haiku-5-5","baseline_model":"claude-opus-5-5","effort":"low","route_reason":"rules","response_cache":"miss","stream":false,"attempts":1,"input_tokens":1000,"output_tokens":100,"cache_read_tokens":0,"cache_write_tokens":0,"ttft_ms":120.5,"total_ms":130.25,"gateway_overhead_ms":0.4,"http_status":200,"status":"ok","stop_reason":"end_turn","error_type":"","cost_usd":1.000000000,"baseline_cost_usd":6.000000000,"price_version":"2026-11-03","prompt_prefix_hash":"0123456789abcdef0123456789abcdef","request_hash":"fedcba9876543210fedcba9876543210","shadow_sampled":false,"a_future_field":42}
{"schema_version":1,"event_time":"2026-11-02 10:00:00.123","request_id":"0b6f3c1e-8d2a-4f7b-9c1d-2e3f4a5b6c7d","tenant":"acme","feature":"ticket-classifier","api_key_id":"demo","env":"test","upstream":"anthropic","requested_model":"claude-opus-5-5","served_model":"claude-haiku-5-5","baseline_model":"claude-opus-5-5","effort":"low","route_reason":"rules","response_cache":"miss","stream":false,"attempts":1,"input_tokens":1000,"output_tokens":100,"cache_read_tokens":0,"cache_write_tokens":0,"ttft_ms":120.5,"total_ms":130.25,"gateway_overhead_ms":0.4,"http_status":200,"status":"ok","stop_reason":"end_turn","error_type":"","cost_usd":1.000000000,"baseline_cost_usd":6.000000000,"price_version":"2026-11-03","prompt_prefix_hash":"0123456789abcdef0123456789abcdef","request_hash":"fedcba9876543210fedcba9876543210","shadow_sampled":false}
{"schema_version":1,"event_time":"2026-11-03 09:00:00.000","request_id":"1b6f3c1e-8d2a-4f7b-9c1d-2e3f4a5b6c7d","tenant":"acme","feature":"ticket-classifier","route_reason":"rules","response_cache":"hit","status":"ok","cost_usd":0,"baseline_cost_usd":2.5,"router_features":[1.5,0,3]}
{"schema_version":1,"event_time":"2026-11-05 09:00:00.000","request_id":"2b6f3c1e-8d2a-4f7b-9c1d-2e3f4a5b6c7d","tenant":"acme","feature":"summarizer","route_reason":"passthrough","response_cache":"bypass","status":"ok","cost_usd":1,"baseline_cost_usd":1}

SELECT throwIf(count() != 3, 'duplicate delivery must collapse under FINAL') FROM tokengate.llm_events FINAL;
SELECT throwIf(sum(cost_usd) != toDecimal64(2, 9), 'exact cost sum') FROM tokengate.llm_events FINAL;
SELECT throwIf(any(router_features) != [1.5, 0, 3], 'router_features parsed')
FROM tokengate.llm_events WHERE request_id = toUUID('1b6f3c1e-8d2a-4f7b-9c1d-2e3f4a5b6c7d');

-- 2. Rollups are fed on insert (before dedup), as documented.
SELECT throwIf(sum(requests) != 4, 'rollup counts every delivery') FROM tokengate.cost_by_feature_hourly;
SELECT throwIf(sum(baseline_cost_usd) != toDecimal128(15.5, 9), 'rollup baseline sum')
FROM tokengate.cost_by_feature_hourly;
SELECT throwIf(length(quantilesMerge(0.5, 0.9, 0.99)(total_ms)) != 3, 'latency quantiles')
FROM tokengate.latency_by_route_hourly;

-- 3. FX: history never moves (ADR 0008).
INSERT INTO tokengate.fx_rates (date, currency, per_usd, revision, source, loaded_at) VALUES
    ('2026-11-02', 'INR', 84.50, 1, 'test', '2026-11-02 12:00:00'),
    ('2026-11-03', 'INR', 84.80, 1, 'test', '2026-11-03 12:00:00');

CREATE TEMPORARY TABLE before_change AS
SELECT toDate(event_time) AS d, sum(cost) AS c, sum(baseline_cost) AS b
FROM tokengate.events_in_currency(currency = 'INR', pinned_date = '1970-01-01')
GROUP BY d;

-- 2026-11-02: one 1 USD event (delivered twice, counted once) at 84.50.
SELECT throwIf((SELECT c FROM before_change WHERE d = '2026-11-02') != 84.5, '1 USD at 84.50');
-- 2026-11-05 has no own rate: latest earlier (11-03), not latest overall.
SELECT throwIf((SELECT c FROM before_change WHERE d = '2026-11-05') != 84.8, 'gap uses latest earlier rate');

-- Publish a new rate for 11-05 and a late correction for 11-02 (loaded after it closed).
INSERT INTO tokengate.fx_rates (date, currency, per_usd, revision, source, loaded_at) VALUES
    ('2026-11-05', 'INR', 90.00, 1, 'test', '2026-11-05 08:00:00'),
    ('2026-11-02', 'INR', 99.00, 2, 'test', '2026-11-20 08:00:00');

SELECT throwIf(count() != 0, 'past days changed after a new rate or a late correction')
FROM before_change AS b
INNER JOIN
(
    SELECT toDate(event_time) AS d, sum(cost) AS c, sum(baseline_cost) AS b
    FROM tokengate.events_in_currency(currency = 'INR', pinned_date = '1970-01-01')
    GROUP BY d
) AS a USING (d)
WHERE d < '2026-11-05' AND (a.c != b.c OR a.b != b.b);

SELECT throwIf((
    SELECT sum(cost) FROM tokengate.events_in_currency(currency = 'INR', pinned_date = '1970-01-01')
    WHERE toDate(event_time) = '2026-11-05') != 90, 'today uses today''s rate');

-- Pinned mode converts every day at one rate.
SELECT throwIf((
    SELECT sum(cost) FROM tokengate.events_in_currency(currency = 'INR', pinned_date = '2026-11-03')) != 2 * 84.8,
    'pinned rate applies to the whole range');

-- USD is the identity.
SELECT throwIf((SELECT sum(cost) FROM tokengate.events_in_currency(currency = 'USD', pinned_date = '1970-01-01')) != 2,
    'USD identity');

-- Rollup conversion (rollups count the redelivered copy too).
SELECT throwIf((SELECT sum(cost) FROM tokengate.cost_hourly_in_currency(currency = 'INR', pinned_date = '1970-01-01')) != 169 + 0 + 90,
    'rollup conversion');

-- 4. Shadow scores: a verdict as the judge serialises it parses; the quality rollup counts
--    win-or-tie per feature and candidate.
INSERT INTO tokengate.shadow_scores SETTINGS input_format_skip_unknown_fields = 1 FORMAT JSONEachRow
{"scored_at":"2026-11-02 10:05:00.000","event_time":"2026-11-02 10:00:00.123","request_id":"0b6f3c1e-8d2a-4f7b-9c1d-2e3f4a5b6c7d","tenant":"acme","feature":"ticket-classifier","mode":"active","candidate_model":"claude-haiku-5-5","candidate_effort":"low","baseline_model":"claude-opus-5-5","verdict":"tie","score":0.5,"method":"exact","judge_model":"","replay_cost_usd":0.006,"judge_cost_usd":0,"error":"","extra":1}
{"scored_at":"2026-11-02 10:05:01.000","event_time":"2026-11-02 10:10:00.000","request_id":"3b6f3c1e-8d2a-4f7b-9c1d-2e3f4a5b6c7d","tenant":"acme","feature":"ticket-classifier","mode":"active","candidate_model":"claude-haiku-5-5","candidate_effort":"low","baseline_model":"claude-opus-5-5","verdict":"loss","score":0,"method":"llm","judge_model":"claude-sonnet-5-5","replay_cost_usd":0.006,"judge_cost_usd":0.002,"error":""}

SELECT throwIf(count() != 2, 'shadow scores parsed') FROM tokengate.shadow_scores;
SELECT throwIf(
    (SELECT countIfMerge(win_or_tie) / countMerge(samples) FROM tokengate.quality_hourly
     WHERE feature = 'ticket-classifier' AND candidate_model = 'claude-haiku-5-5') != 0.5,
    'win-or-tie rate');
SELECT throwIf((SELECT sumMerge(judge_cost_usd) FROM tokengate.quality_hourly) != toDecimal128(0.002, 9), 'judge cost');

-- 5. cost_estimate (0005): parsed when present, false when an older event omits it, and the
--    Kafka consumer table recreated by the migration carries the column.
SELECT throwIf(countIf(cost_estimate) != 0, 'events without the field default to list prices')
FROM tokengate.llm_events FINAL;
INSERT INTO tokengate.llm_events SETTINGS input_format_skip_unknown_fields = 1 FORMAT JSONEachRow
{"schema_version":1,"event_time":"2026-11-06 09:00:00.000","request_id":"4b6f3c1e-8d2a-4f7b-9c1d-2e3f4a5b6c7d","tenant":"acme","feature":"local-test","upstream":"ollama","served_model":"qwen2.5:0.5b","route_reason":"rules","response_cache":"miss","status":"ok","cost_usd":0,"baseline_cost_usd":0.5,"cost_estimate":true}

SELECT throwIf((SELECT any(cost_estimate) FROM tokengate.llm_events WHERE feature = 'local-test') != true,
    'cost_estimate parsed');
SELECT throwIf((SELECT count() FROM system.columns WHERE database = 'tokengate'
    AND table = 'llm_events_queue' AND name = 'cost_estimate') != 1, 'queue table has cost_estimate');
SELECT throwIf((SELECT countIf(cost_estimate) FROM tokengate.events_in_currency(currency = 'USD', pinned_date = '1970-01-01')
    WHERE feature = 'local-test') != 1, 'events_in_currency exposes cost_estimate');

SELECT 'schema tests passed';
