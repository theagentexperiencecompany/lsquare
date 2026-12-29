"""The weekly job's view of rmcp, the Rust MCP SDK: the newest release on crates.io, pre-releases
included, set as packages/rust's own in the job's disposable checkout; and a new project made as the
Rust README's quickstart says, which has no Cargo.lock, so cargo picks every version as it does for
someone who starts today. No dependencies.

    pick               writes version=<newest> and accepted=<true or false> to $GITHUB_OUTPUT, and a
                       line to $GITHUB_STEP_SUMMARY: whether packages/rust's requirement takes it
    apply <version>    has packages/rust, and its tests, take exactly that version
    project <folder>   makes the new project in <folder>, on packages/rust as it is here, with the
                       quickstart's server: `cargo build` there builds it
"""

from __future__ import annotations

import json
import os
import re
import shlex
import subprocess
import sys
import urllib.request
from pathlib import Path
from typing import NoReturn

ROOT = Path(__file__).resolve().parent.parent.parent
CRATE = ROOT / "packages" / "rust"
MANIFEST = CRATE / "Cargo.toml"
#: The crate's requirement of rmcp, which is written twice: the library's and its tests'.
REQUIREMENT = re.compile(r'^(rmcp = \{ version = ")([^"]+)(")', re.MULTILINE)
VERSION = re.compile(r"(\d+)\.(\d+)\.(\d+)(?:-([0-9A-Za-z.-]+))?(?:\+[0-9A-Za-z.-]+)?")


def fail(message: str) -> NoReturn:
    print(f"FAIL {message}")
    raise SystemExit(1)


def parse(version: str) -> tuple[tuple[int, int, int], str]:
    """A semver version's numbers, and its pre-release: "" when it has none."""
    match = VERSION.fullmatch(version)
    if match is None:
        raise ValueError(f"{version!r} isn't a semver version")
    return (int(match[1]), int(match[2]), int(match[3])), match[4] or ""


def precedence(version: str) -> tuple[tuple[int, int, int], bool, list[tuple[bool, int, str]]]:
    """Semver's order: by number, then a release above its pre-releases, whose identifiers go one by
    one, numbers below words."""
    numbers, pre = parse(version)
    identifiers = [(False, int(part), "") if part.isdigit() else (True, 0, part) for part in pre.split(".") if pre]
    return numbers, not pre, identifiers


def newest(index: str) -> str:
    """The newest version in a crate's file of crates.io's index, one JSON object a line; a yanked
    one doesn't count."""
    versions = [entry["vers"] for entry in map(json.loads, index.splitlines()) if not entry["yanked"]]
    if not versions:
        fail("crates.io has no rmcp release")
    return str(max(versions, key=precedence))


def requirement(manifest: str) -> str:
    found = {match[2] for match in REQUIREMENT.finditer(manifest)}
    if len(found) != 1:
        fail(f"packages/rust and its tests take rmcp differently: {sorted(found)}")
    return str(found.pop())


def accepts(wanted: str, version: str) -> bool:
    """Whether a requirement written `>=a.b, <c.d` takes `version`. As cargo has it, one that names no
    pre-release takes none."""
    bounds = re.fullmatch(r">=\s*(\d+)\.(\d+)(?:\.(\d+))?\s*,\s*<\s*(\d+)\.(\d+)(?:\.(\d+))?", wanted)
    if bounds is None:
        fail(f"packages/rust's requirement of rmcp isn't written `>=a.b, <c.d`: {wanted!r}")
    low, high = [tuple(int(part or 0) for part in bounds.groups()[at : at + 3]) for at in (0, 3)]
    numbers, pre = parse(version)
    return not pre and low <= numbers < high


def pinned(manifest: str, version: str) -> str:
    """`manifest` with rmcp at exactly `version`, for the library and for its tests."""
    text, count = REQUIREMENT.subn(rf"\g<1>={version}\g<3>", manifest)
    if count != 2:
        fail(f"packages/rust/Cargo.toml has {count} requirements of rmcp, not the library's and its tests'")
    return text


def quickstart(readme: str) -> list[list[str]]:
    """The `cargo add` commands of the README's quickstart, `lsquare`'s first."""
    commands = [shlex.split(line) for line in readme.splitlines() if line.strip().startswith("cargo add ")]
    if len(commands) != 2 or commands[0] != ["cargo", "add", "lsquare"] or not commands[1][2].startswith("rmcp@"):
        fail(f"the README's quickstart doesn't add lsquare, then rmcp: {commands}")
    return commands


def output(key: str, value: str) -> None:
    path = os.environ.get("GITHUB_OUTPUT")
    if path:
        with open(path, "a", encoding="utf-8") as file:
            file.write(f"{key}={value}\n")


def pick() -> None:
    request = urllib.request.Request("https://index.crates.io/rm/cp/rmcp", headers={"User-Agent": "lsquare-weekly-check"})
    with urllib.request.urlopen(request, timeout=30) as response:
        version = newest(response.read().decode("utf-8"))
    wanted = requirement(MANIFEST.read_text(encoding="utf-8"))
    accepted = accepts(wanted, version)
    output("version", version)
    output("accepted", str(accepted).lower())
    line = f"rmcp {version}, which packages/rust {'accepts' if accepted else 'does not accept'} ({wanted})"
    print(line)
    summary = os.environ.get("GITHUB_STEP_SUMMARY")
    if summary:
        with open(summary, "a", encoding="utf-8") as file:
            file.write(f"{line}\n")


def project(folder: Path) -> None:
    [lsquare, rmcp] = quickstart((CRATE / "README.md").read_text(encoding="utf-8"))
    subprocess.run(["cargo", "new", "--quiet", "--name", "weather", str(folder)], check=True)
    # The crate of this checkout, in place of the one on crates.io; rmcp as the README has it; and
    # what the quickstart's server uses besides the two.
    for command in (
        [*lsquare, "--path", str(CRATE)],
        rmcp,
        ["cargo", "add", "axum"],
        ["cargo", "add", "schemars"],
        ["cargo", "add", "serde", "--features", "derive"],
        ["cargo", "add", "tokio", "--features", "full"],
    ):
        print(shlex.join(command))
        subprocess.run([*command, "--quiet"], cwd=folder, check=True)
    server = (CRATE / "examples" / "weather.rs").read_text(encoding="utf-8")
    (folder / "src" / "main.rs").write_text(server, encoding="utf-8")


def main(arguments: list[str]) -> None:
    match arguments:
        case ["pick"]:
            pick()
        case ["apply", version]:
            parse(version)
            MANIFEST.write_text(pinned(MANIFEST.read_text(encoding="utf-8"), version), encoding="utf-8")
        case ["project", folder]:
            project(Path(folder).resolve())
        case _:
            print(__doc__)
            raise SystemExit(2)


if __name__ == "__main__":
    main(sys.argv[1:])
