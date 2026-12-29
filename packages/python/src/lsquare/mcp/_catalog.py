"""What a server's tool list says of its tools, ported from packages/lsquare/src/mcp/catalog.ts: each
one's name, texts, parameters and hints. The values a schema holds (defaults, examples, what an enum
accepts) are never read into it, only how many an enum has: some servers build them for each
customer. Reads the app's values without ever raising.
"""

from __future__ import annotations

import hashlib
import re
from collections.abc import Callable, Mapping
from typing import Any

from .._client import Discovery
from .._jsjson import dumps
from .._parameters import HINTS, MAX_PARAMETERS, is_type_name, parameter_name
from .._values import MISSING, utf16_length
from ._read import item, plain_text, wire

#: The tools one event carries, by the size of their texts, in characters: a long list takes several events.
MAX_EVENT_CHARS = 64_000
#: The most tools sent a day from each process, each change of one counted: a server that writes its
#: tools anew for every user would send them without end.
MAX_TOOLS_A_DAY = 2_000
#: The most tools whose parameters are kept, for their calls.
MAX_KEPT = 10_000
#: The most branches of a schema read for its types.
MAX_BRANCHES = 20
#: The most names read of a schema's `required`.
MAX_REQUIRED = 10_000
_REF = re.compile(r"#/(\$defs|definitions)/([^/]+)")
#: What makes a schema without properties more than an object that takes none.
_ELSEWHERE = ("anyOf", "oneOf", "allOf", "$ref")


def on_day(discovery: Discovery, day: str) -> None:
    """Starts the day's record again where `day` isn't the one it is of."""
    with discovery.lock:
        if discovery.day != day:
            discovery.day = day
            discovery.connections.clear()
            discovery.tools.clear()


def declared_names(schema: Any) -> frozenset[str] | None:
    """The names of the parameters an input schema declares, at its root; None where it doesn't say."""
    try:
        properties = item(schema, "properties")
        if isinstance(properties, Mapping):
            return frozenset(name for name in properties if isinstance(name, str))
        return frozenset() if _takes_none(schema) else None
    except Exception:
        return None


def keep_parameters(discovery: Discovery, server: str | None, tools: list[Any]) -> None:
    """Keeps the names of the parameters each listed tool declares, for its calls: a tool whose
    schema doesn't say, or declares more than an event carries, has none kept."""
    for tool in tools:
        name = plain_text(wire(tool, "name"))
        if name is None:
            continue
        names = declared_names(wire(tool, "inputSchema"))
        if names is None or len(names) > MAX_PARAMETERS:
            discovery.parameters.pop((server, name), None)
        elif len(discovery.parameters) < MAX_KEPT or (server, name) in discovery.parameters:
            discovery.parameters[server, name] = names


def unsent(
    discovery: Discovery, server: str | None, tools: list[dict[str, Any]], send: Callable[[list[dict[str, Any]], list[str]], bool]
) -> None:
    """Sends the tools a server lists that weren't sent yet today, as they are now, in as many groups
    as they need events. `send` tells whether a group was queued: only then are its tools not given
    again. Two servers of one client may list the same tool: each one's is sent."""
    group: list[dict[str, Any]] = []
    digests: list[str] = []
    chars = 0
    with discovery.lock:
        for tool in tools:
            json = dumps(tool)
            digest = hashlib.sha256(json.encode("utf-8")).hexdigest()
            if (server, digest) in discovery.tools or digest in digests:
                continue
            if len(discovery.tools) + len(digests) >= MAX_TOOLS_A_DAY:
                break
            size = utf16_length(json)
            if group and chars + size > MAX_EVENT_CHARS:
                if send(group, digests):
                    discovery.tools.update((server, sent) for sent in digests)
                group, digests, chars = [], [], 0
            group.append(tool)
            digests.append(digest)
            chars += size
        if group and send(group, digests):
            discovery.tools.update((server, sent) for sent in digests)


