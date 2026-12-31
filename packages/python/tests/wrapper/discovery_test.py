"""discovery: from a `tools/list`, which organization connected and what tools the server offers, and
on each call the names of the parameters it passed, on each line. The shared cases are in
../tool_lists_test.py."""

from __future__ import annotations

import asyncio
import json
import threading
import time
import weakref
from collections.abc import Callable
from datetime import datetime, timezone
from typing import Any, Literal, Optional

import pytest
from pydantic import BaseModel, Field

from cases_test import REPO, ingestion, node_available
from helpers import Held, Recorder, acollected, eventually
from lines import MAJOR, Events, client, connect, high, low, needs_line, tool
from lsquare import LSquare
from lsquare._sending import Reply
from lsquare.mcp import IdentifyInput, _discover, instrument
from transport_test import http_app, over_http, serving

pytestmark = [needs_line, pytest.mark.anyio]
NONE_SENT = (0, 0, 0, 0)
#: The only keys a connection may have.
CONNECTION_KEYS = {"eventId", "schemaVersion", "kind", "capturedAt", "source", "sdk", "orgId", "server", "client", "protocolVersion"}


@pytest.fixture
def anyio_backend() -> str:
    return "asyncio"


def acme(call: IdentifyInput) -> Any:
    return {"orgId": "acme", "userId": "jane", "conversationId": "c-1", "metadata": {"plan": "gold"}}


async def acme_async(call: IdentifyInput) -> Any:
    await asyncio.sleep(0)
    return acme(call)


def search(query: str, limit: int = 10) -> str:
    return f"found {query}"


def orders(lsquare: LSquare, description: str = "Finds orders.", **options: Any) -> Any:
    """A server with one tool, made anew as a stateless one is for each request."""
    app = high("orders")
    tool(app, search, description=description)
    return instrument(app, lsquare, **options)


class Address(BaseModel):
    """Where it goes."""

    city: str = Field(default="Springfield", examples=["Shelbyville"])


def ship(
    to: Address,
    note: Optional[str] = None,
    speed: Literal["slow", "acme-express"] = "slow",
    tags: Optional[list[str]] = None,
    count: int = 4_217_000_019,
) -> str:
    return "ok"


SEARCH: dict[str, Any] = {
    "name": "search",
    "description": "Finds orders.",
    "inputSchema": {
        "type": "object",
        "properties": {"query": {"type": "string", "description": "Words."}, "limit": {"type": "integer"}},
        "required": ["query"],
    },
}


async def answer(name: str, arguments: dict[str, Any]) -> Any:
    return [{"type": "text", "text": "ok"}]


def low_orders(lsquare: LSquare, tools: list[dict[str, Any]] | None = None, **options: Any) -> Any:
    return instrument(low("orders", [SEARCH] if tools is None else tools, answer), lsquare, **options)


async def listed(app: Any) -> list[Any]:
    async with connect(app) as connection:
        return await connection.tools()


def of(events: Events, kind: str) -> list[dict[str, Any]]:
    return [event for event in events.events if event["kind"] == kind]


async def flushed(lsquare: LSquare) -> tuple[int, int, int, int]:
    result = await lsquare.aflush(timeout_ms=5_000)
    return result.sent, result.skipped, result.failed, result.pending


def warned(recorder: Recorder) -> list[str]:
    return [message for level, message in recorder.lines if level == "warn"]


@pytest.mark.parametrize("identify", [acme, acme_async], ids=["sync", "async"])
@pytest.mark.parametrize("make", [orders, low_orders], ids=["high-level", "low-level"])
async def test_records_who_connected_and_the_tools_listed_without_a_call(make: Callable[..., Any], identify: Callable[..., Any]) -> None:
    recorder = Recorder()
    lsquare, events = client(on_error=recorder.on_error, logger=recorder)
    await listed(make(lsquare, identify=identify))
    await flushed(lsquare)
    [connection] = of(events, "connection")
    assert connection["orgId"] == "acme" and connection["server"]["name"] == "orders" and connection["client"]["name"]
    # Never who the person is, though identify gave it.
    assert set(connection) <= CONNECTION_KEYS
    assert not any(word in json.dumps(events.events) for word in ("jane", "c-1", "gold"))
    [tools] = of(events, "tools")
    # As the server lists it: without what the extras add to it.
    [only] = tools["tools"]
    assert (only["name"], only["description"]) == ("search", "Finds orders.")
    assert [(each["name"], each["type"], each.get("required", False)) for each in only["parameters"]] == [("query", "string", True), ("limit", "integer", False)]
    assert not {"orgId", "userId", "client"} & set(tools)
    assert recorder.codes() == [] and warned(recorder) == []
    # The core's tests check every field there (../tool_lists_test.py). CI's wrapper jobs install no
    # Node packages, so what a real list gives is checked where they are.
    if node_available() and (REPO / "node_modules" / "tsx").exists():
        assert ingestion(events.events) == ["valid"] * len(events.events)


