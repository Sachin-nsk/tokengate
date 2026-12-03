"""Run every ClickHouse panel query of the generated dashboards against a live ClickHouse.

Grafana macros and dashboard variables are expanded the way the ClickHouse datasource
does it, so a query that fails here would fail in Grafana. Used by the end-to-end CI job.
"""

from __future__ import annotations

import argparse
import re
from collections.abc import Iterator
from typing import Any

from tokengate_ai.dashboards import DASHBOARDS

VARIABLES = {"currency": "INR", "fx_mode": "daily", "feature": "ticket-classifier"}


def expand(sql: str, hours: int = 24) -> str:
    """Expand the Grafana ClickHouse macros and template variables used by the dashboards."""
    sql = re.sub(
        r"\$__timeFilter\(([^)]+)\)",
        lambda m: f"{m.group(1)} >= now() - INTERVAL {hours} HOUR AND {m.group(1)} <= now()",
        sql,
    )
    sql = re.sub(
        r"\$__timeInterval\(([^)]+)\)",
        lambda m: f"toStartOfInterval({m.group(1)}, INTERVAL 60 second)",
        sql,
    )
    sql = sql.replace("$__toTime", "now()").replace("$__fromTime", f"now() - INTERVAL {hours} HOUR")
    for k, v in VARIABLES.items():
        sql = sql.replace("${" + k + "}", v).replace("$" + k, v)
    if "$" in sql:
        raise ValueError(f"unexpanded macro in: {sql}")
    return sql


def queries() -> Iterator[tuple[str, str, str]]:
    """(dashboard, panel title, raw SQL) for every ClickHouse target."""
    for name, build in DASHBOARDS.items():
        dash: dict[str, Any] = build()
        for panel in dash["panels"]:
            for t in panel.get("targets", []):
                if t.get("datasource", {}).get("uid") == "clickhouse":
                    yield name, panel.get("title", ""), t["rawSql"]


def main(argv: list[str] | None = None) -> None:
    import clickhouse_connect

    p = argparse.ArgumentParser(prog="tokengate-ai dashboards-verify", description=__doc__)
    p.add_argument("--host", default="localhost")
    p.add_argument("--user", default="tokengate")
    p.add_argument("--password", default="tokengate-dev")
    a = p.parse_args(argv)
    ch = clickhouse_connect.get_client(host=a.host, username=a.user, password=a.password)
    failures = 0
    total = 0
    for dash, title, sql in queries():
        total += 1
        try:
            rows = ch.query(expand(sql)).result_rows
            print(f"ok   {dash:22} {title[:50]:50} rows={len(rows)}")
        except Exception as e:
            failures += 1
            print(f"FAIL {dash:22} {title[:50]:50} {str(e).splitlines()[0][:200]}")
    print(f"{total - failures}/{total} panel queries ran")
    if failures:
        raise SystemExit(1)