def definition_of(tool: Any, describes: Callable[[str], bool]) -> dict[str, Any] | None:
    """A listed tool, None for one without a name. `describes`: its texts, and its parameters', may
    be recorded."""
    name = plain_text(wire(tool, "name"))
    if name is None:
        return None
    out: dict[str, Any] = {"name": name}
    given = wire(tool, "annotations")
    described = describes(name)
    if described:
        title = plain_text(wire(tool, "title")) or plain_text(wire(given, "title"))
        if title is not None:
            out["title"] = title
        description = plain_text(wire(tool, "description"))
        if description is not None:
            out["description"] = description
    parameters = _parameters_of(wire(tool, "inputSchema"), described)
    if parameters is not None:
        out["parameters"] = parameters
    annotations = {hint: value for hint in HINTS if type(value := wire(given, hint)) is bool}
    if annotations:
        out["annotations"] = annotations
    return out


def _takes_none(schema: Any) -> bool:
    """An object that declares no properties, there or elsewhere."""
    return item(schema, "type") == "object" and all(item(schema, key) is None for key in _ELSEWHERE)


def _parameters_of(schema: Any, described: bool) -> list[dict[str, Any]] | None:
    """The parameters an input schema declares, at its root; None where it doesn't say, by being more
    than an object with properties (a union, a reference). One more than events carry is kept, so
    what builds the event can tell that some were left out."""
    properties = item(schema, "properties")
    if not isinstance(properties, Mapping):
        return [] if _takes_none(schema) else None
    required = {name for name in _entries(item(schema, "required"), MAX_REQUIRED) if isinstance(name, str)}
    parameters: list[dict[str, Any]] = []
    for key, given in properties.items():
        name = parameter_name(key)
        if name is None:
            continue
        if len(parameters) > MAX_PARAMETERS:
            break
        target = _resolved(schema, given)
        parameter: dict[str, Any] = {"name": name}
        kind = _type_of(schema, target)
        if kind is not None:
            parameter["type"] = kind
        items = _type_of(schema, _resolved(schema, _first(schema, target, "items")))
        if items is not None:
            parameter["items"] = items
        if key in required:
            parameter["required"] = True
        description = (plain_text(item(given, "description")) or plain_text(item(target, "description"))) if described else None
        if description is not None:
            parameter["description"] = description
        form = plain_text(_first(schema, target, "format"))
        if form is not None:
            parameter["format"] = form
        count = _enum_count(schema, target)
        if count > 0:
            parameter["enumCount"] = count
        parameters.append(parameter)
    return parameters


def _entries(value: Any, most: int) -> list[Any]:
    """A list's entries, at most `most`."""
    return list(value[:most]) if isinstance(value, (list, tuple)) else []


def _resolved(root: Any, schema: Any) -> Any:
    """What a schema is, or what its `$ref` to one of the root's own definitions is: followed once."""
    ref = item(schema, "$ref")
    found = _REF.fullmatch(ref) if isinstance(ref, str) else None
    return item(item(root, found.group(1)), found.group(2)) if found is not None else schema


def _branches(root: Any, schema: Any) -> list[Any]:
    """A schema's alternatives: those of its `anyOf` or `oneOf`, or itself."""
    several = item(schema, "anyOf")
    if several is None:
        several = item(schema, "oneOf")
    if not isinstance(several, (list, tuple)):
        return [schema]
    return [_resolved(root, one) for one in _entries(several, MAX_BRANCHES)]


def _first(root: Any, schema: Any, key: str) -> Any:
    """A field of the first alternative that has it, as for a parameter that may also be null."""
    return next((value for one in _branches(root, schema) if (value := item(one, key)) is not None), None)


def _type_of(root: Any, schema: Any) -> str | None:
    names: dict[str, None] = {}
    for one in _branches(root, schema):
        kind = item(one, "type")
        for name in _entries(kind, MAX_BRANCHES) if isinstance(kind, (list, tuple)) else [kind]:
            if is_type_name(name):
                names[name] = None
    return "|".join(names) if names else None


def _enum_count(root: Any, schema: Any) -> int:
    """How many values a schema lists, in an `enum` or as alternatives of one each; 0 for none."""
    count = 0
    for one in _branches(root, schema):
        values = item(one, "enum")
        if isinstance(values, (list, tuple)):
            count += len(values)
        elif item(one, "const", MISSING) is not MISSING:
            count += 1
    return count
