import pytest

from tokengate_ai import COMMANDS, __version__, main


def test_version() -> None:
    assert __version__


def test_unknown_command_exits_nonzero() -> None:
    with pytest.raises(SystemExit) as e:
        main(["nope"])
    assert e.value.code == 2


def test_commands_point_at_modules_with_main() -> None:
    import importlib

    for module in COMMANDS.values():
        assert callable(importlib.import_module(module).main)
