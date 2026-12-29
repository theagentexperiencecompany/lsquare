"""A list of tools, as a server gives it to agents: shaped and redacted like any text the app wrote,
as tools.ts does it."""

from __future__ import annotations

import re
from collections.abc import Mapping
from dataclasses import replace
from typing import Any, Final, TypedDict

from ._jsjson import read_fields
from ._normalize import Notes, Valid, id_value, shape_field, shape_text
from ._parameters import HINTS, MAX_PARAMETERS, is_type_name, name_value, parameter_name
from ._redact import TEXT_FIELD, Redactor
from ._shape import LIMITS, Shaped, ShapeState
from ._values import MISSING, Missing, as_object, is_safe_integer, js_number, text

_TOOL_FIELDS: Final = ("name", "title", "description", "parameters", "annotations")
_PARAMETER_FIELDS: Final = ("name", "type", "items", "required", "description", "format", "enumCount")
_FORMAT: Final = re.compile(r"[A-Za-z0-9_-]{1,64}", re.ASCII)


class ShapedTool(TypedDict, total=False):
    name: str
    title: Shaped
    description: Shaped
    #: Each as the event holds it, but for its description, not redacted yet.
    parameters: list[dict[str, Any]]
    annotations: dict[str, bool]


def shape_tools(value: object, state: ShapeState, notes: Notes) -> list[ShapedTool]:
    """The tools' own fields, as the wrapper read them or `before_send` gave them back, and nothing
    else: a value a schema holds (a default, an example, what an enum accepts) has no field to be in."""
    if not isinstance(value, (list, tuple)):
        notes.dropped["tools"] = "wrong_type"
        return []
    tools: list[ShapedTool] = []
    for item in value:
        found = as_object(item)
        given = read_fields(found, _TOOL_FIELDS, strict=True) if found is not None else {}
        name = name_value(given.get("name"))
        if name is None or not isinstance(id_value(name), Valid):
            notes.dropped["tools"] = "wrong_type" if found is None else "missing_name"
            continue
        tool: ShapedTool = {"name": name}
        title = _optional("tools.title", given.get("title"), LIMITS.parameter, state, notes)
        if title is not MISSING:
            tool["title"] = title
        description = _optional("tools.description", given.get("description"), LIMITS.description, state, notes)
        if description is not MISSING:
            tool["description"] = description
        parameters = given.get("parameters")
        if isinstance(parameters, (list, tuple)):
            tool["parameters"] = _shape_parameters(parameters, state, notes)
        hints = as_object(given.get("annotations"))
        if hints is not None:
            annotations = {hint: value for hint, value in read_fields(hints, HINTS, strict=True).items() if type(value) is bool}
            if annotations:
                tool["annotations"] = annotations
        tools.append(tool)
    return tools


def _optional(path: str, value: object, limit: int, state: ShapeState, notes: Notes) -> Shaped | Missing:
    return shape_field(state, notes, path, lambda: shape_text(value, limit, state, notes, path))


def _shape_parameters(value: list[Any] | tuple[Any, ...], state: ShapeState, notes: Notes) -> list[dict[str, Any]]:
    if len(value) > MAX_PARAMETERS:
        notes.truncated["tools.parameters"] = None
    parameters: list[dict[str, Any]] = []
    for item in value[:MAX_PARAMETERS]:
        found = as_object(item)
        given = read_fields(found, _PARAMETER_FIELDS, strict=True) if found is not None else {}
        name = parameter_name(given.get("name"))
        if name is None:
            notes.dropped["tools.parameters"] = "wrong_type" if found is None else "missing_name"
            continue
        parameter: dict[str, Any] = {"name": name}
        for key in ("type", "items"):
            kind = _type_value(given.get(key))
            if kind is not None:
                parameter[key] = kind
        if given.get("required") is True:
            parameter["required"] = True
        description = _optional("tools.parameters.description", given.get("description"), LIMITS.parameter, state, notes)
        if description is not MISSING:
            parameter["description"] = description
        form = given.get("format")
        if isinstance(form, str) and _FORMAT.fullmatch(form) is not None:
            parameter["format"] = text(form)
        count = js_number(given.get("enumCount"))
        if count is not None and is_safe_integer(count) and count >= 0:
            parameter["enumCount"] = count
        parameters.append(parameter)
    return parameters


def _type_value(value: object) -> str | None:
    """JSON Schema's type names, as an event joins them; None for anything else."""
    if isinstance(value, str) and len(value) <= 64 and all(is_type_name(name) for name in text(value).split("|")):
        return text(value)
    return None


def finish_tools(tools: list[ShapedTool], redactor: Redactor, all_: bool) -> list[dict[str, Any]]:
    """Shaped tools to an event's, their texts redacted, and the parameters' names with them: some
    servers build those for each customer. A tool's own name isn't, as on its calls."""
    scope = replace(TEXT_FIELD, all=all_)

    def finished(fields: Mapping[str, Any]) -> dict[str, Any]:
        return {key: redactor.finalize(value, scope) if key in ("title", "description") else value for key, value in fields.items()}

    def parameter(fields: dict[str, Any]) -> dict[str, Any]:
        return finished({**fields, "name": redactor.text(fields["name"])} if all_ else fields)

    out: list[dict[str, Any]] = []
    for tool in tools:
        made = finished(tool)
        if "parameters" in tool:
            made["parameters"] = [parameter(fields) for fields in tool["parameters"]]
        out.append(made)
    return out
