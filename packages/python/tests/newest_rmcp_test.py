""".github/scripts/newest_rmcp.py, the weekly job's view of rmcp (mcp-sdk-releases.yml), without the
network or cargo: which release is the newest, whether the Rust package's requirement takes it, and
the pin and the quickstart's commands, read from the real Cargo.toml and README.
"""

from __future__ import annotations

import importlib.util
import json
import re
from pathlib import Path

import pytest

SCRIPT = Path(__file__).resolve().parents[3] / ".github" / "scripts" / "newest_rmcp.py"
_spec = importlib.util.spec_from_file_location("newest_rmcp", SCRIPT)
assert _spec is not None and _spec.loader is not None
weekly = importlib.util.module_from_spec(_spec)
_spec.loader.exec_module(weekly)

MANIFEST = weekly.MANIFEST.read_text(encoding="utf-8")
README = (weekly.CRATE / "README.md").read_text(encoding="utf-8")


def index(*versions: str, yanked: tuple[str, ...] = ()) -> str:
    """A crate's file in crates.io's index."""
    return "".join(json.dumps({"name": "rmcp", "vers": version, "yanked": version in yanked}) + "\n" for version in versions)


@pytest.mark.parametrize(
    ("versions", "yanked", "newest"),
    [
        pytest.param(["3.9.0", "3.17.1", "3.17.0"], (), "3.17.1", id="by number, not by text or place"),
        pytest.param(["3.17.1", "3.18.0"], ("3.18.0",), "3.17.1", id="a yanked one left out"),
        pytest.param(["3.17.1", "4.0.0-beta.1"], (), "4.0.0-beta.1", id="a pre-release counts"),
        pytest.param(["4.0.0-beta.10", "4.0.0-beta.9", "4.0.0-alpha"], (), "4.0.0-beta.10", id="pre-releases in semver's order"),
        pytest.param(["4.0.0-beta.10", "4.0.0"], (), "4.0.0", id="a release above its pre-releases"),
    ],
)
def test_the_newest_release_is_semvers(versions: list[str], yanked: tuple[str, ...], newest: str) -> None:
    assert weekly.newest(index(*versions, yanked=yanked)) == newest


@pytest.mark.parametrize(
    ("version", "accepted"),
    [("3.10.9", False), ("3.11.0", True), ("3.17.0", True), ("3.17.99", True), ("3.18.0", False), ("4.0.0", False), ("3.17.2-beta.1", False)],
)
def test_a_requirement_takes_what_cargo_would(version: str, accepted: bool) -> None:
    assert weekly.accepts(">=3.11, <3.18", version) is accepted


def test_the_pin_sets_the_librarys_rmcp_and_its_tests_and_changes_nothing_else() -> None:
    wanted = weekly.requirement(MANIFEST)
    before, after = MANIFEST.splitlines(), weekly.pinned(MANIFEST, "9.9.9").splitlines()
    assert len(before) == len(after)
    changed = [(old, new) for old, new in zip(before, after) if old != new]
    assert len(changed) == 2
    for old, new in changed:
        assert old.startswith("rmcp = ") and new == old.replace(f'"{wanted}"', '"=9.9.9"')


def test_the_quickstart_adds_the_newest_rmcp_the_package_takes() -> None:
    """The README's version is one the package accepts, and no later minor is: a new project gets the
    newest that works, whose macros rmcp pins to its own version (from 3.15.0)."""
    [lsquare, rmcp] = weekly.quickstart(README)
    assert lsquare == ["cargo", "add", "lsquare"]
    minor = re.fullmatch(r"rmcp@~(\d+)\.(\d+)", rmcp[2])
    assert minor is not None
    major, last = int(minor[1]), int(minor[2])
    wanted = weekly.requirement(MANIFEST)
    assert weekly.accepts(wanted, f"{major}.{last}.0")
    assert not weekly.accepts(wanted, f"{major}.{last + 1}.0")
    assert (major, last) >= (3, 15)
