"""The shared cases in packages/contract/tool-lists.json: what a `tools/list` says of who connected and
of the server's tools, and the names of the parameters a call passed. And what the events keep of
`before_send`'s output, their limits, and their place in the queue, a flush and the dry run.
"""

from __future__ import annotations

import concurrent.futures
import json
import subprocess
from functools import cache, partial
from typing import Any

import pytest

from cases_test import CAPTURED_AT, REPO, SDK, _int, _object, difference, expand, ingestion, require_node
from helpers import FakeTransport, Recorder, eventually
from lsquare import LSquare
from lsquare._client import Discovery
from lsquare._event import BuiltOk, Context, after_hook, build_call, build_connection, build_tools, byte_size
from lsquare._jsjson import dumps
from lsquare._redact import resolve_patterns
from lsquare.mcp._catalog import MAX_EVENT_CHARS, MAX_TOOLS_A_DAY, declared_names, definition_of, keep_parameters, on_day, unsent
from lsquare.mcp._empty import empty_result

LISTS = REPO / "packages" / "contract" / "tool-lists.json"
SERVER = {"name": "orders", "version": "1.0.0"}
DAY = CAPTURED_AT[:10]


@cache
def shared() -> dict[str, list[dict[str, Any]]]:
    text = LISTS.read_text("utf-8")
    found: dict[str, list[dict[str, Any]]] = json.loads(text, object_pairs_hook=_object, parse_int=_int)
    return found


def params(kind: str) -> list[Any]:
    return [pytest.param(case, id=case["name"]) for case in shared()[kind]]


def context(max_event_bytes: int = 256 * 1024) -> Context:
    return Context(sdk=SDK, patterns=resolve_patterns(None), redact_keys=[], max_event_bytes=max_event_bytes)  # type: ignore[arg-type]


def connection(given: dict[str, Any], hook: bool = False) -> Any:
    return build_connection({"capturedAt": CAPTURED_AT, **given}, context(), hook)  # type: ignore[typeddict-item]


def listed(tools: list[Any], describes: bool = True, hook: bool = False, max_event_bytes: int = 256 * 1024, server: Any = SERVER) -> Any:
    """The event of a list of tools, as the wrapper reads and queues it."""
    definitions = [found for tool in tools if (found := definition_of(tool, lambda _: describes)) is not None]
    digests: list[str] = []

    def send(_: list[dict[str, Any]], given: list[str]) -> bool:
        digests.extend(given)
        return True

    unsent(Discovery(), None, definitions, send)
    return build_tools({"capturedAt": CAPTURED_AT, "server": server, "tools": definitions, "digests": digests}, context(max_event_bytes), hook)


def sent(built: Any) -> dict[str, Any]:
    assert isinstance(built, BuiltOk), built
    return built.draft.event


def matches(event: dict[str, Any], expected: dict[str, Any]) -> None:
    given = {key: value for key, value in event.items() if key not in ("sdk", "capturedAt")}
    assert event["sdk"] == SDK and event["capturedAt"] == CAPTURED_AT
    found = difference(given, expand(expected))
    assert found is None, found


@pytest.mark.parametrize("hook", [False, True], ids=["as built", "through a before_send that changes nothing"])
@pytest.mark.parametrize("case", params("connections"))
def test_a_connection_is_the_shared_cases_event(case: dict[str, Any], hook: bool) -> None:
    built = connection(expand(case["connection"]), hook)
    matches(sent(after_hook(dict(sent(built)), built.draft, context()) if hook else built), case["event"])


@pytest.mark.parametrize("hook", [False, True], ids=["as built", "through a before_send that changes nothing"])
@pytest.mark.parametrize("case", params("tools"))
def test_a_list_of_tools_is_the_shared_cases_event(case: dict[str, Any], hook: bool) -> None:
    built = listed(expand(case["listed"]), case.get("descriptions", True), hook)
    event = dict(sent(after_hook(dict(sent(built)), built.draft, context()) if hook else built))
    assert event.pop("eventId").startswith("t/")
    if hook and "dropped" in case["event"]:
        # Dropped before the hook: nothing more is on its output.
        assert event["dropped"] == case["event"]["dropped"]
    matches(event, case["event"])


