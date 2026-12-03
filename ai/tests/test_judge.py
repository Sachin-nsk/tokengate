import asyncio
import datetime as dt
import json
import random
from decimal import Decimal
from typing import Any

import pytest

from tokengate_ai.judge import (
    JUDGE_MARKER,
    FeatureJudge,
    Judge,
    JudgeConfig,
    Reply,
    ShadowSample,
    parse_judgement,
    score_exact,
    score_json,
)


class FakeGateway:
    """Answers replays from a table and judge calls with a fixed judgement."""

    def __init__(self, answers: dict[str, str], judgement: str = '{"better":"tie"}') -> None:
        self.answers = answers
        self.judgement = judgement
        self.calls: list[tuple[dict[str, Any], str, str]] = []

    async def __call__(self, params: dict[str, Any], feature: str, shadow_of: str) -> Reply:
        self.calls.append((params, feature, shadow_of))
        if JUDGE_MARKER in str(params.get("system", "")):
            return Reply(text=self.judgement, cost_usd=Decimal("0.002"))
        return Reply(text=self.answers[params["model"]], cost_usd=Decimal("0.01"))


def sample(**kw: Any) -> ShadowSample:
    base: dict[str, Any] = {
        "schema_version": 1,
        "event_time": "2026-12-03 10:00:00.000",
        "request_id": "0b6f3c1e-8d2a-4f7b-9c1d-2e3f4a5b6c7d",
        "tenant": "acme",
        "feature": "f",
        "mode": "active",
        "served_model": "haiku",
        "served_effort": "low",
        "replay_model": "opus",
        "request": {
            "model": "opus",
            "max_tokens": 10,
            "stream": True,
            "messages": [{"role": "user", "content": "q"}],
        },
        "answer": "billing",
    }
    base.update(kw)
    return ShadowSample.model_validate(base)


def run(judge: Judge, s: ShadowSample):  # type: ignore[no-untyped-def]
    return asyncio.run(judge.score(s))


def cfg(method: str = "llm", **kw: Any) -> JudgeConfig:
    return JudgeConfig(default=FeatureJudge(method=method, **kw))  # type: ignore[arg-type]


def test_exact_and_json_scoring() -> None:
    assert score_exact(" Billing\n", "billing") == "tie"
    assert score_exact("refund", "billing") == "loss"
    assert (
        score_json('{"label":"a","x":1}', '```json\n{"label":"a","x":2}\n```', ["label"]) == "tie"
    )
    assert score_json('{"label":"b"}', '{"label":"a"}', ["label"]) == "loss"
    assert score_json("not json", '{"label":"a"}', ["label"]) == "loss"
    assert score_json('{"label":"a"}', "broken", ["label"]) == "win"
    assert score_json("x", "y", ["label"]) == "tie"


def test_active_replay_is_the_unmodified_request_on_the_baseline() -> None:
    gw = FakeGateway({"opus": "billing"})
    v = run(Judge(cfg("exact"), gw), sample())
    params, feature, shadow_of = gw.calls[0]
    assert params["model"] == "opus" and "stream" not in params and "output_config" not in params
    assert (feature, shadow_of) == ("f", "0b6f3c1e-8d2a-4f7b-9c1d-2e3f4a5b6c7d")
    assert (v.verdict, v.score, v.method) == ("tie", 0.5, "exact")
    assert (v.candidate_model, v.candidate_effort, v.baseline_model) == ("haiku", "low", "opus")
    assert v.replay_cost_usd == Decimal("0.01")


def test_candidate_replay_applies_candidate_effort() -> None:
    gw = FakeGateway({"haiku": "refund"})
    s = sample(
        mode="candidate",
        served_model="opus",
        served_effort="",
        replay_model="haiku",
        replay_effort="low",
    )
    v = run(Judge(cfg("exact"), gw), s)
    assert gw.calls[0][0]["output_config"] == {"effort": "low"}
    # The candidate (replayed) answer differs from the baseline the client received.
    assert (v.verdict, v.candidate_model, v.baseline_model) == ("loss", "haiku", "opus")


