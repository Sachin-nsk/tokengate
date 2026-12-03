import datetime as dt
from decimal import Decimal
from pathlib import Path

import pytest
from pydantic import ValidationError

from tokengate_ai.fx import AppendOnlyViolation, Rate, plan_inserts, read_file

REPO = Path(__file__).resolve().parents[2]


def rate(date: str, cur: str, per: str, rev: int = 1) -> Rate:
    return Rate(date=dt.date.fromisoformat(date), currency=cur, per_usd=Decimal(per), revision=rev)


def test_only_new_rows_are_inserted() -> None:
    existing = {(dt.date(2026, 11, 2), "INR", 1): Decimal("84.50")}
    todo = plan_inserts(
        existing, [rate("2026-11-02", "INR", "84.50"), rate("2026-11-03", "INR", "85")]
    )
    assert [r.date for r in todo] == [dt.date(2026, 11, 3)]


def test_changing_a_published_rate_is_refused() -> None:
    existing = {(dt.date(2026, 11, 2), "INR", 1): Decimal("84.50")}
    with pytest.raises(AppendOnlyViolation, match="new revision"):
        plan_inserts(existing, [rate("2026-11-02", "INR", "90")])


def test_correction_as_new_revision_is_allowed() -> None:
    existing = {(dt.date(2026, 11, 2), "INR", 1): Decimal("84.50")}
    todo = plan_inserts(
        existing, [rate("2026-11-02", "INR", "84.50"), rate("2026-11-02", "INR", "84.60", 2)]
    )
    assert [r.revision for r in todo] == [2]


def test_equal_decimals_with_different_scale_are_the_same_rate() -> None:
    existing = {(dt.date(2026, 11, 2), "INR", 1): Decimal("84.500000")}
    assert plan_inserts(existing, [rate("2026-11-02", "INR", "84.5")]) == []


def test_validation() -> None:
    with pytest.raises(ValidationError):
        rate("2026-11-02", "USD", "1")
    with pytest.raises(ValidationError):
        rate("2026-11-02", "INR", "0")
    assert rate("2026-11-02", "inr", "1").currency == "INR"


def test_repository_file_is_valid() -> None:
    f = read_file(REPO / "deploy" / "fx.yaml")
    assert plan_inserts({}, f.rates) == f.rates
    assert {r.currency for r in f.rates} >= {"INR", "EUR"}
