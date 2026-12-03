"""Learned-router training (ADR 0002).

Joins shadow verdicts (labels) with the request features the gateway logged for the same
request, and fits one logistic regression per candidate model:

    P(candidate's answer wins or ties the baseline | request features)

The weights are exported as JSON and served inside the gateway (no Python on the request
path). The gateway routes to the cheapest candidate whose probability clears the route's
threshold.
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import logging
import os
import tempfile
from collections.abc import Iterable, Sequence
from pathlib import Path
from typing import Any

import numpy as np
from pydantic import BaseModel

log = logging.getLogger("tokengate.router_train")

# Must match gateway/internal/router.FeatureNames and FeatureVersion (a test checks this).
FEATURE_VERSION = 1
FEATURE_NAMES = [
    "log_input_bytes",
    "messages",
    "has_tools",
    "has_code",
    "hard_keywords",
    "question_marks",
    "log_system_bytes",
    "log_max_tokens",
    "has_images",
]


class Row(BaseModel):
    candidate_model: str
    good: bool  # verdict win or tie
    features: list[float]


class Classifier(BaseModel):
    mean: list[float]
    scale: list[float]
    weights: list[float]
    bias: float


class CandidateReport(BaseModel):
    samples: int
    positive_rate: float
    holdout_accuracy: float | None
    holdout_auc: float | None


class RouterModel(BaseModel):
    version: str
    feature_version: int = FEATURE_VERSION
    feature_names: list[str] = FEATURE_NAMES
    candidates: dict[str, Classifier]
    report: dict[str, CandidateReport]


def auc(y: np.ndarray, p: np.ndarray) -> float | None:
    """Area under the ROC curve via the rank statistic; None when one class is missing."""
    pos, neg = p[y == 1], p[y == 0]
    if len(pos) == 0 or len(neg) == 0:
        return None
    wins = (pos[:, None] > neg[None, :]).sum() + 0.5 * (pos[:, None] == neg[None, :]).sum()
    return float(wins / (len(pos) * len(neg)))


def fit_candidate(x: np.ndarray, y: np.ndarray, seed: int) -> tuple[Classifier, CandidateReport]:
    from sklearn.linear_model import LogisticRegression
    from sklearn.preprocessing import StandardScaler

    rng = np.random.default_rng(seed)
    idx = rng.permutation(len(y))
    cut = int(len(y) * 0.8)
    tr, te = idx[:cut], idx[cut:]

    def fit(rows: np.ndarray) -> tuple[Any, Any]:
        scaler = StandardScaler().fit(x[rows])
        clf = LogisticRegression(C=1.0, max_iter=1000).fit(scaler.transform(x[rows]), y[rows])
        return scaler, clf

    acc = roc = None
    if len(te) and len(set(y[tr].tolist())) == 2:
        scaler, clf = fit(tr)
        p = clf.predict_proba(scaler.transform(x[te]))[:, 1]
        acc = float(((p >= 0.5) == (y[te] == 1)).mean())
        roc = auc(y[te], p)
    # The exported model uses every row.
    scaler, clf = fit(np.arange(len(y)))
    scale = np.where(scaler.scale_ == 0, 1.0, scaler.scale_)
    c = Classifier(
        mean=[float(v) for v in scaler.mean_],
        scale=[float(v) for v in scale],
        weights=[float(v) for v in clf.coef_[0]],
        bias=float(clf.intercept_[0]),
    )
    rep = CandidateReport(
        samples=len(y), positive_rate=float(y.mean()), holdout_accuracy=acc, holdout_auc=roc
    )
    return c, rep


def train(
    rows: Iterable[Row], *, min_samples: int = 50, seed: int = 0, version: str | None = None
) -> RouterModel:
    by: dict[str, list[Row]] = {}
    for r in rows:
        if len(r.features) == len(FEATURE_NAMES):
            by.setdefault(r.candidate_model, []).append(r)
    cands: dict[str, Classifier] = {}
    report: dict[str, CandidateReport] = {}
    for model, rs in sorted(by.items()):
        y = np.array([1 if r.good else 0 for r in rs])
        if len(rs) < min_samples or len(set(y.tolist())) < 2:
            log.info("skipping %s: %d samples, classes %s", model, len(rs), sorted(set(y.tolist())))
            continue
        x = np.array([r.features for r in rs], dtype=float)
        cands[model], report[model] = fit_candidate(x, y, seed)
    v = version or dt.datetime.now(dt.UTC).strftime("%Y%m%dT%H%M%SZ")
    return RouterModel(version=v, candidates=cands, report=report)


def write_atomic(path: Path, model: RouterModel) -> None:
    """Write then rename, so the gateway never reads a half-written file."""
    path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp = tempfile.mkstemp(dir=path.parent, prefix=".router-", suffix=".json")
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        f.write(model.model_dump_json(indent=2))
    os.replace(tmp, path)


TRAIN_SQL = """
SELECT s.candidate_model, s.verdict IN ('win', 'tie') AS good, e.router_features
FROM tokengate.shadow_scores AS s FINAL
INNER JOIN (
    SELECT request_id, any(router_features) AS router_features
    FROM tokengate.llm_events
    WHERE event_time >= now() - toIntervalDay({days:UInt32})
    GROUP BY request_id
) AS e ON e.request_id = s.request_id
WHERE s.verdict != 'error' AND s.event_time >= now() - toIntervalDay({days:UInt32})
  AND (empty({features:Array(String)}) OR s.feature IN {features:Array(String)})
"""


def load_rows(ch: Any, days: int, features: Sequence[str]) -> list[Row]:
    res = ch.query(TRAIN_SQL, parameters={"days": days, "features": list(features)})
    return [
        Row(candidate_model=m, good=bool(g), features=[float(v) for v in f])
        for m, g, f in res.result_rows
    ]


def main(argv: list[str] | None = None) -> None:
    import clickhouse_connect

    p = argparse.ArgumentParser(prog="tokengate-ai router-train", description=__doc__)
    p.add_argument("--host", default="clickhouse")
    p.add_argument("--user", default="tokengate")
    p.add_argument("--password", default="tokengate-dev")
    p.add_argument("--days", type=int, default=14)
    p.add_argument("--feature", action="append", default=[], help="limit to features")
    p.add_argument("--min-samples", type=int, default=50)
    p.add_argument("--out", default="/etc/tokengate/router/model.json")
    args = p.parse_args(argv)
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")

    ch = clickhouse_connect.get_client(host=args.host, username=args.user, password=args.password)
    rows = load_rows(ch, args.days, args.feature)
    model = train(rows, min_samples=args.min_samples)
    if not model.candidates:
        raise SystemExit(
            f"no candidate had enough labelled samples ({len(rows)} rows); not writing"
        )
    write_atomic(Path(args.out), model)
    print(json.dumps({"version": model.version, "report": model.model_dump()["report"]}, indent=2))
