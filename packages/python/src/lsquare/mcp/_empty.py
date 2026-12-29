"""Whether a call's result holds anything: said as yes or no, on the app's own server, so a call that
found nothing can be told from one that did without its result being sent."""

from __future__ import annotations

import json
from typing import Any

from ._read import wire

#: A longer text holds something: the most that is parsed on a call.
MAX_TEXT = 10_000
#: How many values are looked at, and how deep. Past either there is something.
MAX_VALUES = 1_000
MAX_DEPTH = 32


class _Seen:
    __slots__ = ("left", "list", "zero")

    def __init__(self) -> None:
        #: A list with no items.
        self.list = False
        #: A zero or a false outside a list: beside an empty list, its count; on its own, the answer.
        self.zero = False
        self.left = MAX_VALUES


def empty_result(content: Any, structured: Any) -> bool | None:
    """True when the tool found nothing: every value in its result is null, blank, or a list or
    object of such values, or a zero or false beside a list with no items (`{"orders": [],
    "total": 0}`). `{"balance": 0}` is an answer, and so is any other text ("No orders found" too).
    The structured content decides where it has an empty list; otherwise the text must be empty too.
    None for a result with neither. Never raises."""
    try:
        blocks = content if isinstance(content, (list, tuple)) else None
        if blocks is None and structured is None:
            return None
        seen = _Seen()
        if not _nothing_in(structured, seen, False, 0) or (seen.zero and not seen.list):
            return False
        settled = seen.list
        for block in blocks or ():
            if wire(block, "type") != "text":
                return False
            if not settled and not _nothing_in(wire(block, "text"), seen, False, 0):
                return False
        return seen.list or not seen.zero
    except Exception:
        return None


def _nothing_in(value: Any, seen: _Seen, in_list: bool, depth: int) -> bool:
    """Whether a value, as JSON writes it, holds nothing. What it saw on the way is in `seen`. Only
    Python's own types are read: a value of any other holds something."""
    seen.left -= 1
    if seen.left < 0 or depth > MAX_DEPTH:
        return False
    if value is None:
        return True
    kind = type(value)
    if kind is str:
        return _nothing_in_text(value, seen, in_list, depth)
    if kind is bool or kind is int or kind is float:
        if value != 0:
            return False
        # A list of zeros has items.
        seen.zero = True
        return not in_list
    if kind is list or kind is tuple:
        if len(value) == 0:
            seen.list = True
        return all(_nothing_in(item, seen, True, depth + 1) for item in value)
    if kind is dict:
        return all(_nothing_in(item, seen, in_list, depth + 1) for item in value.values())
    return False


def _nothing_in_text(text: str, seen: _Seen, in_list: bool, depth: int) -> bool:
    """A text holds nothing when it is blank, or the JSON of something that holds nothing."""
    if len(text) > MAX_TEXT:
        return False
    # JSON's own whitespace, the same in every language's SDK.
    text = text.strip(" \t\r\n")
    if text in ("", "null", '""'):
        return True
    if text[0] not in "[{":
        return False
    try:
        parsed = json.loads(text, parse_constant=_refuse)
    except (ValueError, RecursionError):
        return False
    return _nothing_in(parsed, seen, in_list, depth + 1)


def _refuse(constant: str) -> Any:
    """NaN and the infinities, which JSON has no words for."""
    raise ValueError(constant)