@pytest.mark.parametrize("case", params("calls"))
def test_a_calls_parameter_names_are_the_shared_cases(case: dict[str, Any]) -> None:
    known = declared_names(case["inputSchema"])
    assert known is not None
    names = [name for name in case["args"] if name in known]
    assert names == case["inputNames"] and len(case["args"]) - len(names) == case["undeclaredInputs"]
    event = sent(call(inputNames=names, undeclaredInputs=len(case["args"]) - len(names)))
    assert event["inputNames"] == case["inputNames"]
    assert event.get("undeclaredInputs", 0) == case["undeclaredInputs"] and ("undeclaredInputs" in event) == (case["undeclaredInputs"] > 0)


@pytest.mark.parametrize("case", params("results"))
def test_whether_a_result_is_empty_is_the_shared_cases(case: dict[str, Any]) -> None:
    result = expand(case["result"])
    empty = empty_result(result.get("content"), result.get("structuredContent"))
    assert empty is case["emptyResult"]
    assert sent(call(emptyResult=empty))["emptyResult"] is empty


def test_a_result_that_cant_be_read_isnt_said_to_be_empty() -> None:
    class Odd:
        pass

    class Trap(dict[str, Any]):
        def get(self, key: Any, default: Any = None) -> Any:
            raise RuntimeError("no")

    assert empty_result(None, None) is None
    assert empty_result([Trap()], None) is False
    # What JSON may write in a way of its own holds something.
    assert empty_result([], {"orders": [], "at": Odd()}) is False
    loop: dict[str, Any] = {"orders": []}
    loop["self"] = loop
    assert empty_result([], loop) is False


def test_whether_a_result_was_empty_is_a_boolean_the_hook_may_change_and_never_in_limited_diagnostics() -> None:
    for given in (1, "true", None):
        assert "emptyResult" not in sent(call(emptyResult=given))
    assert "emptyResult" not in sent(call(emptyResult=True, diagnostics=True))
    built = call(hook=True, emptyResult=True)
    for changed in (False, True):
        assert sent(after_hook({**sent(built), "emptyResult": changed}, built.draft, context()))["emptyResult"] is changed
    out = {key: value for key, value in sent(built).items() if key != "emptyResult"}
    assert "emptyResult" not in sent(after_hook(out, built.draft, context()))


def test_the_ingestion_accepts_every_shared_event() -> None:
    require_node()
    events = [sent(connection(expand(case["connection"]))) for case in shared()["connections"]]
    events += [sent(listed(expand(case["listed"]), case.get("descriptions", True))) for case in shared()["tools"]]
    events += [sent(call(inputNames=case["inputNames"], undeclaredInputs=case["undeclaredInputs"])) for case in shared()["calls"]]
    events += [sent(call(emptyResult=case["emptyResult"])) for case in shared()["results"]]
    assert ingestion(events) == ["valid"] * len(events)


