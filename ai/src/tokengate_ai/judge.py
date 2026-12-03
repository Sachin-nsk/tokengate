"""Shadow judge (ADR 0006).

Consumes requests the gateway sampled (tokengate.shadow_samples.v1), replays each one on
the other side of the comparison through the gateway, scores the optimised answer against
the baseline answer and publishes a verdict (tokengate.shadow_scores.v1). Only verdicts
are stored; prompts and answers stay in the short-retention samples topic.

Replays and LLM-judge calls go through the gateway with the judge key and the
X-Tokengate-Shadow-Of header, so their cost lands in llm_events as route_reason=shadow.
"""

from __future__ import annotations

import argparse
import asyncio
import datetime as dt
import json
import logging
import random
import re
import time
from collections.abc import Awaitable, Callable, Sequence
from decimal import Decimal
from pathlib import Path
from typing import Any, Literal, Protocol

import yaml
from pydantic import BaseModel, Field

log = logging.getLogger("tokengate.judge")

SAMPLES_TOPIC = "tokengate.shadow_samples.v1"
SCORES_TOPIC = "tokengate.shadow_scores.v1"
JUDGE_MARKER = "[tokengate-judge-v1]"

Method = Literal["exact", "json", "llm"]
VerdictName = Literal["win", "tie", "loss", "error"]
SCORES: dict[str, float] = {"win": 1.0, "tie": 0.5, "loss": 0.0, "error": 0.0}


class ShadowSample(BaseModel):
    schema_version: int
    event_time: str
    request_id: str
    tenant: str
    feature: str
    mode: Literal["active", "candidate"]
    served_model: str
    replay_model: str
    replay_effort: str = ""
    served_effort: str = ""
    request: dict[str, Any]
    answer: str
    stop_reason: str = ""


class FeatureJudge(BaseModel):
    method: Method = "llm"
    required_keys: list[str] = Field(default_factory=list)
    criteria: str = ""


class JudgeConfig(BaseModel):
    judge_model: str = "claude-sonnet-5-5"
    default: FeatureJudge = Field(default_factory=FeatureJudge)
    features: dict[str, FeatureJudge] = Field(default_factory=dict)
    max_concurrency: int = 4
    max_per_minute: int = 60
    daily_budget_usd: Decimal = Decimal("1")

    def for_feature(self, feature: str) -> FeatureJudge:
        return self.features.get(feature, self.default)


class Verdict(BaseModel):
    scored_at: str
    event_time: str
    request_id: str
    tenant: str
    feature: str
    mode: str
    candidate_model: str
    candidate_effort: str
    baseline_model: str
    verdict: VerdictName
    score: float
    method: Method
    judge_model: str
    replay_cost_usd: Decimal
    judge_cost_usd: Decimal
    error: str = ""


class Reply(BaseModel):
    text: str
    stop_reason: str = ""
    cost_usd: Decimal = Decimal(0)
    error: str = ""


class Caller(Protocol):
    """Sends a Messages API request through the gateway as a shadow call."""

    def __call__(
        self, params: dict[str, Any], feature: str, shadow_of: str
    ) -> Awaitable[Reply]: ...


# ---------------------------------------------------------------- scoring


def normalize(text: str) -> str:
    return " ".join(text.strip().lower().split())


_FENCE = re.compile(r"^```[a-zA-Z0-9_-]*\n(.*)\n```$", re.S)


def parse_json(text: str) -> Any | None:
    text = text.strip()
    if m := _FENCE.match(text):
        text = m.group(1)
    try:
        return json.loads(text)
    except ValueError:
        return None


def score_exact(candidate: str, baseline: str) -> VerdictName:
    return "tie" if normalize(candidate) == normalize(baseline) else "loss"


def score_json(candidate: str, baseline: str, required: Sequence[str]) -> VerdictName:
    c, b = parse_json(candidate), parse_json(baseline)
    c_ok = isinstance(c, dict) and all(k in c for k in required)
    b_ok = isinstance(b, dict) and all(k in b for k in required)
    if not c_ok:
        return "loss" if b_ok else "tie"
    if not b_ok:
        return "win"
    assert isinstance(c, dict) and isinstance(b, dict)
    keys = list(required) or sorted(set(c) | set(b))
    return "tie" if all(c.get(k) == b.get(k) for k in keys) else "loss"


JUDGE_SYSTEM = (
    f"{JUDGE_MARKER} You compare two answers to the same request. Judge only correctness, "
    "completeness and instruction following; ignore length and style unless the request asks "
    "for them. Reply with JSON only: "
    '{"better": "A" | "B" | "tie", "reason": "<one short sentence>"}'
)


