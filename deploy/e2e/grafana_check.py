"""Render every provisioned Grafana dashboard in headless Chromium after the e2e run.

    python deploy/e2e/grafana_check.py --out grafana-shots

Fails when a datasource is unhealthy, a provisioned dashboard is missing, or any panel
shows an error. Saves one full-page screenshot per dashboard for a human to look at.
Run it while the e2e stack is still up (it needs data in ClickHouse to be meaningful).
"""

from __future__ import annotations

import argparse
import base64
import json
import sys
import time
import urllib.request
from pathlib import Path

from playwright.sync_api import sync_playwright

BASE = "http://localhost:3000"
AUTH = "Basic " + base64.b64encode(b"admin:tokengate-dev").decode()
PANEL_ERROR = '[data-testid="data-testid Panel status error"]'
DASHBOARDS = Path(__file__).resolve().parents[1] / "grafana" / "dashboards"


def api(path: str) -> object:
    req = urllib.request.Request(BASE + path, headers={"Authorization": AUTH})
    with urllib.request.urlopen(req, timeout=10) as r:
        return json.load(r)


def wait_healthy(secs: int = 120) -> None:
    for _ in range(secs):
        try:
            if api("/api/health").get("database") == "ok":  # type: ignore[union-attr]
                return
        except OSError:
            pass
        time.sleep(1)
    raise SystemExit("Grafana did not become healthy")


def main() -> int:
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("--out", type=Path, default=Path("grafana-shots"))
    a = p.parse_args()
    a.out.mkdir(parents=True, exist_ok=True)
    wait_healthy()

    failures: list[str] = []
    for ds in api("/api/datasources"):  # type: ignore[union-attr]
        try:
            h = api(f"/api/datasources/uid/{ds['uid']}/health")
            status = h.get("status")  # type: ignore[union-attr]
        except OSError as e:
            status = f"error: {e}"
        print(f"datasource {ds['name']:<12} {status}")
        if status != "OK":
            failures.append(f"datasource {ds['name']}: {status}")

    want = {json.loads(f.read_text())["uid"] for f in DASHBOARDS.glob("*.json")}
    found = {d["uid"]: d["title"] for d in api("/api/search?type=dash-db")}  # type: ignore[union-attr]
    for uid in sorted(want - found.keys()):
        failures.append(f"dashboard {uid} was not provisioned")

    with sync_playwright() as pw:
        browser = pw.chromium.launch()
        page = browser.new_page(
            viewport={"width": 1600, "height": 4000},
            extra_http_headers={"Authorization": AUTH},
        )
        for uid in sorted(want & found.keys()):
            page.goto(
                f"{BASE}/d/{uid}?orgId=1&from=now-1h&to=now&kiosk",
                wait_until="networkidle",
            )
            page.wait_for_timeout(5000)  # panels render after their queries return
            errors = page.locator(PANEL_ERROR)
            n = errors.count()
            shot = a.out / f"{uid}.png"
            page.screenshot(path=str(shot), full_page=True)
            print(f"dashboard {found[uid]:<16} panel errors={n}  {shot}")
            for i in range(n):
                errors.nth(i).hover()
                tip = page.locator('[role="tooltip"]').first
                detail = tip.inner_text() if tip.count() else "(no tooltip)"
                failures.append(f"{found[uid]}: {detail.strip()[:300]}")
        browser.close()

    for f in failures:
        print("FAIL", f, file=sys.stderr)
    return 1 if failures else 0


if __name__ == "__main__":
    raise SystemExit(main())