_TYPESCRIPT = """
import { readFileSync } from 'node:fs'
const [src, file, sdk] = process.argv.slice(1)
const { buildConnection, buildTools } = await import(`${src}/event.ts`)
const { definitionOf } = await import(`${src}/mcp/catalog.ts`)
const { resolveKeys, resolvePatterns } = await import(`${src}/redact.ts`)
const context = { sdk: JSON.parse(sdk), patterns: resolvePatterns(undefined), redactKeys: resolveKeys(undefined), maxEventBytes: 256 * 1024 }
const capturedAt = '2026-10-28T00:00:00.000Z'
// As mcp-discovery.test.ts expands and builds them.
function expand(value) {
  if (Array.isArray(value)) return value.map(expand)
  if (typeof value !== 'object' || value === null) return value
  if ('$prose' in value) return 'lorem ipsum '.repeat(Math.ceil(value.$prose / 12)).slice(0, value.$prose)
  if ('$concat' in value) return value.$concat.map(expand).join('')
  return Object.fromEntries(Object.entries(value).map(([key, item]) => [key, expand(item)]))
}
const cases = JSON.parse(readFileSync(file, 'utf8'))
const built = [
  ...cases.connections.map((test) => buildConnection({ ...expand(test.connection), capturedAt }, context, false)),
  ...cases.tools.map((test) => {
    const tools = expand(test.listed).map((tool) => definitionOf(tool, () => test.descriptions !== false)).filter((tool) => tool !== undefined)
    return buildTools({ capturedAt, server: { name: 'orders', version: '1.0.0' }, tools, digests: [] }, context, false)
  }),
]
process.stdout.write(JSON.stringify(built.map((each) => JSON.stringify({ ...each.draft.event, ...(each.draft.kind === 'tools' ? { eventId: 't/' } : {}) }))))
"""


def test_typescript_writes_the_same_bytes() -> None:
    """Python only: each event's JSON text is the same, character for character, key order included.
    A tools event's ID aside, which each SDK makes its own way."""
    require_node()
    run = subprocess.run(
        ["node", "--import", "tsx", "--input-type=module", "-e", _TYPESCRIPT, (REPO / "packages" / "lsquare" / "src").as_uri(), str(LISTS), json.dumps(SDK)],
        cwd=REPO,
        capture_output=True,
        timeout=120,
    )
    assert run.returncode == 0, run.stderr.decode("utf-8", "replace")
    ours = [sent(connection(expand(case["connection"]))) for case in shared()["connections"]]
    ours += [{**sent(listed(expand(case["listed"]), case.get("descriptions", True))), "eventId": "t/"} for case in shared()["tools"]]
    assert [dumps(event) for event in ours] == json.loads(run.stdout)


def call(hook: bool = False, **fields: Any) -> Any:
    record: dict[str, Any] = {"callId": "call-1", "capturedAt": CAPTURED_AT, "toolName": "search_orders", "status": "completed", "durationMs": 1, "ids": {}, "diagnostics": False}
    return build_call({**record, **fields}, context(), hook)


# What the events keep of what they're given.


def test_a_list_of_tools_has_one_id_a_day_for_the_same_tools_of_the_same_server() -> None:
    tools: list[dict[str, Any]] = [{"name": "a", "inputSchema": {"type": "object"}}, {"name": "b"}]
    event = sent(listed(tools))
    assert event["eventId"] == sent(listed(tools))["eventId"] and len(event["eventId"]) == 66
    others = [listed(tools[:1]), listed([{**tools[0], "description": "changed"}, tools[1]]), listed(tools, server={"name": "orders", "version": "1.0.1"}), listed(tools, server=None)]
    assert len({event["eventId"], *(sent(other)["eventId"] for other in others)}) == 5


def test_more_than_100_parameters_are_cut_and_said_so() -> None:
    properties = {f"p{index}": {"type": "string"} for index in range(150)}
    event = sent(listed([{"name": "wide", "inputSchema": {"type": "object", "properties": properties}}]))
    assert [parameter["name"] for parameter in event["tools"][0]["parameters"]] == [f"p{index}" for index in range(100)]
    assert event["truncated"] == ["tools.parameters"]


def test_an_event_too_big_loses_its_parameters_descriptions_then_its_parameters() -> None:
    properties = {f"parameter_{index}": {"type": "string", "description": f"{index} " + "words " * 40} for index in range(90)}
    tools = [{"name": f"tool_{index}", "description": "Does it.", "inputSchema": {"type": "object", "properties": properties}} for index in range(3)]
    whole = sent(listed(tools))
    assert "truncated" not in whole
    without = sent(listed(tools, max_event_bytes=40_000))
    assert without["truncated"] == ["tools.parameters.description"] and byte_size(without) <= 40_000
    assert without["tools"][0]["parameters"][0] == {"name": "parameter_0", "type": "string"}
    bare = sent(listed(tools, max_event_bytes=2_000))
    assert bare["truncated"] == ["tools.parameters.description", "tools.parameters"]
    assert bare["tools"] == [{"name": f"tool_{index}", "description": "Does it."} for index in range(3)]
    built = listed(tools, max_event_bytes=100)
    assert not built.ok and built.code == "too_large"


