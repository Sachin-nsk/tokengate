from typing import Any

from tokengate_ai.promote import Gate, Quality, Route, decide, once

GATE = Gate(
    min_samples=200, min_win_or_tie=0.95, window_hours=24, auto_promote=True, auto_rollback=True
)


def route(status: str, **gate: Any) -> Route:
    return Route(
        name="cls",
        mode="rules",
        configured_status="candidate",
        effective_status=status,  # type: ignore[arg-type]
        gate=GATE.model_copy(update=gate),
    )


def test_promotes_candidate_that_passes_the_gate() -> None:
    d = decide(route("candidate"), {"candidate": Quality(samples=250, win_or_tie=240)})
    assert d is not None and d.status == "active" and "0.960" in d.reason


def test_needs_enough_samples_and_rate() -> None:
    assert decide(route("candidate"), {"candidate": Quality(samples=150, win_or_tie=150)}) is None
    assert decide(route("candidate"), {"candidate": Quality(samples=300, win_or_tie=280)}) is None
    assert decide(route("candidate"), {}) is None


def test_active_samples_do_not_promote_and_candidate_samples_do_not_roll_back() -> None:
    assert decide(route("candidate"), {"active": Quality(samples=900, win_or_tie=900)}) is None
    assert decide(route("active"), {"candidate": Quality(samples=900, win_or_tie=0)}) is None


def test_rolls_back_active_route_below_gate() -> None:
    d = decide(route("active"), {"active": Quality(samples=400, win_or_tie=360)})
    assert d is not None and d.status == "rolled_back"
    assert (
        decide(route("active", auto_rollback=False), {"active": Quality(samples=400, win_or_tie=0)})
        is None
    )


def test_rolled_back_route_stays_until_an_operator_acts() -> None:
    assert decide(route("rolled_back"), {"candidate": Quality(samples=999, win_or_tie=999)}) is None


def test_auto_promote_off() -> None:
    assert (
        decide(
            route("candidate", auto_promote=False),
            {"candidate": Quality(samples=999, win_or_tie=999)},
        )
        is None
    )


class FakeResp:
    def __init__(self, body: Any = None) -> None:
        self.body = body

    def json(self) -> Any:
        return self.body

    def raise_for_status(self) -> None:
        pass


class FakeAdmin:
    def __init__(self, routes: list[dict[str, Any]]) -> None:
        self.routes = routes
        self.puts: list[tuple[str, Any]] = []

    def get(self, path: str) -> FakeResp:
        assert path == "/admin/v1/routes"
        return FakeResp({"routes": self.routes})

    def put(self, path: str, json: Any) -> FakeResp:
        self.puts.append((path, json))
        return FakeResp()


class FakeResult:
    def __init__(self, rows: list[tuple[Any, ...]]) -> None:
        self.result_rows = rows


class FakeCH:
    def __init__(self, rows: dict[str, list[tuple[Any, ...]]]) -> None:
        self.rows = rows
        self.params: list[dict[str, Any]] = []

    def query(self, sql: str, parameters: dict[str, Any]) -> FakeResult:
        self.params.append(parameters)
        return FakeResult(self.rows.get(parameters["feature"], []))


def test_once_applies_decisions_through_the_admin_api() -> None:
    gate = GATE.model_dump()
    admin = FakeAdmin(
        [
            {
                "name": "cls",
                "mode": "rules",
                "configured_status": "candidate",
                "effective_status": "candidate",
                "gate": gate,
            },
            {
                "name": "chat",
                "mode": "learned",
                "configured_status": "active",
                "effective_status": "active",
                "gate": gate,
            },
        ]
    )
    ch = FakeCH({"cls": [("candidate", 300, 299)], "chat": [("active", 300, 299)]})
    made = once(admin, ch)
    assert [d.feature for d in made] == ["cls"]
    assert admin.puts[0][0] == "/admin/v1/routes/cls" and admin.puts[0][1]["status"] == "active"
    assert ch.params[0] == {"feature": "cls", "hours": 24}