async def test_reads_pydantics_references_and_optional_parameters_and_none_of_their_values() -> None:
    lsquare, events = client()
    app = high("orders")
    tool(app, ship)
    await listed(instrument(app, lsquare))
    await flushed(lsquare)
    [event] = of(events, "tools")
    parameters = {each["name"]: each for each in event["tools"][0]["parameters"]}
    assert list(parameters) == ["to", "note", "speed", "tags", "count"]
    assert parameters["to"]["type"] == "object" and parameters["to"]["description"] == "Where it goes." and parameters["to"]["required"] is True
    assert parameters["note"]["type"] == "string|null" and "required" not in parameters["note"]
    assert parameters["speed"]["enumCount"] == 2 and parameters["speed"]["type"] == "string"
    assert (parameters["tags"]["type"], parameters["tags"]["items"]) == ("array|null", "string")
    assert parameters["count"] == {"name": "count", "type": "integer"}
    assert not any(value in json.dumps(events.events) for value in ("Springfield", "Shelbyville", "acme-express", "slow", "4217000019"))


async def test_records_the_hints_and_the_title_of_a_tool() -> None:
    lsquare, events = client()
    described = {**SEARCH, "annotations": {"title": "Search orders", "readOnlyHint": True, "openWorldHint": False}}
    await listed(low_orders(lsquare, [described, {**SEARCH, "name": "other", "title": "Other"}]))
    await flushed(lsquare)
    [event] = of(events, "tools")
    first, second = event["tools"]
    assert first["title"] == "Search orders" and first["annotations"] == {"readOnlyHint": True, "openWorldHint": False}
    assert second["title"] == "Other" and "annotations" not in second


async def test_once_a_day_for_an_organization_and_for_a_tool_whichever_server_object_lists_them() -> None:
    lsquare, events = client()
    org = "acme"

    async def once(description: str = "Finds orders.") -> None:
        await listed(orders(lsquare, description, identify=lambda call: {"orgId": org}))
        await flushed(lsquare)

    await once()
    await once()
    org = "globex"
    await once()
    assert [event["orgId"] for event in of(events, "connection")] == ["acme", "globex"]
    assert len(of(events, "tools")) == 1
    await once("Finds orders by text.")
    assert [[each["description"] for each in event["tools"]] for event in of(events, "tools")] == [["Finds orders."], ["Finds orders by text."]]


async def test_each_servers_own_when_two_of_one_client_list_the_same_tool() -> None:
    lsquare, events = client()
    for name in ("orders", "billing", "orders"):
        await listed(instrument(low(name, [SEARCH], answer), lsquare))
    await flushed(lsquare)
    assert [event["server"]["name"] for event in of(events, "tools")] == ["orders", "billing"]


@pytest.mark.parametrize("hook", [None, lambda event: event], ids=["no hook", "before_send"])
async def test_skips_a_placeholder_the_servers_own_name_holds(hook: Any) -> None:
    lsquare, events = client(before_send=hook)
    await listed(instrument(low("[EMAIL_1]", [{**SEARCH, "description": "Write to ops@acme.com."}], answer), lsquare))
    await flushed(lsquare)
    [event] = of(events, "tools")
    assert (event["server"]["name"], event["tools"][0]["description"]) == ("[EMAIL_1]", "Write to [EMAIL_2].")


async def test_a_changed_tool_is_sent_again_alone() -> None:
    lsquare, events = client()
    other = {**SEARCH, "name": "other"}
    await listed(low_orders(lsquare, [SEARCH, other]))
    await flushed(lsquare)
    await listed(low_orders(lsquare, [SEARCH, {**other, "description": "Changed."}]))
    await flushed(lsquare)
    assert [[each["name"] for each in event["tools"]] for event in of(events, "tools")] == [["search", "other"], ["other"]]


async def test_again_the_next_day_with_other_ids_and_with_the_same_ones_from_another_process(monkeypatch: pytest.MonkeyPatch) -> None:
    now = "2026-12-28T23:59:00.000Z"
    monkeypatch.setattr("lsquare.mcp._discover._iso_now", lambda: now)
    clients = [client(), client()]
    for lsquare, _ in clients:
        await listed(orders(lsquare, identify=acme))
        await flushed(lsquare)
    (first, events), (_, others) = clients
    before = {event["eventId"] for event in events.events}
    assert len(before) == 2 and {event["eventId"] for event in others.events} == before
    now = "2026-12-29T00:01:00.000Z"
    await listed(orders(first, identify=acme))
    await flushed(first)
    assert len(events.events) == 4 and len({event["eventId"] for event in events.events}) == 4