def test_a_calls_parameter_names_are_checked_redacted_and_left_out_of_limited_diagnostics() -> None:
    names = ["ok", "ops@acme.com", "", "n" * 129, "bad\ud800", 7, *(f"p{index}" for index in range(200))]
    event = sent(call(inputNames=names, undeclaredInputs=2))
    assert event["inputNames"] == ["ok", "[EMAIL_1]", *(f"p{index}" for index in range(98))]
    assert event["undeclaredInputs"] == 2 and event["redactions"] == {"email": 1}
    for count in (0, -1, 1.5, "2", True, None):
        assert "undeclaredInputs" not in sent(call(inputNames=["ok"], undeclaredInputs=count))
    limited = sent(call(inputNames=["ok"], undeclaredInputs=2, diagnostics=True))
    assert limited["identity"] == "failed" and not {"inputNames", "undeclaredInputs"} & set(limited)


# before_send's output.


def test_before_send_changes_only_what_a_connection_says_of_the_server_and_the_app() -> None:
    built = connection({"orgId": "acme", "server": SERVER, "client": {"name": "app"}, "protocolVersion": "2025-11-25"}, hook=True)
    given = dict(sent(built))
    out = {**given, "orgId": "other", "eventId": "c/0", "kind": "turn", "capturedAt": "2020", "userId": "jane", "metadata": {"a": 1}, "tools": [], "client": {"name": "renamed"}}
    del out["protocolVersion"]
    event = sent(after_hook(out, built.draft, context()))
    assert event == {**{key: given[key] for key in given if key != "protocolVersion"}, "client": {"name": "renamed"}}


def test_before_send_changes_the_tools_which_are_checked_and_redacted_again() -> None:
    built = listed([{"name": "a", "description": "Write to ops@acme.com."}, {"name": "b"}], hook=True)
    given = dict(sent(built))
    assert given["tools"][0]["description"] == "Write to ops@acme.com."
    out = {
        **given,
        "orgId": "acme",
        "client": {"name": "app"},
        "server": None,
        "tools": [
            {**given["tools"][0], "default": "secret", "parameters": [{"name": "to", "type": "string", "enum": ["Jane"], "enumCount": 1, "required": False}, {"type": "string"}]},
            {"description": "no name"},
            "text",
        ],
    }
    event = sent(after_hook(out, built.draft, context()))
    assert event["tools"] == [{"name": "a", "description": "Write to [EMAIL_1].", "parameters": [{"name": "to", "type": "string", "enumCount": 1}]}]
    assert event["dropped"] == {"beforeSend.tools.parameters": "missing_name", "beforeSend.tools": "wrong_type"}
    assert not {"orgId", "client", "server"} & set(event) and event["eventId"] == given["eventId"]
    removed = sent(after_hook({key: value for key, value in given.items() if key != "tools"}, built.draft, context()))
    assert removed["tools"] == []


def test_before_send_changes_or_removes_a_calls_parameter_names() -> None:
    built = call(hook=True, inputNames=["ops@acme.com", "limit"], undeclaredInputs=2)
    given = dict(sent(built))
    assert given["inputNames"] == ["ops@acme.com", "limit"]
    assert sent(after_hook(given, built.draft, context()))["inputNames"] == ["[EMAIL_1]", "limit"]
    built = call(hook=True, inputNames=["a"], undeclaredInputs=2)
    out = {key: value for key, value in sent(built).items() if key not in ("inputNames", "undeclaredInputs")}
    assert not {"inputNames", "undeclaredInputs"} & set(sent(after_hook(out, built.draft, context())))


