-- FX rates (ADR 0008): append-only history of currency units per USD.
-- A published (date, currency, revision) row is never changed; corrections add a row
-- with a higher revision. The loader (ai/fx) enforces append-only inserts.

CREATE TABLE IF NOT EXISTS tokengate.fx_rates
(
    date      Date,
    currency  LowCardinality(String),
    per_usd   Decimal(18, 6),
    revision  UInt16,
    source    LowCardinality(String),
    loaded_at DateTime('UTC') DEFAULT now()
)
ENGINE = MergeTree
ORDER BY (currency, date, revision);

-- One rate per (currency, date): the highest revision that was loaded before the day
-- closed, so a later correction never rewrites a closed day. Days loaded only after
-- they closed (backfills) use their first revision. USD is the identity rate.
CREATE VIEW IF NOT EXISTS tokengate.fx_rates_effective AS
SELECT
    currency,
    date,
    argMax(
        per_usd,
        tuple(
            loaded_at < toDateTime(date + 1, 'UTC'),
            if(loaded_at < toDateTime(date + 1, 'UTC'), toInt32(revision), -toInt32(revision))
        )
    ) AS per_usd
FROM tokengate.fx_rates
GROUP BY currency, date
UNION ALL
SELECT 'USD' AS currency, toDate('1970-01-01') AS date, toDecimal64(1, 6) AS per_usd;

-- Events with cost converted at the rate of each event's own date (the latest rate on or
-- before it), or at one pinned date for whole-range comparisons. Use as
--   SELECT ... FROM tokengate.events_in_currency(currency = 'INR', pinned_date = '1970-01-01')
-- where pinned_date 1970-01-01 means "convert each day at its own rate".
CREATE VIEW IF NOT EXISTS tokengate.events_in_currency AS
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

-- The same conversion for the hourly cost rollup.
CREATE VIEW IF NOT EXISTS tokengate.cost_hourly_in_currency AS
SELECT
    c.*,
    r.per_usd AS fx_rate,
    c.cost_usd * r.per_usd AS cost,
    c.baseline_cost_usd * r.per_usd AS baseline_cost
FROM
(
    SELECT
        *,
        {currency:String} AS fx_currency,
        if({pinned_date:Date} = toDate('1970-01-01'), toDate(hour), {pinned_date:Date}) AS fx_date
    FROM tokengate.cost_by_feature_hourly
) AS c
ASOF INNER JOIN tokengate.fx_rates_effective AS r
    ON c.fx_currency = r.currency AND c.fx_date >= r.date;
