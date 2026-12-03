-- Hourly rollups for long time ranges (kept 2 years; raw events 90 days).
-- They are fed on insert, before ReplacingMergeTree deduplication, so a redelivered
-- Kafka message is counted twice here; exact figures come from llm_events FINAL.

CREATE TABLE IF NOT EXISTS tokengate.cost_by_feature_hourly
(
    hour               DateTime('UTC'),
    tenant             LowCardinality(String),
    feature            LowCardinality(String),
    served_model       LowCardinality(String),
    baseline_model     LowCardinality(String),
    route_reason       LowCardinality(String),
    response_cache     LowCardinality(String),
    status             LowCardinality(String),
    requests           SimpleAggregateFunction(sum, UInt64),
    input_tokens       SimpleAggregateFunction(sum, UInt64),
    output_tokens      SimpleAggregateFunction(sum, UInt64),
    cache_read_tokens  SimpleAggregateFunction(sum, UInt64),
    cache_write_tokens SimpleAggregateFunction(sum, UInt64),
    cost_usd           SimpleAggregateFunction(sum, Decimal(38, 9)),
    baseline_cost_usd  SimpleAggregateFunction(sum, Decimal(38, 9))
)
ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(hour)
ORDER BY (tenant, feature, hour, served_model, baseline_model, route_reason, response_cache, status)
TTL hour + INTERVAL 2 YEAR;

CREATE MATERIALIZED VIEW IF NOT EXISTS tokengate.cost_by_feature_hourly_mv TO tokengate.cost_by_feature_hourly
AS SELECT
    toStartOfHour(event_time) AS hour,
    tenant, feature, served_model, baseline_model, route_reason, response_cache, status,
    count() AS requests,
    sum(toUInt64(input_tokens)) AS input_tokens,
    sum(toUInt64(output_tokens)) AS output_tokens,
    sum(toUInt64(cache_read_tokens)) AS cache_read_tokens,
    sum(toUInt64(cache_write_tokens)) AS cache_write_tokens,
    sum(toDecimal128(cost_usd, 9)) AS cost_usd,
    sum(toDecimal128(baseline_cost_usd, 9)) AS baseline_cost_usd
FROM tokengate.llm_events
GROUP BY hour, tenant, feature, served_model, baseline_model, route_reason, response_cache, status;

CREATE TABLE IF NOT EXISTS tokengate.latency_by_route_hourly
(
    hour           DateTime('UTC'),
    feature        LowCardinality(String),
    served_model   LowCardinality(String),
    route_reason   LowCardinality(String),
    response_cache LowCardinality(String),
    requests       SimpleAggregateFunction(sum, UInt64),
    total_ms       AggregateFunction(quantiles(0.5, 0.9, 0.99), Float32),
    ttft_ms        AggregateFunction(quantiles(0.5, 0.9, 0.99), Float32),
    overhead_ms    AggregateFunction(quantiles(0.5, 0.9, 0.99), Float32)
)
ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(hour)
ORDER BY (feature, hour, served_model, route_reason, response_cache)
TTL hour + INTERVAL 2 YEAR;

CREATE MATERIALIZED VIEW IF NOT EXISTS tokengate.latency_by_route_hourly_mv TO tokengate.latency_by_route_hourly
AS SELECT
    toStartOfHour(event_time) AS hour,
    feature, served_model, route_reason, response_cache,
    count() AS requests,
    quantilesState(0.5, 0.9, 0.99)(total_ms) AS total_ms,
    quantilesState(0.5, 0.9, 0.99)(ttft_ms) AS ttft_ms,
    quantilesState(0.5, 0.9, 0.99)(gateway_overhead_ms) AS overhead_ms
FROM tokengate.llm_events
WHERE status != 'client_error'
GROUP BY hour, feature, served_model, route_reason, response_cache;