async def test_asks_identify_with_no_tool_and_no_arguments_and_says_which_request_it_is() -> None:
    lsquare, _ = client()
    seen: list[IdentifyInput] = []

    def identify(call: IdentifyInput) -> Any:
        seen.append(call)
        return {"orgId": "acme"}

    async with connect(orders(lsquare, identify=identify)) as connection:
        await connection.tools()
        await flushed(lsquare)
        await connection.call("search", {"query": "a"})
    await flushed(lsquare)
    # mcp 1.x's client lists the tools again of itself, to check a call's result.
    first, *calls = seen
    assert (first.request, first.tool_name, first.args) == ("tools/list", "", {})
    assert first.context is not None and not first.signal.aborted
    assert [(call.tool_name, call.args) for call in calls if call.request == "tools/call"] == [("search", {"query": "a"})]


def throws(call: IdentifyInput) -> Any:
    raise RuntimeError("no arguments for acme-secret")


async def rejects(call: IdentifyInput) -> Any:
    raise RuntimeError("no arguments for acme-secret")


@pytest.mark.parametrize(
    ("identify", "why"),
    [
        (throws, "threw"),
        (rejects, "threw"),
        (lambda call: {"userId": "jane"}, "gave no orgId"),
        (lambda call: None, "gave no orgId"),
        (lambda call: {"orgId": ""}, "gave no orgId"),
        (lambda call: {"orgId": 7}, "returned an invalid orgId"),
        (lambda call: {"orgId": "x" * 513}, "returned an invalid orgId"),
    ],
    ids=["throws", "rejects", "no organization", "nothing", "an empty one", "not a string", "too long"],
)
async def test_sends_no_connection_when_identify_gives_no_organization_and_says_so_once(identify: Callable[..., Any], why: str) -> None:
    recorder = Recorder()
    lsquare, events = client(on_error=recorder.on_error, logger=recorder)
    app = orders(lsquare, identify=identify)
    await listed(app)
    await flushed(lsquare)
    await listed(app)
    assert await flushed(lsquare) == NONE_SENT
    assert of(events, "connection") == []
    # The tools say nothing of who asked: they are sent all the same.
    assert len(of(events, "tools")) == 1
    said = f"[lsquare] identify {why} for a tools/list, which has no tool name or arguments: an organization that connects isn't recorded until its first call."
    assert await asyncio.to_thread(eventually, lambda: warned(recorder) == [said])
    assert recorder.codes() == []


async def test_sends_no_connection_without_identify_and_says_nothing() -> None:
    recorder = Recorder()
    lsquare, events = client(on_error=recorder.on_error, logger=recorder)
    await listed(orders(lsquare))
    await flushed(lsquare)
    assert [event["kind"] for event in events.events] == ["tools"]
    assert recorder.codes() == [] and warned(recorder) == []


@pytest.mark.parametrize("sync", [True, False], ids=["sync", "async"])
async def test_never_holds_the_list_back_for_identify_and_flush_waits_for_it(sync: bool) -> None:
    lsquare, events = client()
    gate = threading.Event()

    def held(call: IdentifyInput) -> Any:
        gate.wait(5)
        return {"orgId": "acme"}

    async def held_async(call: IdentifyInput) -> Any:
        while not gate.is_set():
            await asyncio.sleep(0.005)
        return {"orgId": "acme"}

    async with connect(orders(lsquare, identify=held if sync else held_async)) as connection:
        assert len(await connection.tools()) >= 1
        assert not gate.is_set() and of(events, "connection") == []
        flush = asyncio.create_task(lsquare.aflush(timeout_ms=5_000))
        await asyncio.sleep(0.05)
        assert not flush.done()
        gate.set()
        result = await flush
    assert (result.failed, result.pending) == (0, 0) and result.sent >= 1
    assert len(of(events, "connection")) == 1


async def test_gives_identify_a_second_and_aborts_it_then() -> None:
    recorder = Recorder()
    lsquare, events = client(on_error=recorder.on_error, logger=recorder)
    signals: list[Any] = []

    async def slow(call: IdentifyInput) -> Any:
        signals.append(call.signal)
        while not call.signal.aborted:
            await asyncio.sleep(0.01)
        return {"orgId": "acme"}

    started = time.monotonic()
    async with connect(orders(lsquare, identify=slow)) as connection:
        await connection.tools()
        assert time.monotonic() - started < 0.9
        result = await lsquare.aflush(timeout_ms=5_000)
        assert 0.9 < time.monotonic() - started < 3
        assert (result.failed, result.pending) == (0, 0)
        assert await asyncio.to_thread(eventually, lambda: bool(signals) and signals[0].aborted)
    await flushed(lsquare)
    assert of(events, "connection") == [] and recorder.codes() == []
    assert "identify took longer than its deadline for a tools/list" in warned(recorder)[0]


