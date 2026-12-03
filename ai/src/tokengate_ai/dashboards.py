"""Grafana dashboards as code (ADR 0005).

Dashboards are generated from this module into deploy/grafana/dashboards/*.json, which
Grafana provisions at startup. CI runs `tokengate-ai dashboards --check` so the committed
JSON never drifts from the source.
"""

from __future__ import annotations

import argparse
import json
from pathlib import Path
from typing import Any

CH = {"type": "grafana-clickhouse-datasource", "uid": "clickhouse"}
PROM = {"type": "prometheus", "uid": "prometheus"}

# Currency conversion goes through the ClickHouse views from migration 0003. "daily"
# converts each day at its own rate; "pinned" uses the rate at the end of the range for
# everything, so FX moves cannot distort a before/after comparison.
PINNED = "if('${fx_mode}' = 'pinned', toDate($__toTime), toDate('1970-01-01'))"
COST_HOURLY = (
    f"tokengate.cost_hourly_in_currency(currency = '${{currency}}', pinned_date = {PINNED})"
)
EVENTS = f"tokengate.events_in_currency(currency = '${{currency}}', pinned_date = {PINNED})"
# Shadow-judge replays are evaluation spend, never part of the savings figure (ADR 0006).
SERVED = "route_reason != 'shadow'"


class Builder:
    """Lays panels out on Grafana's 24-column grid."""

    def __init__(self) -> None:
        self.panels: list[dict[str, Any]] = []
        self.x = 0
        self.y = 0
        self.row_h = 0

    def add(self, panel: dict[str, Any], w: int, h: int) -> None:
        if self.x + w > 24:
            self.x, self.y, self.row_h = 0, self.y + self.row_h, 0
        panel["id"] = len(self.panels) + 1
        panel["gridPos"] = {"x": self.x, "y": self.y, "w": w, "h": h}
        self.panels.append(panel)
        self.x += w
        self.row_h = max(self.row_h, h)

    def row(self, title: str) -> None:
        if self.x:
            self.x, self.y, self.row_h = 0, self.y + self.row_h, 0
        self.add({"type": "row", "title": title, "collapsed": False, "panels": []}, 24, 1)
        self.x, self.y, self.row_h = 0, self.y + 1, 0


def ch_target(sql: str, fmt: str = "table", ref: str = "A") -> dict[str, Any]:
    return {
        "refId": ref,
        "datasource": CH,
        "editorType": "sql",
        "queryType": "timeseries" if fmt == "time_series" else "table",
        "format": 0 if fmt == "time_series" else 1,
        "rawSql": " ".join(sql.split()),
    }


def prom_target(expr: str, legend: str, ref: str = "A") -> dict[str, Any]:
    return {"refId": ref, "datasource": PROM, "expr": expr, "legendFormat": legend}


def stat(
    title: str, target: dict[str, Any], unit: str = "none", decimals: int = 2, description: str = ""
) -> dict[str, Any]:
    return {
        "type": "stat",
        "title": title,
        "description": description,
        "datasource": target["datasource"],
        "targets": [target],
        "fieldConfig": {"defaults": {"unit": unit, "decimals": decimals}, "overrides": []},
        "options": {
            "reduceOptions": {"calcs": ["lastNotNull"], "fields": "", "values": False},
            "colorMode": "none",
            "graphMode": "none",
            "textMode": "value",
        },
    }


def timeseries(
    title: str,
    targets: list[dict[str, Any]],
    unit: str = "none",
    stack: bool = False,
    description: str = "",
    bars: bool = False,
) -> dict[str, Any]:
    # Rollup tables hold one row per hour: draw those as hourly bars, or a short time range
    # shows a single dot. Raw-event and Prometheus series stay lines.
    hourly = bars or any(
        "hour AS time" in t.get("rawSql", "") or "$__timeInterval(hour)" in t.get("rawSql", "")
        for t in targets
    )
    defaults: dict[str, Any] = {
        "unit": unit,
        "custom": {
            "drawStyle": "bars" if hourly else "line",
            "fillOpacity": 70 if hourly else (15 if stack else 0),
            "lineWidth": 1 if hourly else 2,
            "stacking": {"mode": "normal" if stack else "none"},
        },
    }
    # A legend total only means something for counts and costs per bucket; rates,
    # gauges, quantiles and ratios get mean and max instead.
    additive = targets[0]["datasource"] is CH and unit not in ("percentunit", "ms", "s")
    if unit == "percentunit":
        # Ratios live in [0, 1]. A soft max is ignored for an all-zero series, which then
        # gets a 0-10000 % axis, so the bound is hard.
        defaults.update({"min": 0, "max": 1})
    return {
        "type": "timeseries",
        "title": title,
        "description": description,
        "datasource": targets[0]["datasource"],
        "targets": targets,
        "fieldConfig": {"defaults": defaults, "overrides": []},
        "options": {
            "legend": {
                "displayMode": "table",
                "placement": "bottom",
                "calcs": ["sum"] if additive else ["mean", "max"],
            },
            "tooltip": {"mode": "multi"},
        },
    }


