-- Raw request events (one row per client request), ingested from Kafka (ADR 0004).
-- Delivery is at-least-once: ReplacingMergeTree collapses duplicates of the same
-- (feature, event_time, request_id) on merge; exact queries use FINAL.

CREATE DATABASE IF NOT EXISTS tokengate;

CREATE TABLE IF NOT EXISTS tokengate.llm_events
(
    event_time          DateTime64(3, 'UTC'),
    request_id          UUID,
    schema_version      UInt8,
    tenant              LowCardinality(String),
    feature             LowCardinality(String),
    api_key_id          LowCardinality(String),
    env                 LowCardinality(String),
    upstream            LowCardinality(String),
    requested_model     LowCardinality(String),
    served_model        LowCardinality(String),
    baseline_model      LowCardinality(String),
    effort              LowCardinality(String),
    route_reason        LowCardinality(String),
    response_cache      LowCardinality(String),
    stream              Bool,
    attempts            UInt8,
    input_tokens        UInt32,
    output_tokens       UInt32,
    cache_read_tokens   UInt32,
    cache_write_tokens  UInt32,
    ttft_ms             Float32,
    total_ms            Float32,
    gateway_overhead_ms Float32,
    http_status         UInt16,
    status              LowCardinality(String),
    stop_reason         LowCardinality(String),
    error_type          LowCardinality(String),
    cost_usd            Decimal(18, 9),
    baseline_cost_usd   Decimal(18, 9),
    price_version       LowCardinality(String),
    prompt_prefix_hash  FixedString(32),
    request_hash        FixedString(32),
    shadow_sampled      Bool,
    router_features     Array(Float32)
)
ENGINE = ReplacingMergeTree
PARTITION BY toYYYYMM(event_time)
ORDER BY (feature, event_time, request_id)
TTL toDateTime(event_time) + INTERVAL 90 DAY;

-- Kafka consumer. Broker and topic come from the server's named collection
-- (deploy/clickhouse/config.d/kafka.xml), so this file holds no environment settings.
CREATE TABLE IF NOT EXISTS tokengate.llm_events_queue AS tokengate.llm_events
ENGINE = Kafka(llm_events_kafka)
SETTINGS kafka_skip_broken_messages = 1000, input_format_skip_unknown_fields = 1;

CREATE MATERIALIZED VIEW IF NOT EXISTS tokengate.llm_events_mv TO tokengate.llm_events
AS SELECT * FROM tokengate.llm_events_queue;
