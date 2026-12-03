"""Tokengate AI services: traffic generator, FX loader, dashboards, shadow judge, router."""

import sys
from collections.abc import Callable
from importlib import import_module

__version__ = "0.1.0"

# subcommand -> module whose main(argv) runs it; imported lazily so each command only
# loads its own dependencies.
COMMANDS: dict[str, str] = {
    "traffic": "tokengate_ai.traffic",
    "dashboards": "tokengate_ai.dashboards",
    "dashboards-verify": "tokengate_ai.dashcheck",
    "fx-load": "tokengate_ai.fx",
    "judge": "tokengate_ai.judge",
    "promote": "tokengate_ai.promote",
    "router-train": "tokengate_ai.router_train",
}


def main(argv: list[str] | None = None) -> None:
    args = sys.argv[1:] if argv is None else argv
    if not args or args[0] not in COMMANDS:
        print(f"tokengate-ai {__version__}\nusage: tokengate-ai {{{','.join(COMMANDS)}}} ...")
        raise SystemExit(0 if not args else 2)
    entry: Callable[[list[str]], None] = import_module(COMMANDS[args[0]]).main
    entry(args[1:])