def test_identical_answers_skip_the_llm_judge() -> None:
    gw = FakeGateway({"opus": "billing"})
    v = run(Judge(cfg("llm"), gw), sample())
    assert len(gw.calls) == 1 and v.verdict == "tie" and v.judge_model == ""


@pytest.mark.parametrize("seed", range(6))
@pytest.mark.parametrize(
    ("judgement_for_candidate", "want"), [("better", "win"), ("worse", "loss")]
)
def test_llm_verdict_is_position_independent(
    seed: int, judgement_for_candidate: str, want: str
) -> None:
    gw = FakeGateway({"opus": "baseline answer"})
    judge = Judge(cfg("llm"), gw, rng=random.Random(seed))

    async def caller(params: dict[str, Any], feature: str, shadow_of: str) -> Reply:
        if JUDGE_MARKER not in str(params.get("system", "")):
            return await gw(params, feature, shadow_of)
        content = params["messages"][0]["content"]
        cand_is_a = content.index("candidate answer") < content.index("baseline answer")
        a_better = cand_is_a == (judgement_for_candidate == "better")
        return Reply(
            text=json.dumps({"better": "A" if a_better else "B"}), cost_usd=Decimal("0.002")
        )

    judge.call = caller
    v = run(judge, sample(answer="candidate answer"))
    assert (
        v.verdict == want
        and v.judge_cost_usd == Decimal("0.002")
        and v.judge_model == "claude-sonnet-5-5"
    )


def test_unparseable_judgement_is_an_error() -> None:
    gw = FakeGateway({"opus": "other"}, judgement="I think A is nicer")
    v = run(Judge(cfg("llm"), gw), sample())
    assert v.verdict == "error" and v.score == 0 and "unparseable" in v.error


def test_replay_failure_is_an_error() -> None:
    async def failing(params: dict[str, Any], feature: str, shadow_of: str) -> Reply:
        return Reply(text="", error="ConnectError: refused")

    v = run(Judge(cfg("exact"), failing), sample())
    assert v.verdict == "error" and "refused" in v.error


def test_parse_judgement() -> None:
    assert parse_judgement('{"better":"B","reason":"x"}') == "B"
    assert parse_judgement('Sure! {"better": "tie"}') == "tie"
    assert parse_judgement('```json\n{"better":"A"}\n```') == "A"
    assert parse_judgement('{"better":"C"}') is None


def test_daily_budget() -> None:
    day = [dt.datetime(2026, 12, 3, tzinfo=dt.UTC)]
    gw = FakeGateway({"opus": "billing"})
    judge = Judge(JudgeConfig(daily_budget_usd=Decimal("0.015")), gw, clock=lambda: day[0])
    assert judge.budget_left()
    run(judge, sample())
    assert judge.budget_left()
    run(judge, sample())
    assert not judge.budget_left()
    day[0] = dt.datetime(2026, 12, 4, tzinfo=dt.UTC)
    assert judge.budget_left()


def test_verdict_matches_clickhouse_columns() -> None:
    v = run(Judge(cfg("exact"), FakeGateway({"opus": "billing"})), sample())
    row = json.loads(v.model_dump_json())
    assert set(row) == {
        "scored_at", "event_time", "request_id", "tenant", "feature", "mode", "candidate_model",
        "candidate_effort", "baseline_model", "verdict", "score", "method", "judge_model",
        "replay_cost_usd", "judge_cost_usd", "error",
    }  # fmt: skip
    assert len(row["scored_at"]) == len("2026-12-03 10:00:00.000")


def test_repository_judge_config_is_valid() -> None:
    from pathlib import Path

    from tokengate_ai.judge import load_config

    path = Path(__file__).resolve().parents[2] / "deploy" / "judge.yaml"
    c = load_config(path)
    assert c.for_feature("ticket-classifier").method == "exact"
    assert c.daily_budget_usd > 0