def table(title: str, target: dict[str, Any], description: str = "") -> dict[str, Any]:
    return {
        "type": "table",
        "title": title,
        "description": description,
        "datasource": target["datasource"],
        "targets": [target],
        "fieldConfig": {
            "defaults": {},
            "overrides": [
                # Comma-joined model lists would otherwise be cut off.
                {
                    "matcher": {"id": "byName", "options": "served_models"},
                    "properties": [{"id": "custom.width", "value": 380}],
                }
            ],
        },
        "options": {"showHeader": True},
    }


def text(content: str) -> dict[str, Any]:
    return {"type": "text", "title": "", "options": {"mode": "markdown", "content": content}}


def currency_vars() -> list[dict[str, Any]]:
    return [
        {
            "name": "currency",
            "label": "Currency",
            "type": "custom",
            "query": "INR,USD,EUR,GBP",
            "current": {"text": "INR", "value": "INR"},
            "options": [
                {"text": c, "value": c, "selected": c == "INR"}
                for c in ("INR", "USD", "EUR", "GBP")
            ],
        },
        {
            "name": "fx_mode",
            "label": "FX",
            "type": "custom",
            "query": "daily,pinned",
            "current": {"text": "daily", "value": "daily"},
            "options": [
                {"text": m, "value": m, "selected": m == "daily"} for m in ("daily", "pinned")
            ],
            "description": "daily: each day at its own rate. pinned: one rate (end of range) for all days.",
        },
    ]


def dashboard(
    uid: str, title: str, b: Builder, variables: list[dict[str, Any]], time_from: str = "now-6h"
) -> dict[str, Any]:
    return {
        "uid": uid,
        "title": title,
        "tags": ["tokengate"],
        "timezone": "browser",
        "schemaVersion": 41,
        "version": 1,
        "editable": False,
        "refresh": "30s",
        "time": {"from": time_from, "to": "now"},
        "templating": {"list": variables},
        "links": [
            {"type": "dashboards", "tags": ["tokengate"], "asDropdown": True, "title": "Tokengate"}
        ],
        "panels": b.panels,
    }


