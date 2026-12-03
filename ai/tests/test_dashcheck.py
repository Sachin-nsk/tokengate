import pytest

from tokengate_ai.dashcheck import expand, queries


def test_every_clickhouse_panel_expands() -> None:
    qs = list(queries())
    assert len(qs) > 20
    for _, _, sql in qs:
        assert "$" not in expand(sql)


def test_expand() -> None:
    got = expand(
        "SELECT $__timeInterval(hour) t FROM x WHERE $__timeFilter(hour) AND c = '${currency}'"
    )
    assert "toStartOfInterval(hour, INTERVAL 60 second)" in got
    assert "hour >= now() - INTERVAL 24 HOUR" in got and "'INR'" in got
    with pytest.raises(ValueError):
        expand("SELECT $unknown")