async def test_an_identify_that_never_ends_keeps_nothing_of_the_list_past_its_deadline(monkeypatch: pytest.MonkeyPatch) -> None:
    lsquare, _ = client()
    release = threading.Event()
    kept: list[weakref.ref[Any]] = []
    original = _discover._connect

    class Tagged(dict[str, Any]):
        pass

    def stuck(call: IdentifyInput) -> Any:
        del call
        release.wait(10)

    def watching(state: Any, dispatch: Any, head: Any, *rest: Any) -> Any:
        tagged = Tagged(head)
        # Its queue keeps this list's record, as conclude() keeps the queue.
        kept.append(weakref.ref(tagged))
        deadline, queue, *others = rest
        return original(state, dispatch, head, deadline, lambda kind, record: bool(tagged) and queue(kind, record), *others)

    monkeypatch.setattr(_discover, "IDENTIFY_WAIT_S", 0.05)
    monkeypatch.setattr(_discover, "_connect", watching)
    try:
        await listed(orders(lsquare, identify=stuck))
        assert await flushed(lsquare) is not None
        assert len(kept) == 1 and await acollected(kept[0])
    finally:
        release.set()


async def test_doesnt_call_identify_after_shutdown() -> None:
    recorder = Recorder()
    lsquare, events = client(on_error=recorder.on_error)
    asked: list[Any] = []
    app = orders(lsquare, identify=asked.append)
    await lsquare.ashutdown()
    assert len(await listed(app)) >= 1
    assert asked == [] and events.events == [] and recorder.codes() == []


async def test_shutdown_ends_a_list_whose_identify_still_runs_with_nothing_counted_or_reported() -> None:
    recorder = Recorder()
    lsquare, events = client(on_error=recorder.on_error, logger=recorder)
    release = threading.Event()

    def held(call: IdentifyInput) -> Any:
        release.wait(5)
        return {"orgId": "acme"}

    try:
        await listed(orders(lsquare, identify=held))
        result = await lsquare.ashutdown(timeout_ms=200)
    finally:
        release.set()
    assert (result.failed, result.pending) == (0, 0)
    assert recorder.codes() == [] and warned(recorder) == [] and of(events, "connection") == []


async def test_shutdown_waits_for_a_list_whose_identify_still_runs_and_sends_what_it_gives() -> None:
    lsquare, events = client()

    async def slow(call: IdentifyInput) -> Any:
        await asyncio.sleep(0.1)
        return {"orgId": "acme"}

    async with connect(orders(lsquare, identify=slow)) as connection:
        await connection.tools()
        result = await lsquare.ashutdown(timeout_ms=5_000)
    assert (result.failed, result.pending) == (0, 0)
    assert [event["orgId"] for event in of(events, "connection")] == ["acme"]


async def test_leaves_half_of_the_hook_limit_to_calls() -> None:
    lsquare, events = client(max_concurrent_hooks=2, batch_interval_ms=50)
    release = threading.Event()
    lists = 0

    def identify(call: IdentifyInput) -> Any:
        nonlocal lists
        if call.request == "tools/list":
            lists += 1
            release.wait(5)
        return {"orgId": "acme"}

    try:
        async with connect(orders(lsquare, identify=identify)) as connection:
            await connection.tools()
            await connection.tools()
            await connection.call("search", {"query": "a"})
            assert await asyncio.to_thread(eventually, lambda: len(events.calls()) == 1 and lists == 1)
            assert events.calls()[0]["orgId"] == "acme"
    finally:
        release.set()
    # Nor was it asked later, for the other lists.
    await flushed(lsquare)
    assert lists == 1


async def test_a_list_doesnt_change_what_a_failed_identify_of_a_call_needs_from_capture() -> None:
    lsquare, events = client()
    calls = 0

    def identify(call: IdentifyInput) -> Any:
        nonlocal calls
        if call.request == "tools/list":
            return {"orgId": "acme"}
        calls += 1
        if calls > 1:
            raise RuntimeError("down")
        return {"orgId": "acme", "userId": "jane"}

    def ask() -> str:
        lsquare.capture({"orgId": "acme", "question": "q", "answer": "a"})
        return "ok"

    app = high("orders")
    tool(app, ask)
    instrument(app, lsquare, identify=identify)
    async with connect(app) as connection:
        await connection.call("ask")
        await flushed(lsquare)
        await connection.tools()
        await flushed(lsquare)
        await connection.call("ask")
    await flushed(lsquare)
    # The organization alone isn't what identify last gave a call: diagnostics.
    assert [event.get("identity") for event in events.calls()] == [None, "failed"]


