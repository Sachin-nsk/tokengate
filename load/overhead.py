"""Report gateway overhead quantiles from its Prometheus histogram and enforce S1.

    python load/overhead.py http://localhost:8080/metrics --p99-max-ms 2

Overhead is total request time minus time spent waiting on the upstream, observed by the
gateway for every non-rejected request. Quantiles are interpolated within buckets, the
same way Prometheus' histogram_quantile does. Standard library only.
"""

from __future__ import annotations

import argparse
import re
import sys
import urllib.request

METRIC = "tokengate_gateway_overhead_seconds"
BUCKET = re.compile(METRIC + r'_bucket\{le="([^"]+)"\} ([0-9.e+-]+)')


def parse(text: str) -> list[tuple[float, float]]:
    buckets = [(float(le), float(n)) for le, n in BUCKET.findall(text)]
    return sorted(buckets)


def quantile(q: float, buckets: list[tuple[float, float]]) -> float:
    total = buckets[-1][1]
    if total == 0:
        return float("nan")
    rank = q * total
    prev_le, prev_n = 0.0, 0.0
    for le, n in buckets:
        if n >= rank:
            if le == float("inf"):
                return prev_le  # beyond the last finite bucket: report its bound
            return prev_le + (le - prev_le) * (rank - prev_n) / max(n - prev_n, 1e-12)
        prev_le, prev_n = le, n
    return prev_le


def main(argv: list[str] | None = None) -> int:
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument("url")
    p.add_argument("--p99-max-ms", type=float, default=2.0)
    a = p.parse_args(argv)
    with urllib.request.urlopen(a.url, timeout=10) as r:  # noqa: S310 - local metrics URL
        buckets = parse(r.read().decode())
    if not buckets:
        print(f"{METRIC} not found", file=sys.stderr)
        return 1
    count = int(buckets[-1][1])
    q = {name: quantile(v, buckets) * 1000 for name, v in (("p50", 0.5), ("p90", 0.9), ("p99", 0.99))}
    print(f"requests={count} " + " ".join(f"{k}={v:.3f}ms" for k, v in q.items()))
    if q["p99"] > a.p99_max_ms:
        print(f"FAIL: p99 overhead {q['p99']:.3f} ms > {a.p99_max_ms} ms", file=sys.stderr)
        return 1
    print(f"S1 met: p99 overhead {q['p99']:.3f} ms <= {a.p99_max_ms} ms")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
