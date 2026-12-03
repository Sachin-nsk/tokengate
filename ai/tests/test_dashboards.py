import json
from pathlib import Path

from tokengate_ai.dashboards import DASHBOARDS, render

REPO = Path(__file__).resolve().parents[2]


def test_committed_dashboards_are_up_to_date() -> None:
    for name, content in render().items():
        committed = REPO / "deploy" / "grafana" / "dashboards" / name
        assert committed.read_text(encoding="utf-8") == content, f"{name} is stale"


def test_panels_do_not_overlap_and_fit_the_grid() -> None:
    for name, fn in DASHBOARDS.items():
        cells: set[tuple[int, int]] = set()
        for p in fn()["panels"]:
            g = p["gridPos"]
            assert g["x"] + g["w"] <= 24, name
            for x in range(g["x"], g["x"] + g["w"]):
                for y in range(g["y"], g["y"] + g["h"]):
                    assert (x, y) not in cells, f"{name}: panel {p['title']!r} overlaps"
                    cells.add((x, y))


def test_savings_exclude_shadow_traffic() -> None:
    overview = json.dumps(DASHBOARDS["overview.json"]())
    assert "route_reason != 'shadow'" in overview


def test_uids_are_unique_and_stable() -> None:
    uids = [fn()["uid"] for fn in DASHBOARDS.values()]
    assert len(set(uids)) == len(uids)
    assert all(u.startswith("tokengate-") for u in uids)
