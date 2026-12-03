import math

from overhead import parse, quantile

SAMPLE = """
# TYPE tokengate_gateway_overhead_seconds histogram
tokengate_gateway_overhead_seconds_bucket{le="0.0001"} 0
tokengate_gateway_overhead_seconds_bucket{le="0.00025"} 50
tokengate_gateway_overhead_seconds_bucket{le="0.0005"} 90
tokengate_gateway_overhead_seconds_bucket{le="0.001"} 99
tokengate_gateway_overhead_seconds_bucket{le="0.002"} 100
tokengate_gateway_overhead_seconds_bucket{le="+Inf"} 100
tokengate_gateway_overhead_seconds_sum 0.03
tokengate_gateway_overhead_seconds_count 100
"""


def test_quantiles() -> None:
    b = parse(SAMPLE)
    assert len(b) == 6 and math.isinf(b[-1][0])
    assert math.isclose(quantile(0.5, b), 0.00025)
    assert math.isclose(quantile(0.99, b), 0.001)
    assert 0.001 < quantile(0.995, b) < 0.002


def test_empty() -> None:
    assert math.isnan(quantile(0.5, [(float("inf"), 0.0)]))


if __name__ == "__main__":
    test_quantiles()
    test_empty()
    print("overhead tests passed")
