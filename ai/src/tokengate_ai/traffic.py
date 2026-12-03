"""Demo traffic generator: drives the gateway with the official Anthropic SDK.

Open-loop scheduling: requests start at the target rate regardless of how long earlier
ones take (bounded by --concurrency), so slow responses cannot hide load.
"""

from __future__ import annotations

import argparse
import asyncio
import statistics
import time
from collections import Counter, defaultdict
from dataclasses import dataclass, field

import anthropic

from tokengate_ai.workloads import BUILDERS, Call, build_calls


@dataclass
class Stats:
    ok: Counter[str] = field(default_factory=Counter)
    errors: Counter[str] = field(default_factory=Counter)
    latency: dict[str, list[float]] = field(default_factory=lambda: defaultdict(list))
    served: Counter[tuple[str, str]] = field(default_factory=Counter)

    def report(self) -> str:
        lines = [f"{'feature':<20}{'ok':>7}{'err':>6}{'p50 ms':>9}{'p95 ms':>9}  served models"]
        for feature in sorted(set(self.ok) | set(self.errors)):
            lat = sorted(self.latency[feature])
            p50 = statistics.median(lat) if lat else 0.0
            p95 = lat[int(0.95 * (len(lat) - 1))] if lat else 0.0
            models = ", ".join(
                f"{m}={n}" for (f, m), n in sorted(self.served.items()) if f == feature
            )
            lines.append(
                f"{feature:<20}{self.ok[feature]:>7}{self.errors[feature]:>6}"
                f"{p50:>9.1f}{p95:>9.1f}  {models}"
            )
        return "\n".join(lines)


async def send(client: anthropic.AsyncAnthropic, call: Call, stats: Stats) -> None:
    start = time.perf_counter()
    headers = {"X-Tokengate-Feature": call.feature}
    try:
        if call.stream:
            async with client.messages.stream(**call.params, extra_headers=headers) as s:
                msg = await s.get_final_message()
        else:
            msg = await client.messages.create(**call.params, extra_headers=headers)
    except anthropic.APIStatusError as e:
        stats.errors[call.feature] += 1
        print(f"{call.feature}: HTTP {e.status_code} {e.message}")
        return
    except anthropic.APIConnectionError as e:
        stats.errors[call.feature] += 1
        print(f"{call.feature}: connection error {e}")
        return
    stats.ok[call.feature] += 1
    stats.latency[call.feature].append((time.perf_counter() - start) * 1000)
    stats.served[(call.feature, msg.model)] += 1


async def run(
    client: anthropic.AsyncAnthropic,
    calls: list[Call],
    rate: float,
    concurrency: int,
) -> Stats:
    stats = Stats()
    sem = asyncio.Semaphore(concurrency)
    tasks: list[asyncio.Task[None]] = []

    async def guarded(call: Call) -> None:
        async with sem:
            await send(client, call, stats)

    t0 = time.perf_counter()
    for i, call in enumerate(calls):
        delay = t0 + i / rate - time.perf_counter()
        if delay > 0:
            await asyncio.sleep(delay)
        tasks.append(asyncio.create_task(guarded(call)))
    await asyncio.gather(*tasks)
    return stats


def main(argv: list[str] | None = None) -> None:
    p = argparse.ArgumentParser(prog="tokengate-ai traffic", description=__doc__)
    p.add_argument("--base-url", default="http://localhost:8080")
    p.add_argument("--key", default="tg-dev-demo", help="Tokengate key (X-Tokengate-Key)")
    p.add_argument(
        "--api-key",
        default="unused-with-fake-upstream",
        help="provider key forwarded upstream when the gateway has none",
    )
    p.add_argument("-n", "--requests", type=int, default=500)
    p.add_argument("--rate", type=float, default=20.0, help="requests per second")
    p.add_argument("--concurrency", type=int, default=64)
    p.add_argument("--seed", type=int, default=42)
    p.add_argument("--feature", action="append", choices=sorted(BUILDERS), help="repeatable")
    p.add_argument(
        "--max-errors", type=int, default=-1, help="exit 1 if more requests fail (-1: never)"
    )
    a = p.parse_args(argv)

    client = anthropic.AsyncAnthropic(
        base_url=a.base_url,
        api_key=a.api_key,
        default_headers={"X-Tokengate-Key": a.key},
        max_retries=0,  # count failures instead of hiding them
        timeout=120,
    )
    calls = build_calls(a.requests, a.seed, a.feature)
    started = time.perf_counter()
    stats = asyncio.run(run(client, calls, a.rate, a.concurrency))
    elapsed = time.perf_counter() - started
    print(stats.report())
    print(f"{len(calls)} requests in {elapsed:.1f}s ({len(calls) / elapsed:.1f} req/s)")
    failed = sum(stats.errors.values())
    if 0 <= a.max_errors < failed:
        raise SystemExit(f"{failed} requests failed (allowed: {a.max_errors})")
