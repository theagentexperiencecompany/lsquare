"""What an event may say of a tool's parameters, as parameters.ts has it: read by the wrapper from what
a server lists, and by the event from what the wrapper or `before_send` gives."""

from __future__ import annotations

import re
from typing import Final

from ._values import join, readable

#: The most parameters kept of a tool, and names kept of a call.
MAX_PARAMETERS: Final = 100
#: A name's longest, in characters: a longer one isn't one an agent is meant to write.
_MAX_NAME: Final = 128
#: MCP's hints on what a tool does.
HINTS: Final = ("readOnlyHint", "destructiveHint", "idempotentHint", "openWorldHint")
#: JSON Schema's types.
_TYPES: Final = frozenset(["string", "number", "integer", "boolean", "array", "object", "null"])
#: Left in a joined string, a lone surrogate, which the ingestion refuses in a name.
_LONE_SURROGATE: Final = re.compile(r"[\ud800-\udfff]")


def name_value(value: object) -> str | None:
    """A name the ingestion takes: not empty, without a NUL or a lone surrogate. None for any other."""
    value = readable(value)
    if not isinstance(value, str) or value == "":
        return None
    name = join(value)
    return None if "\x00" in name or _LONE_SURROGATE.search(name) is not None else name


def parameter_name(value: object) -> str | None:
    """A parameter's: short too, so all of an event's fit it."""
    value = readable(value)
    # A character is at most two of Python's code points, before they're joined.
    if not isinstance(value, str) or len(value) > 2 * _MAX_NAME:
        return None
    name = name_value(value)
    return name if name is not None and len(name) <= _MAX_NAME else None


def is_type_name(name: object) -> bool:
    return isinstance(name, str) and name in _TYPES