def overview() -> dict[str, Any]:
    b = Builder()
    where = f"$__timeFilter(hour) AND {SERVED}"
    b.add(
        text(
            "**Savings** = counterfactual baseline - actual cost. The baseline re-prices each request "
            "on its feature's baseline model with no prompt or response caching (ADR 0006). Costs are "
            "stored in USD and converted at the selected currency's rate for each day (ADR 0008). "
            "Shadow-evaluation replays are excluded and shown separately."
        ),
        24,
        3,
    )
    b.add(
        stat(
            "Actual cost (${currency})",
            ch_target(f"SELECT sum(cost) FROM {COST_HOURLY} WHERE {where}"),
        ),
        4,
        4,
    )
    b.add(
        stat(
            "Baseline cost (${currency})",
            ch_target(f"SELECT sum(baseline_cost) FROM {COST_HOURLY} WHERE {where}"),
        ),
        4,
        4,
    )
    b.add(
        stat(
            "Savings (${currency})",
            ch_target(f"SELECT sum(baseline_cost) - sum(cost) FROM {COST_HOURLY} WHERE {where}"),
        ),
        4,
        4,
    )
    b.add(
        stat(
            "Savings %",
            ch_target(
                f"SELECT if(sum(baseline_cost_usd) = 0, 0, 1 - sum(cost_usd) / sum(baseline_cost_usd)) "
                f"FROM tokengate.cost_by_feature_hourly WHERE {where}"
            ),
            unit="percentunit",
            decimals=1,
        ),
        4,
        4,
    )
    b.add(
        stat(
            "Requests",
            ch_target(f"SELECT sum(requests) FROM tokengate.cost_by_feature_hourly WHERE {where}"),
            decimals=0,
        ),
        4,
        4,
    )
    b.add(
        stat(
            "Response cache hit rate",
            ch_target(
                f"SELECT sumIf(requests, response_cache = 'hit') / sum(requests) "
                f"FROM tokengate.cost_by_feature_hourly WHERE {where}"
            ),
            unit="percentunit",
            decimals=1,
        ),
        4,
        4,
    )

    b.add(
        timeseries(
            "Actual vs baseline cost by hour (${currency})",
            [
                ch_target(
                    f"SELECT hour AS time, sum(cost) AS actual, sum(baseline_cost) AS baseline "
                    f"FROM {COST_HOURLY} WHERE {where} GROUP BY time ORDER BY time",
                    "time_series",
                )
            ],
        ),
        16,
        8,
    )
    b.add(
        timeseries(
            "Requests by route",
            [
                ch_target(
                    "SELECT hour AS time, route_reason, sum(requests) AS requests "
                    "FROM tokengate.cost_by_feature_hourly WHERE $__timeFilter(hour) "
                    "GROUP BY time, route_reason ORDER BY time",
                    "time_series",
                )
            ],
            stack=True,
        ),
        8,
        8,
    )

    b.add(
        table(
            "Features (${currency})",
            ch_target(
                f"SELECT feature, sum(requests) AS requests, round(sum(cost), 4) AS actual, "
                f"round(sum(baseline_cost), 4) AS baseline, round(sum(baseline_cost) - sum(cost), 4) AS savings, "
                f"round(if(sum(baseline_cost) = 0, 0, 100 * (1 - sum(cost) / sum(baseline_cost))), 1) AS savings_pct, "
                f"arrayStringConcat(groupUniqArray(served_model), ', ') AS served_models "
                f"FROM {COST_HOURLY} WHERE {where} GROUP BY feature ORDER BY baseline DESC"
            ),
        ),
        24,
        8,
    )

    b.add(
        stat(
            "Shadow evaluation cost (${currency})",
            ch_target(
                f"SELECT sum(cost) FROM {COST_HOURLY} WHERE $__timeFilter(hour) AND route_reason = 'shadow'"
            ),
            description="What the shadow judge spent replaying sampled requests on the baseline model.",
        ),
        8,
        4,
    )
    b.add(
        stat(
            "Local-model share of requests",
            ch_target(
                "SELECT sumIf(requests, served_model NOT LIKE 'claude-%') / sum(requests) "
                f"FROM tokengate.cost_by_feature_hourly WHERE {where}"
            ),
            unit="percentunit",
            decimals=1,
            description="Requests served by Ollama. Their cost comes from an estimated price in "
            "prices.yaml (0 by default), not a provider bill; each event records this as "
            "cost_estimate (ADR 0007).",
        ),
        8,
        4,
    )
    b.add(
        stat(
            "Error rate",
            ch_target(
                "SELECT sumIf(requests, status = 'upstream_error') / sum(requests) "
                f"FROM tokengate.cost_by_feature_hourly WHERE {where}"
            ),
            unit="percentunit",
            decimals=2,
        ),
        8,
        4,
    )
    return dashboard("tokengate-overview", "Tokengate / Overview", b, currency_vars())


