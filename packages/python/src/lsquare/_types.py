"""The event's types, as types.ts defines them (shared spec, section 2).

Events are plain dicts with the event's own camelCase keys, so the shared cases and the ingestion read
them as they are. These types describe them; the pipeline builds them as ``dict[str, Any]``.
"""

from __future__ import annotations

from typing import Dict, List, Literal, TypedDict, Union

Json = Union[str, int, float, bool, None, List["Json"], Dict[str, "Json"]]

#: Built-in redaction patterns.
PatternName = Literal["email", "phone", "card", "secret", "ip"]

#: Why a value was removed from an event, recorded in the event's ``dropped``.
DroppedReason = Literal["wrong_type", "not_json", "missing_name", "unsafe_integer", "empty", "too_large"]

#: One limited-diagnostics category, when ``identify`` failed.
ErrorCategory = Literal["thrown", "tool_error", "protocol", "timeout"]

#: Why building an event dropped it.
BuildError = Literal["invalid_input", "invalid_id", "too_large"]

Status = Literal["completed", "error"]
SessionSource = Literal["sent", "issued", "protocol"]
Round = Literal["input_required", "continuation"]


class _SdkInfo(TypedDict):
    name: str
    version: str
    language: Literal["js", "python"]


class SdkInfo(_SdkInfo, total=False):
    #: The runtime and its version, such as ``python/3.12``.
    runtime: str


class Named(TypedDict, total=False):
    name: str
    version: str


class ToolCall(TypedDict, total=False):
    name: str
    input: Json
    resultChars: float
    resultIsError: bool
    errorMessage: str
    durationMs: float


class Usage(TypedDict, total=False):
    inputTokens: float
    outputTokens: float
    costUsd: float


class TurnError(TypedDict, total=False):
    message: str
    type: str


class TurnFields(TypedDict, total=False):
    """A turn's own fields: those of a ``turn`` event, and of a call's ``agent`` part."""

    question: str
    answer: str
    turnId: str
    status: Status
    error: TurnError
    #: Absent means not recorded or all invalid; ``[]`` means no tools were called.
    toolCalls: List[ToolCall]
    usage: Usage
    latency: Json
    verification: Json
    client: Union[str, Named]
    apiKeyId: str
    surface: str


class EventBase(TypedDict, total=False):
    eventId: str
    schemaVersion: Literal[2]
    capturedAt: str
    source: Literal["live"]
    sdk: SdkInfo
    orgId: str
    userId: str
    conversationId: str
    metadata: Dict[str, Union[str, float, bool, None]]
    #: Replacements made by built-in redaction, per pattern.
    redactions: Dict[str, int]
    #: Values the SDK removed: path to reason. Paths never contain keys from the app's data.
    dropped: Dict[str, DroppedReason]
    #: Fields shortened, or left out for size (those are then absent).
    truncated: List[str]


class TurnEvent(EventBase, TurnFields, total=False):
    """From ``capture()`` outside an instrumented call."""

    kind: Literal["turn"]
    toolName: str
    callId: str


class CallError(TypedDict, total=False):
    message: str
    type: str
    code: Union[float, str]
    category: ErrorCategory


class Task(TypedDict):
    id: str
    status: str


class ToolCallEvent(EventBase, total=False):
    """One ``tools/call``, from the wrapper."""

    kind: Literal["tool_call"]
    callId: str
    turnRef: str
    toolName: str
    server: Named
    client: Named
    #: The HTTP request's ``User-Agent``, cut at 200 characters: what sent the call, for a client
    #: that gave no name. It can be an HTTP library's, so it never fills ``client``.
    userAgent: str
    protocolVersion: str
    sessionId: str
    sessionSource: SessionSource
    input: Json
    #: MCP's result, with files reduced to their size and text shortened.
    result: Dict[str, Json]
    status: Status
    error: CallError
    durationMs: float
    round: Round
    task: Task
    intent: str
    #: The tool's description, as agents are listed it: cut at 1,000 characters.
    toolDescription: str
    #: The server's instructions, as it gives them to clients: cut at 2,000 characters.
    serverInstructions: str
    #: The names of the parameters the call passed, of those the tool declares, whether or not inputs
    #: are recorded: never a value.
    inputNames: List[str]
    #: How many it passed that the tool doesn't declare: what an agent called them isn't recorded.
    undeclaredInputs: int
    #: Whether a completed call's result held nothing (``[]``, ``{"orders": [], "total": 0}``), whether
    #: or not results are recorded.
    emptyResult: bool
    extra: Literal["missing_tools"]
    #: What ``capture()`` sent from inside the call before the tool returned.
    agent: TurnFields
    #: ``identify`` failed: only the fields every event needs are kept.
    identity: Literal["failed"]


class ConnectionEvent(EventBase, total=False):
    """An organization's app asked the server for its tools: at most once a day (UTC) for an
    organization from each process. It never has a ``userId``, a ``conversationId`` or ``metadata``."""

    kind: Literal["connection"]
    server: Named
    client: Named
    protocolVersion: str


class ToolParameter(TypedDict, total=False):
    """One parameter of a tool, as its input schema declares it."""

    name: str
    #: JSON Schema's type, or several joined by ``|``.
    type: str
    #: An array's: the type of its items.
    items: str
    required: Literal[True]
    #: Cut at 300 characters. Left out where ``descriptions`` is off for the tool.
    description: str
    format: str
    #: How many values it accepts, where the schema lists them: the values are never recorded.
    enumCount: int


class ToolAnnotations(TypedDict, total=False):
    readOnlyHint: bool
    destructiveHint: bool
    idempotentHint: bool
    openWorldHint: bool


class ToolDefinition(TypedDict, total=False):
    name: str
    title: str
    #: Cut at 1,000 characters. Left out, as the title is, where ``descriptions`` is off for the tool.
    description: str
    #: Absent where the schema doesn't say: ``[]`` is a tool that takes none.
    parameters: List[ToolParameter]
    annotations: ToolAnnotations


class ToolsEvent(EventBase, total=False):
    """Tools as the server listed them to an agent: the first time each process lists them on a day
    (UTC), and when one changes. A long list takes several. It doesn't say who asked."""

    kind: Literal["tools"]
    server: Named
    tools: List[ToolDefinition]


LSquareEvent = Union[TurnEvent, ToolCallEvent, ConnectionEvent, ToolsEvent]
EventKind = Literal["turn", "tool_call", "connection", "tools"]

__all__ = [
    "BuildError",
    "CallError",
    "ConnectionEvent",
    "DroppedReason",
    "ErrorCategory",
    "EventBase",
    "EventKind",
    "Json",
    "LSquareEvent",
    "Named",
    "PatternName",
    "Round",
    "SdkInfo",
    "SessionSource",
    "Status",
    "Task",
    "ToolAnnotations",
    "ToolCall",
    "ToolCallEvent",
    "ToolDefinition",
    "ToolParameter",
    "ToolsEvent",
    "TurnError",
    "TurnEvent",
    "TurnFields",
    "Usage",
]