async def test_discovery_off_records_none_of_it_and_leaves_the_list_and_the_calls_as_they_were() -> None:
    lsquare, events = client()
    asked: list[str] = []

    def identify(call: IdentifyInput) -> Any:
        asked.append(call.request)
        return {"orgId": "acme"}

    async with connect(orders(lsquare, identify=identify, discovery=False)) as connection:
        await connection.tools()
        await connection.call("search", {"query": "a", "made_up": 1})
    await flushed(lsquare)
    assert [event["kind"] for event in events.events] == ["tool_call"] and asked == ["tools/call"]
    assert not {"inputNames", "undeclaredInputs"} & set(events.events[0])


@pytest.mark.parametrize("make", [orders, low_orders], ids=["high-level", "low-level"])
async def test_lists_the_same_whether_it_is_on_or_off(make: Callable[..., Any]) -> None:
    dumps = []
    for discovery in (True, False):
        tools = await listed(make(client()[0], identify=acme, discovery=discovery))
        dumps.append([each.model_dump(mode="json", by_alias=True) for each in tools])
    assert dumps[0] == dumps[1] and dumps[0]


async def test_names_the_parameters_a_call_passed_with_inputs_off_and_only_counts_an_agents_own() -> None:
    lsquare, events = client()
    async with connect(orders(lsquare, inputs=False, results=False)) as connection:
        passed: list[tuple[str, dict[str, Any]]] = [
            ("search", {"limit": 3, "query": "orders of jane", "intent": "find them"}),
            ("search", {"query": "x", "customer_jane": "secret"}),
            ("search", {"limit": 4_217_000_019}),
            ("nowhere", {"query": "x"}),
            ("get_more_tools", {"request": "a secret tool"}),
        ]
        for name, arguments in passed:
            await connection.call(name, arguments)
            await flushed(lsquare)
    named = [(event["toolName"], event.get("inputNames"), event.get("undeclaredInputs")) for event in events.calls()]
    assert named == [
        ("search", ["limit", "query"], None),
        ("search", ["query"], 1),
        # Refused, for the one it needs.
        ("search", ["limit"], None),
        # No such tool, and the SDK's own: nothing to name them by.
        ("nowhere", None, None),
        ("get_more_tools", None, None),
    ]
    # The first found something, as did the second where the SDK lets a made-up name through. The
    # rest failed, or are the SDK's own.
    first, second, *others = (event.get("emptyResult") for event in events.calls())
    assert first is False and second in (False, None) and others == [None, None, None]
    said = json.dumps(events.events)
    # What the agent said it wants (the intent extra) is recorded whatever `inputs` says.
    assert [word for word in ("jane", "secret", "4217000019") if word in said] == []


async def test_a_call_with_no_arguments_of_a_known_tool_has_no_names_to_give() -> None:
    def ping() -> str:
        return "pong"

    lsquare, events = client()
    app = high("orders")
    tool(app, ping)
    async with connect(instrument(app, lsquare)) as connection:
        await connection.call("ping")
    await flushed(lsquare)
    [event] = events.calls()
    assert event["inputNames"] == [] and "undeclaredInputs" not in event


def find(kind: str) -> Any:
    if kind == "raises":
        raise RuntimeError("down")
    return {"none": {"orders": [], "total": 0}, "some": {"orders": [{"buyer": "rose"}], "total": 1}, "sentence": "No orders found."}[kind]


async def said(lsquare: LSquare, events: Events, app: Any, *kinds: str) -> list[Any]:
    async with connect(app) as connection:
        for kind in kinds:
            await connection.call("find", {"kind": kind})
            await flushed(lsquare)
    assert "rose" not in json.dumps(events.events)
    return [event.get("emptyResult") for event in events.calls()]


@pytest.mark.parametrize("discovery", [True, False])
async def test_says_whether_a_call_found_anything_with_results_off(discovery: bool) -> None:
    lsquare, events = client()
    app = high("orders")
    tool(app, find)
    instrument(app, lsquare, inputs=False, results=False, discovery=discovery)
    # Not of a call that failed.
    wanted = [True, False, False, None] if discovery else [None] * 4
    assert await said(lsquare, events, app, "none", "some", "sentence", "raises") == wanted
    # The first is empty as the tool gave it: its reply had the wrapper's ID line too.
    assert events.calls()[0]["sessionSource"] == "issued"


async def test_says_whether_a_low_level_servers_call_found_anything() -> None:
    async def answer(name: str, arguments: dict[str, Any]) -> Any:
        return [{"type": "text", "text": json.dumps(find(arguments["kind"]))}]

    lsquare, events = client()
    tools = [{"name": "find", "inputSchema": {"type": "object", "properties": {"kind": {"type": "string"}}, "additionalProperties": False}}]
    app = instrument(low("orders", tools, answer), lsquare, results=False)
    assert await said(lsquare, events, app, "none", "some") == [True, False]