def features() -> dict[str, Any]:
    b = Builder()
    where = f"$__timeFilter(hour) AND feature = '${{feature}}' AND {SERVED}"
    b.add(
        timeseries(
            "Cost by served model (${currency})",
            [
                ch_target(
                    f"SELECT hour AS time, served_model, sum(cost) AS cost FROM {COST_HOURLY} "
                    f"WHERE {where} GROUP BY time, served_model ORDER BY time",
                    "time_series",
                )
            ],
            stack=True,
        ),
        12,
        8,
    )
    b.add(
        timeseries(
            "Actual vs baseline (${currency})",
            [
                ch_target(
                    f"SELECT hour AS time, sum(cost) AS actual, sum(baseline_cost) AS baseline FROM {COST_HOURLY} "
                    f"WHERE {where} GROUP BY time ORDER BY time",
                    "time_series",
                )
            ],
        ),
        12,
        8,
    )
    b.add(
        timeseries(
            "Tokens by kind",
            [
                ch_target(
                    "SELECT hour AS time, sum(input_tokens) AS input, sum(cache_read_tokens) AS cache_read, "
                    "sum(cache_write_tokens) AS cache_write, sum(output_tokens) AS output "
                    f"FROM tokengate.cost_by_feature_hourly WHERE {where} GROUP BY time ORDER BY time",
                    "time_series",
                )
            ],
            stack=True,
        ),
        12,
        8,
    )
    b.add(
        timeseries(
            "Response cache",
            [
                ch_target(
                    "SELECT hour AS time, response_cache, sum(requests) AS requests "
                    f"FROM tokengate.cost_by_feature_hourly WHERE {where} GROUP BY time, response_cache ORDER BY time",
                    "time_series",
                )
            ],
            stack=True,
        ),
        12,
        8,
    )
    b.add(
        timeseries(
            "Latency (ms)",
            [
                ch_target(
                    "SELECT hour AS time, quantilesMerge(0.5, 0.9, 0.99)(total_ms)[1] AS p50, "
                    "quantilesMerge(0.5, 0.9, 0.99)(total_ms)[3] AS p99, "
                    "quantilesMerge(0.5, 0.9, 0.99)(ttft_ms)[1] AS ttft_p50 "
                    "FROM tokengate.latency_by_route_hourly WHERE $__timeFilter(hour) AND feature = '${feature}' "
                    "GROUP BY time ORDER BY time",
                    "time_series",
                )
            ],
            unit="ms",
        ),
        12,
        8,
    )
    b.add(
        table(
            "Recent requests",
            ch_target(
                "SELECT event_time, request_id, served_model, effort, route_reason, response_cache, "
                "input_tokens, cache_read_tokens, output_tokens, round(cost, 6) AS cost, "
                "if(cost_estimate, 'estimate', 'list price') AS priced_at, status, stop_reason "
                f"FROM {EVENTS} WHERE $__timeFilter(event_time) AND feature = '${{feature}}' "
                "ORDER BY event_time DESC LIMIT 100"
            ),
            description="Metadata only: prompts and completions are never stored.",
        ),
        12,
        8,
    )
    feature_var = {
        "name": "feature",
        "label": "Feature",
        "type": "query",
        "datasource": CH,
        "query": "SELECT DISTINCT feature FROM tokengate.cost_by_feature_hourly ORDER BY feature",
        "refresh": 2,
        "current": {},
    }
    return dashboard(
        "tokengate-features", "Tokengate / Features", b, [feature_var, *currency_vars()]
    )


def gateway_health() -> dict[str, Any]:
    b = Builder()
    b.add(
        timeseries(
            "Requests per second by status",
            [prom_target("sum by (status) (rate(tokengate_requests_total[1m]))", "{{status}}")],
            unit="reqps",
            stack=True,
        ),
        12,
        8,
    )
    b.add(
        timeseries(
            "Gateway overhead (excludes upstream time)",
            [
                prom_target(
                    "histogram_quantile(0.5, sum by (le) (rate(tokengate_gateway_overhead_seconds_bucket[1m])))",
                    "p50",
                ),
                prom_target(
                    "histogram_quantile(0.99, sum by (le) (rate(tokengate_gateway_overhead_seconds_bucket[1m])))",
                    "p99",
                    "B",
                ),
            ],
            unit="s",
            description="Target: p99 < 2 ms (S1).",
        ),
        12,
        8,
    )
    b.add(
        timeseries(
            "In-flight requests", [prom_target("tokengate_in_flight_requests", "in flight")]
        ),
        8,
        8,
    )
    b.add(
        timeseries(
            "Events sent / dropped",
            [
                prom_target("rate(tokengate_events_sent_total[1m])", "sent"),
                prom_target(
                    "sum by (reason) (rate(tokengate_events_dropped_total[1m]))",
                    "dropped {{reason}}",
                    "B",
                ),
            ],
            unit="ops",
        ),
        8,
        8,
    )
    b.add(
        timeseries(
            "Dependency failures (failed open)",
            [
                prom_target(
                    "sum by (dependency, op) (rate(tokengate_dependency_failures_total[1m]))",
                    "{{dependency}} {{op}}",
                )
            ],
            unit="ops",
        ),
        8,
        8,
    )
    b.add(
        timeseries(
            "TTFT p50 / p95 by feature",
            [
                prom_target(
                    "histogram_quantile(0.5, sum by (le, feature) (rate(tokengate_ttft_seconds_bucket[5m])))",
                    "p50 {{feature}}",
                ),
                prom_target(
                    "histogram_quantile(0.95, sum by (le, feature) (rate(tokengate_ttft_seconds_bucket[5m])))",
                    "p95 {{feature}}",
                    "B",
                ),
            ],
            unit="s",
        ),
        12,
        8,
    )
    b.add(
        timeseries(
            "Prompt cache: injections and prefix changes",
            [
                prom_target(
                    "sum by (feature) (rate(tokengate_prompt_cache_injections_total[5m]))",
                    "injected {{feature}}",
                ),
                prom_target(
                    "sum by (feature) (rate(tokengate_prompt_prefix_changes_total[5m]))",
                    "prefix changed {{feature}}",
                    "B",
                ),
            ],
            unit="ops",
            description="A high prefix-change rate means something in the prompt prefix varies per request (a cache breaker).",
        ),
        12,
        8,
    )
    b.add(
        timeseries(
            "Budget and rate-limit rejections",
            [
                prom_target(
                    "sum by (feature, kind) (rate(tokengate_budget_rejections_total[5m]))",
                    "{{feature}} {{kind}}",
                )
            ],
            unit="ops",
        ),
        12,
        8,
    )
    b.add(
        timeseries(
            "Escalations",
            [
                prom_target(
                    "sum by (feature, from_model, reason) (rate(tokengate_escalations_total[5m]))",
                    "{{feature}} {{from_model}} {{reason}}",
                )
            ],
            unit="ops",
        ),
        12,
        8,
    )
    return dashboard("tokengate-gateway", "Tokengate / Gateway health", b, [], "now-1h")


