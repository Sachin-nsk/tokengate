import json
import math
import random
import re
from pathlib import Path

import numpy as np
import pytest

pytest.importorskip("sklearn")

from tokengate_ai.router_train import (
    FEATURE_NAMES,
    FEATURE_VERSION,
    Row,
    auc,
    train,
    write_atomic,
)

GO_ROUTER = Path(__file__).resolve().parents[2] / "gateway" / "internal" / "router" / "router.go"


def test_feature_names_match_the_gateway() -> None:
    src = GO_ROUTER.read_text(encoding="utf-8")
    block = re.search(r"var FeatureNames = \[\]string\{(.*?)\}", src, re.S)
    assert block is not None
    assert re.findall(r'"([a-z_]+)"', block.group(1)) == FEATURE_NAMES
    version = re.search(r"const FeatureVersion = (\d+)", src)
    assert version is not None and int(version.group(1)) == FEATURE_VERSION


def synthetic(n: int, seed: int = 1) -> list[Row]:
    """Haiku fails on code; sonnet fails only on long code requests."""
    rng = random.Random(seed)
    rows = []
    for _ in range(n):
        code = rng.random() < 0.4
        size = rng.uniform(3, 9)
        f = [size, rng.randint(1, 6), 0, float(code), rng.randint(0, 2), 1, 2, 6, 0]
        rows.append(Row(candidate_model="haiku", good=not code and rng.random() > 0.05, features=f))
        hard = code and size > 7
        rows.append(
            Row(candidate_model="sonnet", good=not hard and rng.random() > 0.05, features=f)
        )
    return rows


def sigmoid_prob(c: dict, x: list[float]) -> float:  # type: ignore[type-arg]
    z = c["bias"] + sum(
        w * (xi - m) / s for w, xi, m, s in zip(c["weights"], x, c["mean"], c["scale"], strict=True)
    )
    return 1 / (1 + math.exp(-z))


def test_train_learns_and_exports_the_gateway_format(tmp_path: Path) -> None:
    model = train(synthetic(600), version="t1")
    assert set(model.candidates) == {"haiku", "sonnet"}
    assert (
        model.report["haiku"].holdout_auc is not None and model.report["haiku"].holdout_auc > 0.85
    )
    out = tmp_path / "router" / "model.json"
    write_atomic(out, model)
    data = json.loads(out.read_text())
    assert data["feature_version"] == FEATURE_VERSION and data["feature_names"] == FEATURE_NAMES
    haiku = data["candidates"]["haiku"]
    assert len(haiku["weights"]) == len(FEATURE_NAMES)
    easy = [5.0, 1, 0, 0, 0, 1, 2, 6, 0]
    code = [5.0, 1, 0, 1, 0, 1, 2, 6, 0]
    # Exactly the scoring the Go gateway does (router.Classifier.Prob).
    assert sigmoid_prob(haiku, easy) > 0.8 > 0.2 > sigmoid_prob(haiku, code)
    assert sigmoid_prob(data["candidates"]["sonnet"], code) > sigmoid_prob(haiku, code)


def test_skips_candidates_without_enough_or_one_class_data() -> None:
    rows = [Row(candidate_model="haiku", good=True, features=[0.0] * 9) for _ in range(100)]
    rows += [
        Row(candidate_model="sonnet", good=i % 2 == 0, features=[float(i)] * 9) for i in range(10)
    ]
    rows += [Row(candidate_model="bad", good=True, features=[1.0])]
    assert train(rows).candidates == {}


def test_auc() -> None:
    y = np.array([0, 0, 1, 1])
    assert auc(y, np.array([0.1, 0.2, 0.8, 0.9])) == 1.0
    assert auc(y, np.array([0.9, 0.8, 0.2, 0.1])) == 0.0
    assert auc(np.array([1, 1]), np.array([0.5, 0.6])) is None