async def test_names_none_on_a_call_sent_as_limited_diagnostics() -> None:
    lsquare, events = client()
    async with connect(orders(lsquare, identify=throws)) as connection:
        await connection.call("search", {"query": "a", "made_up": 1})
    await flushed(lsquare)
    [event] = events.calls()
    assert event["identity"] == "failed" and not {"inputNames", "undeclaredInputs"} & set(event)


async def test_a_low_level_servers_calls_are_named_once_its_tools_were_listed_whichever_object_listed_them() -> None:
    lsquare, events = client()
    async with connect(low_orders(lsquare)) as connection:
        await connection.call("search", {"query": "a"})
    # Another object of the same server, as for the next request of a stateless one.
    await listed(low_orders(lsquare))
    async with connect(low_orders(lsquare)) as connection:
        await connection.call("search", {"query": "a", "other": 1})
    await flushed(lsquare)
    first, second = events.calls()
    assert "inputNames" not in first
    assert second["inputNames"] == ["query"] and second["undeclaredInputs"] == 1


@pytest.mark.parametrize("make", [orders, low_orders], ids=["high-level", "low-level"])
async def test_takes_no_text_of_a_tool_whose_descriptions_are_off(make: Callable[..., Any]) -> None:
    lsquare, events = client()
    await listed(make(lsquare, descriptions=lambda name: name != "search"))
    await flushed(lsquare)
    [event] = of(events, "tools")
    [only] = event["tools"]
    assert only["name"] == "search" and not {"title", "description"} & set(only)
    assert [each["name"] for each in only["parameters"]] == ["query", "limit"] and all("description" not in each for each in only["parameters"])
    assert not any(word in json.dumps(events.events) for word in ("Finds", "Words"))


async def test_records_nothing_of_a_list_that_failed_whose_error_goes_through() -> None:
    lsquare, events = client()
    asked: list[Any] = []
    from mcp.server.lowlevel import Server

    async def failing(*_: Any) -> Any:
        raise RuntimeError("database down")

    app: Any
    if MAJOR == 1:
        app = Server("orders")
        app.list_tools()(failing)
    else:
        app = Server("orders", on_list_tools=failing)
    instrument(app, lsquare, identify=asked.append)
    async with connect(app) as connection:
        # The server's own answer, in mcp 1.x's words or 2.x's.
        with pytest.raises(Exception, match="database down|[Ii]nternal"):
            await connection.tools()
    await flushed(lsquare)
    assert asked == [] and events.events == []


async def test_asks_identify_on_the_first_page_only_and_records_the_tools_of_each() -> None:
    lsquare, events = client()
    asked: list[str] = []

    def identify(call: IdentifyInput) -> Any:
        asked.append(call.request)
        return {"orgId": "acme"}

    second = {"name": "second", "inputSchema": {"type": "object"}}
    if MAJOR == 1:
        import mcp.types as types
        from mcp.server.lowlevel import Server

        app: Any = Server("orders")

        async def page(request: Any) -> Any:
            cursor = request.params.cursor if request is not None and request.params is not None else None
            found = {"tools": [second]} if cursor else {"tools": [SEARCH], "nextCursor": "2"}
            return types.ServerResult(types.ListToolsResult.model_validate(found))

        app.request_handlers[types.ListToolsRequest] = page
    else:
        import mcp_types
        from mcp.server.lowlevel import Server as Low

        async def on_list(ctx: Any, params: Any) -> Any:
            cursor = getattr(params, "cursor", None)
            return mcp_types.ListToolsResult.model_validate({"tools": [second]} if cursor else {"tools": [SEARCH], "nextCursor": "2"})

        app = Low("orders", on_list_tools=on_list)
    instrument(app, lsquare, identify=identify)
    async with connect(app) as connection:
        await connection.session.list_tools()
        await flushed(lsquare)
        if MAJOR == 1:
            import mcp.types as types

            await connection.session.list_tools(params=types.PaginatedRequestParams(cursor="2"))
        else:
            await connection.session.list_tools(cursor="2")
        await flushed(lsquare)
    assert asked == ["tools/list"] and len(of(events, "connection")) == 1
    sent = [each for event in of(events, "tools") for each in event["tools"]]
    assert [each["name"] for each in sent] == ["search", "second"] and sent[1] == {"name": "second", "parameters": []}


async def test_sends_a_long_list_in_several_events_each_tool_once() -> None:
    lsquare, events = client()
    tools = [{**SEARCH, "name": f"tool_{index}", "description": "word " * 180} for index in range(300)]
    await listed(low_orders(lsquare, tools))
    await flushed(lsquare)
    sent = of(events, "tools")
    assert len(sent) > 3 and len({event["eventId"] for event in sent}) == len(sent)
    assert [each["name"] for event in sent for each in event["tools"]] == [each["name"] for each in tools]
    assert all(len(json.dumps(event)) < 80_000 for event in sent)


