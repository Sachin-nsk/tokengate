"""Load FX rates from deploy/fx.yaml into ClickHouse (ADR 0008).

Append-only: rows whose (date, currency, revision) already exist are skipped, and a row
that exists with a different rate is an error. A correction must be a new revision.
"""

from __future__ import annotations

import argparse
import datetime as dt
import os
from decimal import Decimal
from pathlib import Path
from typing import Any

import yaml
from pydantic import BaseModel, Field, field_validator


class Rate(BaseModel):
    date: dt.date
    currency: str
    per_usd: Decimal = Field(gt=0)
    revision: int = Field(ge=1)

    @field_validator("currency")
    @classmethod
    def upper(cls, v: str) -> str:
        v = v.upper()
        if v == "USD":
            raise ValueError("USD is implicit and must not be listed")
        return v

    @property
    def key(self) -> tuple[dt.date, str, int]:
        return (self.date, self.currency, self.revision)


class FxFile(BaseModel):
    version: str
    source: str
    rates: list[Rate]


class AppendOnlyViolation(ValueError):
    pass


def read_file(path: Path) -> FxFile:
    return FxFile.model_validate(yaml.safe_load(path.read_text(encoding="utf-8")))


def plan_inserts(
    existing: dict[tuple[dt.date, str, int], Decimal], rates: list[Rate]
) -> list[Rate]:
    """Return the rates to insert, refusing any change to a published row."""
    out: list[Rate] = []
    seen: set[tuple[dt.date, str, int]] = set()
    for r in rates:
        if r.key in seen:
            raise AppendOnlyViolation(f"duplicate {r.key} in file")
        seen.add(r.key)
        if r.key in existing:
            if existing[r.key] != r.per_usd:
                raise AppendOnlyViolation(
                    f"{r.date} {r.currency} revision {r.revision} is published as "
                    f"{existing[r.key]}; add a new revision instead of changing it to {r.per_usd}"
                )
            continue
        out.append(r)
    return out


def main(argv: list[str] | None = None) -> None:
    import clickhouse_connect

    p = argparse.ArgumentParser(prog="tokengate-ai fx-load", description=__doc__)
    p.add_argument("--file", type=Path, default=Path("deploy/fx.yaml"))
    p.add_argument("--host", default=os.environ.get("CLICKHOUSE_HOST", "localhost"))
    p.add_argument("--port", type=int, default=int(os.environ.get("CLICKHOUSE_PORT", "8123")))
    p.add_argument("--user", default=os.environ.get("CLICKHOUSE_USER", "tokengate"))
    p.add_argument("--password", default=os.environ.get("CLICKHOUSE_PASSWORD", "tokengate-dev"))
    a = p.parse_args(argv)

    f = read_file(a.file)
    client = clickhouse_connect.get_client(
        host=a.host, port=a.port, username=a.user, password=a.password, database="tokengate"
    )
    rows = client.query("SELECT date, currency, revision, per_usd FROM fx_rates").result_rows
    existing = {(r[0], str(r[1]), int(r[2])): Decimal(r[3]) for r in rows}
    todo = plan_inserts(existing, f.rates)
    data: list[list[Any]] = [[r.date, r.currency, r.per_usd, r.revision, f.source] for r in todo]
    if data:
        client.insert(
            "fx_rates", data, column_names=["date", "currency", "per_usd", "revision", "source"]
        )
    print(f"fx: {len(todo)} new rates loaded, {len(f.rates) - len(todo)} already present")
