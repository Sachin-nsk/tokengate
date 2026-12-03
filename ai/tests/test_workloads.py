import itertools
import json
import random
from collections import Counter

import pytest

from tokengate_ai.workloads import BUILDERS, DEFAULT_MODEL, Mix, build_calls


def test_runs_are_reproducible() -> None:
    a = [json.dumps(c.params, sort_keys=True) for c in build_calls(50, seed=1, features=None)]
    b = [json.dumps(c.params, sort_keys=True) for c in build_calls(50, seed=1, features=None)]
    c = [json.dumps(c.params, sort_keys=True) for c in build_calls(50, seed=2, features=None)]
    assert a == b
    assert a != c


def test_mix_follows_weights() -> None:
    calls = build_calls(4000, seed=3, features=None)
    share = Counter(c.feature for c in calls)
    for feature, weight in Mix().weights.items():
        assert abs(share[feature] / len(calls) - weight) < 0.03


def test_feature_filter() -> None:
    calls = build_calls(100, seed=3, features=["rag-qa"])
    assert {c.feature for c in calls} == {"rag-qa"}


@pytest.mark.parametrize("name", sorted(BUILDERS))
def test_calls_are_valid_messages_requests(name: str) -> None:
    call = BUILDERS[name](random.Random(0))
    p = call.params
    assert call.feature == name
    assert p["model"] == DEFAULT_MODEL
    assert p["max_tokens"] > 0
    assert p["messages"][-1]["role"] == "user"
    roles = [m["role"] for m in p["messages"]]
    assert all(r != s for r, s in itertools.pairwise(roles)), "roles must alternate"


def test_ticket_classifier_repeats_heavily() -> None:
    rng = random.Random(5)
    texts = Counter(
        BUILDERS["ticket-classifier"](rng).params["messages"][0]["content"] for _ in range(1000)
    )
    top3 = sum(n for _, n in texts.most_common(3))
    assert top3 > 500, "a few tickets should dominate so the response cache has work to do"


def test_rag_context_is_stable_and_large() -> None:
    a = BUILDERS["rag-qa"](random.Random(1)).params["system"]
    b = BUILDERS["rag-qa"](random.Random(2)).params["system"]
    assert a == b
    assert len(a[1]["text"]) > 4 * 2000  # comfortably above the 512-token cache minimum