QUALITY = "tokengate.quality_hourly"
QWHERE = "$__timeFilter(hour)"


def quality() -> dict[str, Any]:
    b = Builder()
    b.add(
        text(
            "**Shadow evaluation** (ADR 0006). A sample of routed requests is replayed on the "
            "other side of the comparison and judged. *active*: the client got the optimised "
            "answer and the judge compares it with the baseline model's. *candidate*: the route "
            "is not serving yet; the client got the baseline answer and the judge checks what "
            "the candidate would have said. A route is promoted at win-or-tie >= its gate "
            "(default 95 %) over its minimum sample, and rolled back automatically below it."
        ),
        24,
        3,
    )
    b.add(
        stat(
            "Win-or-tie (all routes)",
            ch_target(
                f"SELECT countIfMerge(win_or_tie) / countMerge(samples) FROM {QUALITY} WHERE {QWHERE}"
            ),
            unit="percentunit",
            decimals=1,
        ),
        6,
        4,
    )
    b.add(
        stat(
            "Judged samples",
            ch_target(f"SELECT countMerge(samples) FROM {QUALITY} WHERE {QWHERE}"),
            decimals=0,
        ),
        6,
        4,
    )
    b.add(
        stat(
            "Judge errors",
            ch_target(f"SELECT countIfMerge(errors) FROM {QUALITY} WHERE {QWHERE}"),
            decimals=0,
            description="Replays or judgements that failed; they count against the route.",
        ),
        6,
        4,
    )
    b.add(
        stat(
            "Evaluation spend (USD)",
            ch_target(
                "SELECT sum(cost_usd) FROM tokengate.llm_events "
                "WHERE $__timeFilter(event_time) AND route_reason = 'shadow'"
            ),
            decimals=4,
            description="Replays and judge calls, metered by the gateway as route_reason=shadow.",
        ),
        6,
        4,
    )
    b.add(
        table(
            "Routes: quality against the promotion gate",
            ch_target(
                f"""
                SELECT feature, mode, candidate_model,
                       countMerge(samples) AS judged,
                       round(countIfMerge(win_or_tie) / countMerge(samples), 4) AS win_or_tie_rate,
                       countIfMerge(losses) AS lost, countIfMerge(errors) AS failed
                FROM {QUALITY} WHERE {QWHERE}
                GROUP BY feature, mode, candidate_model ORDER BY feature, mode, candidate_model
                """
            ),
        ),
        24,
        8,
    )
    b.add(
        timeseries(
            "Win-or-tie rate by feature",
            [
                ch_target(
                    f"""
                    SELECT $__timeInterval(hour) AS time, feature,
                           countIfMerge(win_or_tie) / countMerge(samples) AS win_or_tie_rate
                    FROM {QUALITY} WHERE {QWHERE}
                    GROUP BY time, feature ORDER BY time
                    """,
                    fmt="time_series",
                )
            ],
            unit="percentunit",
        ),
        12,
        8,
    )
    b.add(
        timeseries(
            "Verdicts per hour",
            [
                ch_target(
                    """
                    SELECT toStartOfHour(event_time) AS time, verdict, count() AS n
                    FROM tokengate.shadow_scores FINAL WHERE $__timeFilter(event_time)
                    GROUP BY time, verdict ORDER BY time
                    """,
                    fmt="time_series",
                )
            ],
            stack=True,
            bars=True,
        ),
        12,
        8,
    )
    b.add(
        timeseries(
            "Shadow samples published",
            [
                prom_target(
                    "sum by (feature) (rate(tokengate_shadow_samples_total[5m]))",
                    "{{feature}} samples/s",
                )
            ],
            unit="ops",
        ),
        24,
        6,
    )
    return dashboard("tokengate-quality", "Tokengate / Quality", b, [], "now-24h")


