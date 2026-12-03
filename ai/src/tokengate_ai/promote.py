"""Promotion controller (ADR 0006).

Every few minutes it reads shadow-evaluation quality from ClickHouse and the routes from
the gateway admin API, then promotes a candidate route whose win-or-tie rate passes its
gate, or rolls back an active route whose rate fell below it. Each decision needs the
route's minimum sample count inside its window; otherwise nothing changes.
"""

from __future__ import annotations

import argparse
import logging
import time
from typing import Any, Literal

from pydantic import BaseModel

log = logging.getLogger("tokengate.promote")

Status = Literal["active", "candidate", "rolled_back"]


class Gate(BaseModel):
    min_samples: int
    min_win_or_tie: float
    window_hours: int
    auto_promote: bool
    auto_rollback: bool


class Route(BaseModel):
    name: str
    mode: str
    configured_status: Status
    effective_status: Status
    override: Status | None = None
    gate: Gate


class Quality(BaseModel):
    samples: int
    win_or_tie: int

    @property
    def rate(self) -> float:
        return self.win_or_tie / self.samples if self.samples else 0.0


class Decision(BaseModel):
    feature: str
    status: Status
    reason: str


def decide(route: Route, quality: dict[str, Quality]) -> Decision | None:
    """quality is keyed by sample mode: 'candidate' (route not yet serving) or 'active'."""
    g = route.gate

    def why(q: Quality, op: str) -> str:
        return (
            f"win-or-tie {q.rate:.3f} {op} {g.min_win_or_tie} "
            f"over {q.samples} samples in {g.window_hours}h"
        )

    if route.effective_status == "candidate" and g.auto_promote:
        q = quality.get("candidate")
        if q and q.samples >= g.min_samples and q.rate >= g.min_win_or_tie:
            return Decision(feature=route.name, status="active", reason=why(q, ">="))
    if route.effective_status == "active" and g.auto_rollback:
        q = quality.get("active")
        if q and q.samples >= g.min_samples and q.rate < g.min_win_or_tie:
            return Decision(feature=route.name, status="rolled_back", reason=why(q, "<"))
    return None


QUALITY_SQL = """
SELECT mode, countMerge(samples) AS samples, countIfMerge(win_or_tie) AS win_or_tie
FROM tokengate.quality_hourly
WHERE feature = {feature:String} AND hour >= now() - toIntervalHour({hours:UInt32})
GROUP BY mode
"""


def fetch_quality(ch: Any, feature: str, hours: int) -> dict[str, Quality]:
    res = ch.query(QUALITY_SQL, parameters={"feature": feature, "hours": hours})
    return {row[0]: Quality(samples=int(row[1]), win_or_tie=int(row[2])) for row in res.result_rows}


def once(admin: Any, ch: Any) -> list[Decision]:
    routes = [Route.model_validate(r) for r in admin.get("/admin/v1/routes").json()["routes"]]
    made = []
    for r in routes:
        d = decide(r, fetch_quality(ch, r.name, r.gate.window_hours))
        if d is None:
            continue
        resp = admin.put(
            f"/admin/v1/routes/{d.feature}", json={"status": d.status, "reason": d.reason}
        )
        resp.raise_for_status()
        log.info("route %s -> %s: %s", d.feature, d.status, d.reason)
        made.append(d)
    return made


def main(argv: list[str] | None = None) -> None:
    import clickhouse_connect
    import httpx2

    p = argparse.ArgumentParser(prog="tokengate-ai promote", description=__doc__)
    p.add_argument("--admin", default="http://gateway:8081")
    p.add_argument("--admin-token", default="dev-admin-token")
    p.add_argument("--host", default="clickhouse")
    p.add_argument("--user", default="tokengate")
    p.add_argument("--password", default="tokengate-dev")
    p.add_argument("--every", type=float, default=300, help="seconds between checks; 0 runs once")
    args = p.parse_args(argv)
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")

    ch = clickhouse_connect.get_client(host=args.host, username=args.user, password=args.password)
    with httpx2.Client(
        base_url=args.admin, headers={"Authorization": f"Bearer {args.admin_token}"}, timeout=10
    ) as admin:
        while True:
            try:
                once(admin, ch)
            except Exception:
                log.exception("promotion check failed")
            if args.every <= 0:
                return
            time.sleep(args.every)
