"""Takes what a call was sent out of the text of its failure, for a tool whose arguments aren't
recorded, ported from packages/lsquare/src/mcp/blanking.ts. The rule is the contract's
(packages/contract/REDACTION.md, "A failed call's text"), the same in every SDK:
packages/contract/error-text.json has the cases they all pass.
"""

from __future__ import annotations

import re
import string
from collections.abc import Iterable, Iterator
from json.encoder import encode_basestring_ascii
from typing import Final
from urllib.parse import quote

from .. import _jsjson
from .._values import is_finite, join, joined_prefix, js_number, text

BLANK: Final = "[INPUT]"
#: Characters of the text read.
MAX_MESSAGE: Final = 8_000
#: A stretch of a value this long is taken out wherever it is: text is often quoted in part.
RUN: Final = 12
#: A value shorter than this is taken out only where it stands as a word of its own.
ANYWHERE: Final = 4
#: Values looked at in one call's arguments, lists and objects included.
MAX_VALUES: Final = 5_000
#: Characters in all of them together.
MAX_CHARS: Final = 100_000

_SPACE: Final = " \t\r\n"
#: What a short value needs one of: `=` or `*` says nothing of anyone, and is all over an error's text.
_TELLING: Final = re.compile(r"[A-Za-z0-9\x80-\U0010ffff]")
_LOWER: Final = str.maketrans(string.ascii_uppercase, string.ascii_lowercase)
_WORD: Final = frozenset(string.ascii_lowercase + string.digits + "_")
#: What `encodeURIComponent` leaves as it is, besides what `quote` always does.
_URL_SAFE: Final = "!*'()"
#: What Go's `json.Marshal` escapes that `JSON.stringify` doesn't.
_GO_ESCAPES: Final = str.maketrans({sign: f"\\u{ord(sign):04x}" for sign in "&<>\u2028\u2029"})
_STRETCHES: Final = re.compile(rb"\x01+|\x00+")


def sent_values(args: object) -> frozenset[str] | None:
    """The text and numbers a call was sent, as they are now: the tool may change its arguments
    while it runs. None when they can't all be read, or are too many to look for: the text of the
    call's failure is then left out, since what it quotes can't be told. Never raises."""
    sent: set[str] = set()
    left: list[object] = [args]
    values = 1
    chars = 0
    try:
        while left:
            value = left.pop()
            if value is None or type(value) is bool:
                continue
            if isinstance(value, (dict, list, tuple)):
                # Counted before they're kept, so no more than MAX_VALUES ever wait here.
                values += len(value)
                if values > MAX_VALUES:
                    return None
                left.extend(value.values() if isinstance(value, dict) else value)
                continue
            if isinstance(value, str):
                raw = text(value)
                # At most two of Python's code points to a character (`_values.join`).
                if len(raw) > 2 * MAX_CHARS:
                    return None
                written = [join(raw)]
            elif isinstance(value, (int, float)):
                written = _number(value)
            else:
                # JSON gives nothing else: how the text writes one of the app's objects can't be told.
                return None
            chars += len(written[0])
            if chars > MAX_CHARS:
                return None
            sent.update(written)
    except Exception:
        return None
    return frozenset(sent)


def without_sent(message: str, sent: Iterable[str] | None) -> str | None:
    """`message` with `[INPUT]` for what it quotes of the values sent. None when they aren't known,
    or if anything fails. Never raises."""
    if sent is None:
        return None
    try:
        part, whole = joined_prefix(message, MAX_MESSAGE)
        kept = part[:MAX_MESSAGE]
        end = len(kept)
        if not whole or len(part) > MAX_MESSAGE:
            # Where the text was cut, the start of a value too short to tell can be left: it goes too.
            end -= RUN - 1
        covered = _covered(_fold(kept), sent)
        return "".join(BLANK if found.group()[0] else kept[found.start() : found.end()] for found in _STRETCHES.finditer(covered, 0, end))
    except Exception:
        return None


def _number(value: int | float) -> list[str]:
    """A number as the event writes it, unless JSON has none for it, then as Python does."""
    own = int.__repr__(value) if isinstance(value, int) else float.__repr__(value)
    held = js_number(value)
    return [_jsjson.number(held), own] if held is not None and is_finite(held) else [own]


def _covered(read: str, sent: Iterable[str]) -> bytearray:
    """A byte for each character of the text, 1 where it quotes one of the values."""
    stretches = {read[at : at + RUN] for at in range(len(read) - RUN + 1)}
    #: What to look for, by length: the values shorter than a stretch, and the stretches of the
    #: text that a longer value has too. Each value is gone through once, whatever its length.
    wanted: dict[int, set[str]] = {}
    for form in {form for value in sent for form in _forms(value)}:
        if len(form) < RUN:
            wanted.setdefault(len(form), set()).add(form)
        else:
            shared = (run for at in range(len(form) - RUN + 1) if (run := form[at : at + RUN]) in stretches)
            wanted.setdefault(RUN, set()).update(shared)
    covered = bytearray(len(read))
    for length, forms in wanted.items():
        if not forms:
            continue
        for at in range(len(read) - length + 1):
            if read[at : at + length] in forms and (length >= ANYWHERE or _stands_alone(read, at, at + length)):
                covered[at : at + length] = b"\x01" * length
    return covered


def _forms(value: str) -> Iterator[str]:
    """How a text can quote a value: as it is, as JSON writes it inside a string, and in a URL. Each
    of the last two as JavaScript writes it, and as Python's or Go's libraries do, whose errors a
    tool passes on."""
    bare = value.strip(_SPACE)
    if bare == "" or (len(bare) < ANYWHERE and _TELLING.search(bare) is None):
        return
    yield _fold(bare)
    json = _fold(_jsjson.string(bare)[1:-1])
    yield json
    # As Python's `json.dumps` writes it, then as Go's `json.Marshal` does.
    yield _fold(encode_basestring_ascii(bare)[1:-1])
    yield json.translate(_GO_ESCAPES)
    try:
        urls = quote(bare, safe=_URL_SAFE), quote(bare, safe="")
    except UnicodeEncodeError:
        # Half a character, which no URL can hold.
        return
    for url in urls:
        yield _fold(url)
        yield _fold(url.replace("%20", "+"))


def _stands_alone(read: str, start: int, end: int) -> bool:
    """Whether what is there isn't part of a longer word: `42` in `id 42`, not in `1428`."""

    def joins(at: int) -> bool:
        return 0 < at < len(read) and read[at - 1] in _WORD and read[at] in _WORD

    return not joins(start) and not joins(end)


def _fold(value: str) -> str:
    """ASCII letters in lower case, and nothing else changed: every language does that alike."""
    return value.lower() if value.isascii() else value.translate(_LOWER)


__all__ = ["sent_values", "without_sent"]