def routing() -> dict[str, Any]:
    b = Builder()
    where = f"$__timeFilter(event_time) AND {SERVED}"
    b.add(
        timeseries(
            "Requests by route reason",
            [
                ch_target(
                    f"""
                    SELECT $__timeInterval(event_time) AS time, route_reason, count() AS requests
                    FROM tokengate.llm_events WHERE {where}
                    GROUP BY time, route_reason ORDER BY time
                    """,
                    fmt="time_series",
                )
            ],
            stack=True,
        ),
        12,
        8,
    )
    b.add(
        timeseries(
            "Served model mix",
            [
                ch_target(
                    f"""
                    SELECT $__timeInterval(event_time) AS time, served_model, count() AS requests
                    FROM tokengate.llm_events WHERE {where}
                    GROUP BY time, served_model ORDER BY time
                    """,
                    fmt="time_series",
                )
            ],
            stack=True,
        ),
        12,
        8,
    )
    b.add(
        table(
            "Routing by feature",
            ch_target(
                f"""
                SELECT feature, requested_model, served_model, effort, route_reason,
                       count() AS requests,
                       round(avg(attempts), 3) AS avg_attempts,
                       sum(cost_usd) AS cost_usd, sum(baseline_cost_usd) AS baseline_usd
                FROM tokengate.llm_events FINAL WHERE {where}
                GROUP BY feature, requested_model, served_model, effort, route_reason
                ORDER BY feature, requests DESC
                """
            ),
        ),
        24,
        9,
    )
    b.add(
        timeseries(
            "Escalation rate",
            [
                ch_target(
                    f"""
                    SELECT $__timeInterval(event_time) AS time, feature,
                           countIf(route_reason = 'escalated') / count() AS rate
                    FROM tokengate.llm_events WHERE {where}
                    GROUP BY time, feature ORDER BY time
                    """,
                    fmt="time_series",
                )
            ],
            unit="percentunit",
            description="Cheap answers retried on a stronger model (max_tokens, refusal, invalid JSON).",
        ),
        12,
        8,
    )
    b.add(
        timeseries(
            "Prompt-cache read share of input tokens",
            [
                ch_target(
                    f"""
                    SELECT $__timeInterval(event_time) AS time, feature,
                           sum(cache_read_tokens)
                             / nullIf(sum(input_tokens + cache_read_tokens + cache_write_tokens), 0) AS share
                    FROM tokengate.llm_events WHERE {where}
                    GROUP BY time, feature ORDER BY time
                    """,
                    fmt="time_series",
                )
            ],
            unit="percentunit",
        ),
        12,
        8,
    )
    return dashboard("tokengate-routing", "Tokengate / Routing", b, [], "now-6h")


DASHBOARDS = {
    "overview.json": overview,
    "features.json": features,
    "gateway-health.json": gateway_health,
    "quality.json": quality,
    "routing.json": routing,
}


def render() -> dict[str, str]:
    return {
        name: json.dumps(fn(), indent=2, sort_keys=True) + "\n" for name, fn in DASHBOARDS.items()
    }


def main(argv: list[str] | None = None) -> None:
    p = argparse.ArgumentParser(prog="tokengate-ai dashboards", description=__doc__)
    p.add_argument("--out", type=Path, default=Path("deploy/grafana/dashboards"))
    p.add_argument("--check", action="store_true", help="fail if committed JSON is stale")
    a = p.parse_args(argv)
    stale = []
    for name, content in render().items():
        path = a.out / name
        if a.check:
            if not path.exists() or path.read_text(encoding="utf-8") != content:
                stale.append(name)
            continue
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8", newline="\n")
    if stale:
        raise SystemExit(f"stale dashboards (run tokengate-ai dashboards): {', '.join(stale)}")
    print("dashboards up to date" if a.check else f"wrote {len(DASHBOARDS)} dashboards to {a.out}")