# The day's record.


def tools_named(*names: str, description: str = "") -> list[dict[str, Any]]:
    return [{"name": name, "description": description} for name in names]


def test_tools_are_sent_once_a_day_a_changed_one_again_alone_and_all_again_the_next_day() -> None:
    discovery, groups = Discovery(), []

    def send(tools: list[dict[str, Any]], digests: list[str]) -> bool:
        groups.append([tool["name"] for tool in tools])
        return True

    on_day(discovery, DAY)
    unsent(discovery, None, tools_named("a", "b", "a"), send)
    unsent(discovery, None, tools_named("a", "b"), send)
    unsent(discovery, None, [*tools_named("a"), *tools_named("b", description="changed")], send)
    assert groups == [["a", "b"], ["b"]]
    on_day(discovery, DAY)
    unsent(discovery, None, tools_named("a"), send)
    on_day(discovery, "2026-10-29")
    unsent(discovery, None, tools_named("a"), send)
    assert groups == [["a", "b"], ["b"], ["a"]]


def test_a_long_list_takes_several_events_and_one_refused_is_tried_again() -> None:
    discovery = Discovery()
    tools = tools_named(*(f"tool_{index}" for index in range(100)), description="d" * 2_000)
    groups: list[list[str]] = []

    def send(accept: Any, group: list[dict[str, Any]], digests: list[str]) -> bool:
        assert len(json.dumps(group, separators=(",", ":"))) <= MAX_EVENT_CHARS + len(group) + 1
        groups.append([tool["name"] for tool in group])
        return bool(accept(len(groups)))

    unsent(discovery, None, tools, partial(send, lambda count: count != 2))
    assert len(groups) == 4 and [name for group in groups for name in group] == [tool["name"] for tool in tools]
    refused = groups[1]
    groups.clear()
    unsent(discovery, None, tools, partial(send, lambda count: True))
    assert groups == [refused]


def test_at_most_2000_tools_a_day_are_sent_from_each_process() -> None:
    discovery = Discovery()
    count = 0

    def send(tools: list[dict[str, Any]], digests: list[str]) -> bool:
        nonlocal count
        count += len(tools)
        return True

    for turn in range(3):
        unsent(discovery, None, tools_named(*(f"tool_{index}" for index in range(900)), description=str(turn)), send)
    assert count == MAX_TOOLS_A_DAY == 2_000


def test_a_listed_tools_parameters_are_kept_until_its_schema_no_longer_says() -> None:
    discovery = Discovery()

    def schema(count: int) -> dict[str, Any]:
        return {"name": "t", "inputSchema": {"type": "object", "properties": {f"p{index}": {} for index in range(count)}}}

    keep_parameters(discovery, "orders", [schema(2), {"name": "none", "inputSchema": {"type": "object"}}, {"name": "unknown"}])
    assert discovery.parameters == {("orders", "t"): {"p0", "p1"}, ("orders", "none"): frozenset()}
    keep_parameters(discovery, "orders", [schema(101)])
    assert discovery.parameters == {("orders", "none"): frozenset()}


def test_reading_a_tool_never_raises_whatever_it_holds() -> None:
    class Raising:
        def __getattr__(self, name: str) -> Any:
            raise RuntimeError(name)

    looping: dict[str, Any] = {"type": "object", "properties": {"a": {"$ref": "#/$defs/A"}}, "$defs": {"A": {"$ref": "#/$defs/A"}}}
    schemas: list[Any] = [
        None, [], "text", Raising(), looping,
        {"properties": {"a": Raising(), "b": None, "c": {"anyOf": "x", "enum": 3, "type": {}}, 7: {}}, "required": 5},
        {"properties": {"a": {"anyOf": [None, Raising(), {"type": ["string", None, "null"]}]}}, "required": [[], "a"]},
    ]  # fmt: skip
    read = [definition_of({"name": "t", "inputSchema": schema, "annotations": Raising()}, lambda _: True) for schema in schemas]
    assert read[4:] == [
        {"name": "t", "parameters": [{"name": "a"}]},
        {"name": "t", "parameters": [{"name": "a"}, {"name": "b"}, {"name": "c"}]},
        {"name": "t", "parameters": [{"name": "a", "type": "string|null", "required": True}]},
    ]
    assert read[:4] == [{"name": "t"}] * 4 and definition_of(Raising(), lambda _: True) is None