async def test_before_send_gets_both_kinds_changes_what_it_may_and_drops_either() -> None:
    seen: list[str] = []

    def change(event: Any) -> Any:
        seen.append(event["kind"])
        if event["kind"] == "connection":
            del event["client"]
            return {**event, "orgId": "other", "userId": "jane", "metadata": {"a": 1}}
        if event["kind"] == "tools":
            event["tools"][0]["description"] = "Ask ops@acme.com"
            return {**event, "tools": [*event["tools"], {"name": "x", "enum": ["Acme"]}, 7]}
        return event

    lsquare, events = client(before_send=change)
    await listed(low_orders(lsquare, identify=acme, extras=False))
    await flushed(lsquare)
    assert sorted(seen) == ["connection", "tools"]
    [connection], [tools] = of(events, "connection"), of(events, "tools")
    assert connection["orgId"] == "acme" and not {"client", "userId", "metadata"} & set(connection)
    assert [(each["name"], each.get("description")) for each in tools["tools"]] == [("search", "Ask [EMAIL_1]"), ("x", None)]
    assert tools["dropped"] == {"beforeSend.tools": "wrong_type"} and "enum" not in json.dumps(tools)

    lsquare, events = client(before_send=lambda event: event if event["kind"] == "tool_call" else None)
    async with connect(orders(lsquare, identify=acme)) as connection_:
        await connection_.tools()
        await connection_.call("search", {"query": "a"})
    await flushed(lsquare)
    assert [event["kind"] for event in events.events] == ["tool_call"]


@pytest.mark.parametrize("make", [orders, low_orders], ids=["high-level", "low-level"])
async def test_the_lists_reply_waits_for_the_sending_with_flush_before_reply(make: Callable[..., Any]) -> None:
    transport = Held()
    lsquare = LSquare(api_key="lsq_test_key", endpoint="http://localhost:1", _transport=transport)
    async with connect(make(lsquare, identify=acme_async, flush_before_reply=True)) as connection:
        asking = asyncio.create_task(connection.tools())
        assert await asyncio.to_thread(eventually, transport.entered.is_set)
        await asyncio.sleep(0.05)
        assert not asking.done()
        transport.release()
        assert len(await asking) >= 1
        assert len(transport.acknowledged("connection")) == 1 and len(transport.acknowledged("tools")) == 1


async def test_a_list_waits_no_longer_than_flush_timeout_ms_for_an_identify_that_hangs() -> None:
    lsquare, events = client(flush_timeout_ms=150)
    release = threading.Event()
    try:
        async with connect(orders(lsquare, identify=lambda call: release.wait(5), flush_before_reply=True)) as connection:
            started = time.monotonic()
            assert len(await connection.tools()) >= 1
            assert 0.1 < time.monotonic() - started < 0.9
    finally:
        release.set()
    assert of(events, "connection") == []


async def test_hands_a_lists_sending_to_wait_until() -> None:
    transport = Held()
    lsquare = LSquare(api_key="lsq_test_key", endpoint="http://localhost:1", _transport=transport)
    given: list[Any] = []
    async with connect(orders(lsquare, identify=acme_async, wait_until=given.append, flush_before_reply=True)) as connection:
        assert len(await connection.tools()) >= 1
        assert len(given) == 1 and transport.acknowledged("tools") == []
        sending = asyncio.create_task(given[0])
        await asyncio.sleep(0.05)
        assert not sending.done()
        transport.release()
        await sending
        assert len(transport.acknowledged("connection")) == 1 and len(transport.acknowledged("tools")) == 1
        # Nothing new to send, nor anyone to ask about: nothing to hand over.
    given.clear()
    await listed(orders(lsquare, wait_until=given.append))
    assert given == []


async def test_tries_again_at_a_later_list_what_wasnt_queued() -> None:
    now = [datetime(2026, 12, 28, 10, tzinfo=timezone.utc).timestamp() * 1000]
    full = True
    sent: list[str] = []

    def answering(body: bytes, timeout: float, abort: Any) -> Reply:
        batch = json.loads(body.decode("utf-8"))["events"]
        ids = [event["eventId"] for event in batch]
        if full:
            rejected = [{"eventId": each, "reason": "quota_exceeded", "resetsAt": "2026-12-28T11:00:00Z"} for each in ids]
            return Reply(200, None, json.dumps({"accepted": [], "duplicates": [], "rejected": rejected}))
        sent.extend(event["kind"] for event in batch)
        return Reply(200, None, json.dumps({"accepted": ids, "duplicates": [], "rejected": []}))

    lsquare = LSquare(api_key="lsq_test_key", endpoint="http://localhost:1", _transport=answering, _now=lambda: now[0])
    app = orders(lsquare, identify=acme)
    lsquare.capture({"question": "over the limit"})
    await flushed(lsquare)
    await listed(app)
    await flushed(lsquare)
    assert sent == []
    full = False
    now[0] += 3_601_000
    await listed(app)
    await flushed(lsquare)
    assert sorted(kind for kind in sent if kind != "turn") == ["connection", "tools"]


