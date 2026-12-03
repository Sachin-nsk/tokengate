-- cost_estimate: true when cost_usd includes a price marked as an estimate in the price
-- table (local models via Ollama, ADR 0007) rather than a provider list price. Rows written
-- before this migration are list-priced (no local model was routed) and read as false, the
-- type default. No explicit DEFAULT: the Kafka consumer table copies the column, and the
-- Kafka engine rejects DEFAULT expressions.

ALTER TABLE tokengate.llm_events ADD COLUMN IF NOT EXISTS cost_estimate Bool AFTER price_version;

-- The Kafka consumer table copies the event columns at creation and the view selects *,
-- so both are recreated to carry the new column. The consumer group's offsets are kept by
-- Kafka: the new consumer resumes where the old one stopped, and nothing is lost.
DROP VIEW IF EXISTS tokengate.llm_events_mv;
DROP TABLE IF EXISTS tokengate.llm_events_queue;

CREATE TABLE tokengate.llm_events_queue AS tokengate.llm_events
ENGINE = Kafka(llm_events_kafka)
SETTINGS kafka_skip_broken_messages = 1000, input_format_skip_unknown_fields = 1;

CREATE MATERIALIZED VIEW tokengate.llm_events_mv TO tokengate.llm_events
AS SELECT * FROM tokengate.llm_events_queue;

-- events_in_currency (0003) selects e.*, and a view's columns are fixed when it is created.
-- Same definition as 0003, recreated so dashboards can read cost_estimate in any currency.
CREATE OR REPLACE VIEW tokengate.events_in_currency AS
SELECT
    e.*,
    r.per_usd AS fx_rate,
    toDecimal128(e.cost_usd, 9) * r.per_usd AS cost,
    toDecimal128(e.baseline_cost_usd, 9) * r.per_usd AS baseline_cost
FROM
(
    SELECT
        *,
        {currency:String} AS fx_currency,
        if({pinned_date:Date} = toDate('1970-01-01'), toDate(event_time), {pinned_date:Date}) AS fx_date
    FROM tokengate.llm_events FINAL -- exact: redelivered events counted once
) AS e
ASOF INNER JOIN tokengate.fx_rates_effective AS r
    ON e.fx_currency = r.currency AND e.fx_date >= r.date;