# In the client.


def announced(lsquare: LSquare, **record: Any) -> Any:
    internal = lsquare._lsquare_internal()
    return internal.announce("connection", {"capturedAt": CAPTURED_AT, "orgId": "acme", **record}, "listing-1", internal.origin())


def test_a_flush_waits_for_a_list_and_counts_only_the_events_it_gave() -> None:
    transport, recorder = FakeTransport(), Recorder()
    lsquare = LSquare(api_key="lsq_test_key", endpoint="http://localhost:1", on_error=recorder.on_error, _transport=transport)
    internal = lsquare._lsquare_internal()
    silent: concurrent.futures.Future[None] = concurrent.futures.Future()
    internal.track("listing-0", silent, listing=True)
    result = lsquare.flush(timeout_ms=30)
    assert (result.sent, result.failed, result.pending) == (0, 0, 0) and recorder.codes() == []
    silent.set_result(None)
    telling: concurrent.futures.Future[None] = concurrent.futures.Future()
    internal.track("listing-1", telling, listing=True)
    waiting = concurrent.futures.ThreadPoolExecutor(1)
    try:
        flushed = waiting.submit(lsquare.flush, 5_000)
        assert announced(lsquare) is not None
        assert eventually(lambda: len(transport.events) == 1)
        assert not flushed.done()
        telling.set_result(None)
        result = flushed.result(5)
    finally:
        waiting.shutdown()
    assert (result.sent, result.failed, result.pending) == (1, 0, 0)
    lsquare.shutdown()


def test_shutdown_ends_a_list_still_waiting_with_nothing_to_report() -> None:
    recorder = Recorder()
    lsquare = LSquare(api_key="lsq_test_key", endpoint="http://localhost:1", on_error=recorder.on_error, _transport=FakeTransport())
    internal = lsquare._lsquare_internal()
    for name in ("before", "after"):
        done: concurrent.futures.Future[None] = concurrent.futures.Future()
        internal.track(name, done, discard=partial(done.set_result, None), listing=True)
        if name == "before":
            result = lsquare.shutdown(timeout_ms=20)
            assert (result.sent, result.failed, result.pending) == (0, 0, 0)
        assert done.done() and lsquare._finishing_calls == {}
    assert recorder.codes() == []


def test_the_dry_run_says_what_the_new_events_hold_never_their_content() -> None:
    recorder = Recorder()
    lsquare = LSquare(api_key="lsq_test_key", dry_run=True, logger=recorder)
    internal = lsquare._lsquare_internal()
    announced(lsquare, client={"name": "claude-code"})
    tools = [{"name": "search_orders", "description": "Finds orders."}, {"name": "ping"}]
    internal.announce("tools", {"capturedAt": CAPTURED_AT, "tools": tools, "digests": ["a", "b"]}, "listing-2", internal.origin())
    lsquare.flush()
    lines = [json.loads(message.split("] ", 1)[1]) for _, message in recorder.lines if message.startswith("[lsquare dry-run] {")]
    assert [(line["kind"], line["eventId"], line["fields"], line.get("tools")) for line in lines] == [
        ("connection", "from the organization, the server and the day, hashed", ["client", "orgId"], None),
        ("tools", "from the tools, the server and the day, hashed", ["tools"], 2),
    ]
    assert not any(word in str(recorder.lines) for word in ("acme", "claude-code", "search_orders", "Finds"))
    lsquare.shutdown()