def judge_prompt(request: dict[str, Any], a: str, b: str, criteria: str) -> dict[str, Any]:
    shown = {k: request[k] for k in ("system", "messages", "tools") if k in request}
    extra = f"\nFeature-specific criteria: {criteria}" if criteria else ""
    return {
        "max_tokens": 200,
        "system": JUDGE_SYSTEM,
        "messages": [
            {
                "role": "user",
                "content": (
                    "<request>\n" + json.dumps(shown, ensure_ascii=False) + "\n</request>\n"
                    f"<answer_a>\n{a}\n</answer_a>\n<answer_b>\n{b}\n</answer_b>{extra}"
                ),
            }
        ],
    }


def parse_judgement(text: str) -> Literal["A", "B", "tie"] | None:
    obj = parse_json(text)
    if not isinstance(obj, dict):
        m = re.search(r"\{.*\}", text, re.S)
        obj = parse_json(m.group(0)) if m else None
    if isinstance(obj, dict) and obj.get("better") in ("A", "B", "tie"):
        return obj["better"]  # type: ignore[no-any-return]
    return None


# ---------------------------------------------------------------- the judge


class Judge:
    def __init__(
        self,
        cfg: JudgeConfig,
        call: Caller,
        *,
        rng: random.Random | None = None,
        clock: Callable[[], dt.datetime] = lambda: dt.datetime.now(dt.UTC),
    ) -> None:
        self.cfg = cfg
        self.call = call
        self.rng = rng or random.Random()
        self.clock = clock
        self.spent_day: dt.date | None = None
        self.spent = Decimal(0)

    def budget_left(self) -> bool:
        today = self.clock().date()
        if self.spent_day != today:
            self.spent_day, self.spent = today, Decimal(0)
        return self.spent < self.cfg.daily_budget_usd

    def replay_params(self, s: ShadowSample) -> dict[str, Any]:
        params = dict(s.request)
        params["model"] = s.replay_model
        params.pop("stream", None)
        if s.replay_effort:
            cfg = dict(params.get("output_config") or {})
            cfg["effort"] = s.replay_effort
            params["output_config"] = cfg
        return params

    async def score(self, s: ShadowSample) -> Verdict:
        fj = self.cfg.for_feature(s.feature)
        if s.mode == "active":
            candidate_model, effort, baseline_model = (
                s.served_model,
                s.served_effort,
                s.replay_model,
            )
        else:
            candidate_model, effort, baseline_model = (
                s.replay_model,
                s.replay_effort,
                s.served_model,
            )

        def verdict(
            v: VerdictName,
            method: Method,
            judge_model: str = "",
            replay: Decimal = Decimal(0),
            judge: Decimal = Decimal(0),
            error: str = "",
        ) -> Verdict:
            return Verdict(
                scored_at=self.clock().strftime("%Y-%m-%d %H:%M:%S.%f")[:-3],
                event_time=s.event_time,
                request_id=s.request_id,
                tenant=s.tenant,
                feature=s.feature,
                mode=s.mode,
                candidate_model=candidate_model,
                candidate_effort=effort,
                baseline_model=baseline_model,
                verdict=v,
                score=SCORES[v],
                method=method,
                judge_model=judge_model,
                replay_cost_usd=replay,
                judge_cost_usd=judge,
                error=error,
            )

        replay = await self.call(self.replay_params(s), s.feature, s.request_id)
        self.spent += replay.cost_usd
        if replay.error:
            return verdict("error", fj.method, replay=replay.cost_usd, error=replay.error)
        candidate, baseline = (
            (s.answer, replay.text) if s.mode == "active" else (replay.text, s.answer)
        )

        if fj.method == "exact":
            return verdict(score_exact(candidate, baseline), "exact", replay=replay.cost_usd)
        if fj.method == "json":
            return verdict(
                score_json(candidate, baseline, fj.required_keys), "json", replay=replay.cost_usd
            )
        if normalize(candidate) == normalize(baseline):
            return verdict("tie", "llm", replay=replay.cost_usd)  # no judge call needed

        # Randomise positions so a position bias in the judge cannot favour either side.
        swap = self.rng.random() < 0.5
        a, b = (baseline, candidate) if swap else (candidate, baseline)
        params = judge_prompt(s.request, a, b, fj.criteria)
        params["model"] = self.cfg.judge_model
        j = await self.call(params, s.feature, s.request_id)
        self.spent += j.cost_usd
        better = parse_judgement(j.text) if not j.error else None
        if better is None:
            return verdict(
                "error",
                "llm",
                self.cfg.judge_model,
                replay.cost_usd,
                j.cost_usd,
                j.error or "unparseable judgement",
            )
        result: VerdictName = "tie"
        if better != "tie":
            candidate_won = (better == "A") != swap
            result = "win" if candidate_won else "loss"
        return verdict(result, "llm", self.cfg.judge_model, replay.cost_usd, j.cost_usd)


