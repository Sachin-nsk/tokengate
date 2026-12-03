-- Shadow evaluation verdicts (ADR 0006), produced by the Python judge to
-- tokengate.shadow_scores.v1. One row per sampled request; the verdict is from the
-- optimised (candidate) answer's point of view against the baseline answer.
-- No prompt or answer text is stored.

CREATE TABLE IF NOT EXISTS tokengate.shadow_scores
(
    scored_at        DateTime64(3, 'UTC'),
    event_time       DateTime64(3, 'UTC'),
    request_id       UUID,
    tenant           LowCardinality(String),
    feature          LowCardinality(String),
    mode             LowCardinality(String),   -- active | candidate
    candidate_model  LowCardinality(String),
    candidate_effort LowCardinality(String),
    baseline_model   LowCardinality(String),
    verdict          LowCardinality(String),   -- win | tie | loss | error
    score            Float32,                  -- 1 win, 0.5 tie, 0 loss
    method           LowCardinality(String),   -- exact | json | llm
    judge_model      LowCardinality(String),
    replay_cost_usd  Decimal(18, 9),
    judge_cost_usd   Decimal(18, 9),
    error            String
)
ENGINE = ReplacingMergeTree(scored_at)
PARTITION BY toYYYYMM(event_time)
ORDER BY (feature, event_time, request_id)
TTL toDateTime(event_time) + INTERVAL 1 YEAR;

CREATE TABLE IF NOT EXISTS tokengate.shadow_scores_queue AS tokengate.shadow_scores
ENGINE = Kafka(shadow_scores_kafka)
SETTINGS kafka_skip_broken_messages = 1000, input_format_skip_unknown_fields = 1;

CREATE MATERIALIZED VIEW IF NOT EXISTS tokengate.shadow_scores_mv TO tokengate.shadow_scores
AS SELECT * FROM tokengate.shadow_scores_queue;

-- Win-or-tie rate per feature, candidate and hour: the promotion gate reads this.
CREATE TABLE IF NOT EXISTS tokengate.quality_hourly
(
    hour            DateTime('UTC'),
    feature         LowCardinality(String),
    candidate_model LowCardinality(String),
    mode            LowCardinality(String),
    samples         AggregateFunction(count),
    win_or_tie      AggregateFunction(countIf, UInt8),
    losses          AggregateFunction(countIf, UInt8),
    errors          AggregateFunction(countIf, UInt8),
    judge_cost_usd  AggregateFunction(sum, Decimal(18, 9)),
    replay_cost_usd AggregateFunction(sum, Decimal(18, 9))
)
ENGINE = AggregatingMergeTree
PARTITION BY toYYYYMM(hour)
ORDER BY (feature, candidate_model, mode, hour)
TTL hour + INTERVAL 2 YEAR;

CREATE MATERIALIZED VIEW IF NOT EXISTS tokengate.quality_hourly_mv TO tokengate.quality_hourly
AS SELECT
    toStartOfHour(event_time)                         AS hour,
    feature,
    candidate_model,
    mode,
    countState()                                      AS samples,
    countIfState(verdict IN ('win', 'tie'))           AS win_or_tie,
    countIfState(verdict = 'loss')                    AS losses,
    countIfState(verdict = 'error')                   AS errors,
    sumState(judge_cost_usd)                          AS judge_cost_usd,
    sumState(replay_cost_usd)                         AS replay_cost_usd
FROM tokengate.shadow_scores
GROUP BY hour, feature, candidate_model, mode;
