"""What a failed call's text loses when its arguments aren't recorded: the shared cases in
packages/contract/error-text.json, which every SDK passes, and what only Python can be given."""

from __future__ import annotations

import datetime
import json
import math
import time
from decimal import Decimal
from typing import Any
from urllib.parse import quote, quote_plus, urlencode

import pytest

from cases_test import REPO, expand, load
from lsquare._values import join
from lsquare.mcp._blanking import sent_values, without_sent

CASES = load(REPO / "packages" / "contract" / "error-text.json")


def blanked(args: Any, message: str) -> str | None:
    return without_sent(message, sent_values(args))


@pytest.mark.parametrize("case", CASES, ids=[case["name"] for case in CASES])
def test_case(case: dict[str, Any]) -> None:
    text = expand(case["text"])
    assert blanked(expand(case["arguments"]), expand(case["message"])) == (None if text is None else join(text))


def test_numbers_go_as_the_event_and_as_python_writes_them() -> None:
    args = {"a": 1e16, "b": 500.0, "c": 12345678901234567890, "d": 1e-7, "e": 10**400}
    message = f"1e+16 10000000000000000, 500.0 500, 12345678901234567890 12345678901234567000, 1e-07 1e-7, {10**400}"
    assert blanked(args, message) == "[INPUT] [INPUT], [INPUT] [INPUT], [INPUT] [INPUT], [INPUT] [INPUT], [INPUT]"
    assert blanked([math.inf], "inf isn't allowed, nor is Infinity") == "[INPUT] isn't allowed, nor is Infinity"


def test_a_number_counts_as_the_event_writes_it() -> None:
    # 100,000 characters with the 1, and not with 1.0, as Python writes it.
    args = {"note": "a" * 99_999, "limit": 1.0}
    assert blanked(args, "limit 1.0") == "limit [INPUT]"
    assert blanked({**args, "limit": 10.0}, "limit 10.0") is None


def test_true_false_and_none_stay_as_python_writes_them() -> None:
    assert blanked([True, False, None], "True, False, None or 1") == "True, False, None or 1"


def test_values_go_as_pythons_own_libraries_write_them() -> None:
    value = "Zoë & O'Hara (\U0001f600)\n!"
    for written in (json.dumps(value), json.dumps(value, ensure_ascii=False), quote(value), quote_plus(value), urlencode({"q": value})):
        assert blanked({"q": value}, f"refused {written}") in ("refused [INPUT]", 'refused "[INPUT]"', "refused q=[INPUT]")


def test_a_stretch_of_a_written_form_can_start_inside_an_escape() -> None:
    # The end of `%21`, as a URL can write the `!`.
    assert blanked({"q": "!abcdefghijk"}, "no 1abcdefghijk") == "no [INPUT]"


def test_a_pair_held_as_two_code_points_is_the_character_it_makes() -> None:
    assert blanked({"q": "ab\ud83d\ude00"}, "no ab\U0001f600") == "no [INPUT]"
    assert blanked({"q": "ab\U0001f600"}, "no ab\ud83d\ude00") == "no [INPUT]"
    # Of 8,000 characters, though 16,000 code points: read whole.
    assert blanked({"q": "Acme"}, "\ud83d\ude00" * 7_996 + "Acme") == "\U0001f600" * 7_996 + "[INPUT]"


class Raising(dict[str, Any]):
    def values(self) -> Any:
        raise RuntimeError("no")


@pytest.mark.parametrize("value", [Raising(q="Acme"), Decimal("12.5"), b"Acme", datetime.date(2026, 1, 2), {"Acme"}, object()], ids=lambda value: type(value).__name__)
def test_records_no_text_for_arguments_json_doesnt_give(value: Any) -> None:
    assert blanked({"q": value}, "No Acme") is None


def test_records_no_text_when_it_cant_be_read() -> None:
    assert without_sent(object(), frozenset(["Acme"])) is None  # type: ignore[arg-type]


def test_stops_at_a_list_that_holds_itself_and_reads_one_nested_deeply() -> None:
    itself: list[Any] = []
    itself.append(itself)
    assert blanked(itself, "x") is None
    deep: Any = "Acme"
    for _ in range(4_999):
        deep = [deep]
    assert blanked(deep, "No Acme") == "No [INPUT]"
    assert blanked([deep], "No Acme") is None


@pytest.mark.parametrize(
    ("args", "message"),
    [
        pytest.param({"q": "a" * 99_000}, "a" * 8_000, id="one letter"),
        pytest.param({"q": f"a{' ' * 99_000}b"}, " " * 8_000, id="spaces"),
        pytest.param({"q": "\U0001f600 &'" * 24_000}, "\U0001f600 &'%f0%9f%98%80%20\\ud83d\\ude00+\\u0026" * 150, id="every form"),
        pytest.param({"q": [f"v{index}" for index in range(4_900)]}, "v1 " * 3_000, id="many short values"),
        pytest.param([[0] * 5_000] * 5_000, "0", id="many lists"),
        pytest.param({"q": "Acme"}, "x" * 20_000_000, id="a huge text"),
    ],
)
def test_takes_a_bounded_time(args: Any, message: str) -> None:
    started = time.perf_counter()
    blanked(args, message)
    assert time.perf_counter() - started < 2