# ---------------------------------------------------------------- wiring


class RateLimiter:
    def __init__(self, per_minute: int) -> None:
        self.interval = 60.0 / max(per_minute, 1)
        self.next = 0.0
        self.lock = asyncio.Lock()

    async def wait(self) -> None:
        async with self.lock:
            now = time.monotonic()
            if self.next > now:
                await asyncio.sleep(self.next - now)
            self.next = max(now, self.next) + self.interval


def gateway_caller(base_url: str, key: str, timeout: float = 120.0) -> Caller:
    import httpx2
    from anthropic import AsyncAnthropic

    client = AsyncAnthropic(
        base_url=base_url, api_key="unused-behind-gateway", max_retries=0, timeout=timeout
    )

    async def call(params: dict[str, Any], feature: str, shadow_of: str) -> Reply:
        headers = {
            "X-Tokengate-Key": key,
            "X-Tokengate-Feature": feature,
            "X-Tokengate-Shadow-Of": shadow_of,
        }
        try:
            resp = await client.post(
                "/v1/messages", cast_to=httpx2.Response, body=params, options={"headers": headers}
            )
        except Exception as e:
            return Reply(text="", error=f"{type(e).__name__}: {e}"[:300])
        cost = Decimal(resp.headers.get("X-Tokengate-Cost-Usd", "0") or "0")
        body = resp.json()
        text = "".join(
            c.get("text", "") for c in body.get("content", []) if c.get("type") == "text"
        )
        return Reply(text=text, stop_reason=body.get("stop_reason") or "", cost_usd=cost)

    return call


def load_config(path: Path) -> JudgeConfig:
    return JudgeConfig.model_validate(yaml.safe_load(path.read_text(encoding="utf-8")) or {})


async def run(args: argparse.Namespace) -> None:
    from aiokafka import AIOKafkaConsumer, AIOKafkaProducer

    cfg = load_config(Path(args.config))
    judge = Judge(cfg, gateway_caller(args.gateway, args.key))
    limiter = RateLimiter(cfg.max_per_minute)
    sem = asyncio.Semaphore(cfg.max_concurrency)
    consumer = AIOKafkaConsumer(
        SAMPLES_TOPIC,
        bootstrap_servers=args.brokers,
        group_id="tokengate-judge",
        enable_auto_commit=True,
        auto_offset_reset="earliest",
    )
    producer = AIOKafkaProducer(bootstrap_servers=args.brokers, linger_ms=50)
    await consumer.start()
    await producer.start()
    log.info("judge started", extra={"model": cfg.judge_model})

    async def handle(raw: bytes) -> None:
        async with sem:
            try:
                s = ShadowSample.model_validate_json(raw)
            except ValueError as e:
                log.warning("bad sample: %s", e)
                return
            if not judge.budget_left():
                log.warning("daily judge budget used up; skipping %s", s.request_id)
                return
            await limiter.wait()
            v = await judge.score(s)
            await producer.send(
                SCORES_TOPIC, v.model_dump_json().encode(), key=s.request_id.encode()
            )
            log.info("scored %s %s %s", s.feature, s.request_id, v.verdict)

    tasks: set[asyncio.Task[None]] = set()
    try:
        async for msg in consumer:
            if msg.value is None:
                continue
            t = asyncio.create_task(handle(msg.value))
            tasks.add(t)
            t.add_done_callback(tasks.discard)
    finally:
        await asyncio.gather(*tasks, return_exceptions=True)
        await consumer.stop()
        await producer.stop()


def main(argv: list[str] | None = None) -> None:
    p = argparse.ArgumentParser(prog="tokengate-ai judge", description=__doc__)
    p.add_argument("--config", default="/etc/tokengate/judge.yaml")
    p.add_argument("--brokers", default="kafka:9092")
    p.add_argument("--gateway", default="http://gateway:8080")
    p.add_argument("--key", default="tg-dev-judge")
    args = p.parse_args(argv)
    logging.basicConfig(level=logging.INFO, format="%(asctime)s %(levelname)s %(message)s")
    asyncio.run(run(args))