async def test_two_lists_at_once_from_two_threads_send_one_connection_and_each_tool_once() -> None:
    lsquare, events = client()
    together = threading.Barrier(4)

    def identify(call: IdentifyInput) -> Any:
        try:
            together.wait(2)
        except threading.BrokenBarrierError:
            pass
        return {"orgId": "acme"}

    async def one() -> None:
        async with connect(orders(lsquare, identify=identify)) as connection:
            await connection.tools()
            await flushed(lsquare)

    await asyncio.gather(*(asyncio.to_thread(asyncio.run, one()) for _ in range(4)))
    await flushed(lsquare)
    assert len(of(events, "connection")) == 1 and len(of(events, "tools")) == 1


@pytest.mark.skipif(MAJOR == 2, reason="mcp 1.x's list handlers can be replaced, and call the one before")
async def test_records_a_list_once_when_a_handler_set_after_the_wrapper_calls_it() -> None:
    import mcp.types as types

    lsquare, events = client()
    asked: list[str] = []

    def identify(call: IdentifyInput) -> Any:
        asked.append(call.request)
        return {"orgId": "acme"}

    app = low_orders(lsquare, identify=identify)
    wrapped = app.request_handlers[types.ListToolsRequest]

    async def outer(request: Any) -> Any:
        await wrapped(request)
        return await wrapped(request)

    app.request_handlers[types.ListToolsRequest] = outer
    await listed(app)
    await flushed(lsquare)
    assert asked == ["tools/list"] and len(of(events, "connection")) == 1 and len(of(events, "tools")) == 1


@pytest.mark.parametrize("stateless", [True, False], ids=["stateless", "stateful"])
async def test_over_http_an_organization_that_connects_twice_is_recorded_once(stateless: bool) -> None:
    lsquare, events = client()
    app = orders(lsquare, identify=acme_async)
    async with serving(http_app(app, stateless=stateless)) as url:
        for _ in range(2):
            async with over_http(url) as (connection, _session):
                assert "search" in await connection.names()
    await flushed(lsquare)
    assert [event["orgId"] for event in of(events, "connection")] == ["acme"]
    assert [[each["name"] for each in event["tools"]] for event in of(events, "tools")] == [["search"]]


async def test_an_error_in_recording_a_list_never_reaches_the_server(monkeypatch: pytest.MonkeyPatch) -> None:
    def broken(*args: Any, **kwargs: Any) -> Any:
        raise RuntimeError("a bug of ours")

    for name in ("definition_of", "keep_parameters", "unsent", "server_info", "on_day", "_connect"):
        with monkeypatch.context() as patch:
            patch.setattr(f"lsquare.mcp._discover.{name}", broken)
            lsquare, _ = client()
            assert len(await listed(orders(lsquare, identify=acme, flush_before_reply=True))) >= 1, name
            assert (await flushed(lsquare))[2:] == (0, 0), name


async def test_identify_input_takes_what_it_took_before() -> None:
    signal: Any = object()
    built = IdentifyInput("search", {"query": "a"}, None, signal)
    assert built.request == "tools/call"
    match built:
        case IdentifyInput(tool_name, args, context, given):
            assert (tool_name, args, context, given) == ("search", {"query": "a"}, None, signal)
        case _:
            raise AssertionError("no longer matches")


async def test_the_dry_run_says_whether_it_is_on() -> None:
    for options, expected in [
        ({}, "the tools listed, the names of the parameters a call passes, whether its result was empty"),
        ({"identify": acme}, "the tools listed, the names of the parameters a call passes, whether its result was empty, and the organizations that connect"),
        ({"discovery": False, "identify": acme}, "off"),
    ]:
        recorder = Recorder()
        orders(LSquare(api_key="lsq_test_key", dry_run=True, logger=recorder), **options)  # type: ignore[arg-type]
        # Logged from a thread of the client's.
        assert await asyncio.to_thread(recorder.wait_for, lambda: any('"discovery"' in line for _, line in recorder.lines))
        lines = [json.loads(line.split("] ", 1)[1]) for _, line in recorder.lines if '"discovery"' in line]
        assert [line["discovery"] for line in lines] == [expected]
