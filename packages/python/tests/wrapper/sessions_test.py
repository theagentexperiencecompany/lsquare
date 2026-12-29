"""Whose session a call is in, end to end on each line: Codex's own conversation, the ID an agent
chose, or the one a result gave it, and what ties an agent's ID to an organization and a user.
Ported from "whose session a call is in" in packages/lsquare/test/mcp-extras.test.ts, with the same
expected values as every SDK's."""

from __future__ import annotations

import asyncio
import json
import re
import threading
from collections.abc import Callable
from typing import Any

import pytest

from lines import MAJOR, client, connect, high, low, needs_line, tool
from lsquare.mcp import _call, instrument

pytestmark = [needs_line, pytest.mark.anyio]
ID_LINE = re.compile(r"^Task ID: (ses_[A-Za-z0-9_-]{22})\. Send it as session_id")
SENT = "ses_AbCdEfGhIjKlMnOpQrStUv"
OTHER = "ses_ZyXwVuTsRqPoNmLkJiHgFe"
#: SENT as events carry it: with orgId "acme" and userId "u1", with that org alone, with that user alone.
ACME_U1 = "8ee446452074dd267f5e00245c99797f687e470fa55a7caf8d20f62f8cacd78d"
ACME = "835b29052fd58599f790dc3dc724b05490f0683dcbaa9ccbb00337a627751e7b"
USER_ACME = "8f72fbc94f7399d4d0029b5b7f32d2fbd26d9882be479a8b7130228303b64a2e"
CONVERSATION = "conversation-1"
#: Its SHA-256.
CONVERSATION_HASH = "413055e0cb3a7c6d79b6b446a98e0ad12eb7a7cf07aaef69d1969243566f6672"
#: Both eras of mcp 2.x; mcp 1.x has only the one before 2026-07-28.
eras = pytest.mark.parametrize("mode", ["legacy", "2026-07-28"] if MAJOR == 2 else [None])


@pytest.fixture
def anyio_backend() -> str:
    return "asyncio"


def search(query: str) -> str:
    return f"found {query}"


def issued(texts: list[str]) -> str | None:
    match = ID_LINE.match(texts[-1]) if texts else None
    return match.group(1) if match else None


def codex(conversation: Any, thread: Any = "thread-1") -> dict[str, Any]:
    """What Codex sends of itself with each call, cut to what matters here."""
    return {"x-codex-turn-metadata": {"session_id": conversation, "thread_id": thread, "model": "gpt-6.3-astra"}}


def sessions(events: Any) -> list[tuple[Any, Any]]:
    return [(event.get("sessionId"), event.get("sessionSource")) for event in events.calls()]


def by_query(events: Any, queries: str) -> list[dict[str, Any]]:
    """The events of the calls with these queries, in that order. With an identify, an event is built
    once that has answered, on a thread of its own: not always in the order the calls were made."""
    recorded = {event["input"]["query"]: event for event in events.calls()}
    assert len(events.calls()) == len(queries) and set(recorded) == set(queries)
    return [recorded[query] for query in queries]


async def test_keeps_calls_made_at_once_and_a_first_one_that_fails_in_the_session_the_agent_chose() -> None:
    lsquare, events = client()
    app = high()
    failures = ["timed out"]

    def count(n: int) -> str:
        if failures:
            raise RuntimeError(failures.pop())
        return f"counted {n}"

    tool(app, count)
    instrument(app, lsquare)
    async with connect(app) as connection:
        first = await connection.call("count", {"n": 1, "session_id": SENT})
        refused = await connection.call("count", {"n": "nan", "session_id": SENT})
        together = await asyncio.gather(*(connection.call("count", {"n": n, "session_id": SENT}) for n in (2, 3, 4)))
    await lsquare.aflush(timeout_ms=5_000)
    assert first.is_error and refused.is_error and sorted(reply.texts[0] for reply in together) == ["counted 2", "counted 3", "counted 4"]
    assert [issued(reply.texts) for reply in (first, refused, *together)] == [None] * 5
    assert [event.get("error", {}).get("category") for event in events.calls()] == ["thrown", "protocol", None, None, None]
    assert sessions(events) == [(SENT, "sent")] * 5


async def test_takes_an_id_a_few_characters_off_what_agents_are_asked_for_and_no_other() -> None:
    lsquare, events = client()
    app = high()
    tool(app, search)
    instrument(app, lsquare)
    good = ["ses_" + ("a1-_" * 16)[:length] for length in (16, 21, 24, 64)]
    bad = ["ses_" + "a" * 15, "ses_" + "a" * 65, "ses_" + "a" * 21 + "!", "a" * 26, "task-1", SENT + "\n"]
    async with connect(app) as connection:
        taken = [await connection.call("search", {"query": "a", "session_id": id}) for id in good]
        given = [await connection.call("search", {"query": "a", "session_id": id}) for id in bad]
    await lsquare.aflush(timeout_ms=5_000)
    assert [reply.texts for reply in taken] == [["found a"]] * 4
    ids = [issued(reply.texts) for reply in given]
    assert None not in ids
    assert sessions(events) == [*((id, "sent") for id in good), *((id, "issued") for id in ids)]


async def test_ties_an_agents_id_to_the_organization_and_the_user_since_two_agents_can_make_up_the_same_one() -> None:
    lsquare, events = client()
    app = high()
    tool(app, search)
    expected: list[tuple[Any, str]] = [
        ({"orgId": "acme", "userId": "u1"}, ACME_U1),
        ({"orgId": "acme"}, ACME),
        ({"userId": "acme"}, USER_ACME),
        # The same again: grouping needs the same value each time.
        ({"orgId": "acme", "userId": "u1"}, ACME_U1),
        # Nobody to tie it to: as it was sent.
        ({"orgId": ""}, SENT),
        (None, SENT),
    ]
    who: list[Any] = []
    instrument(app, lsquare, identify=lambda call: who[-1])
    async with connect(app) as connection:
        for given, _ in expected:
            who.append(given)
            await connection.call("search", {"query": "a", "session_id": SENT})
            await lsquare.aflush(timeout_ms=5_000)
    assert sessions(events) == [(recorded, "sent") for _, recorded in expected]


async def test_ties_an_id_it_gave_the_same_way_so_the_calls_that_send_it_back_stay_with_the_first() -> None:
    lsquare, events = client()
    app = high()
    tool(app, search)
    instrument(app, lsquare, identify=lambda call: {"orgId": "acme"})
    async with connect(app) as connection:
        id = issued((await connection.call("search", {"query": "a"})).texts)
        await connection.call("search", {"query": "b", "session_id": id})
    await lsquare.aflush(timeout_ms=5_000)
    one, two = by_query(events, "ab")
    assert id is not None and (one["sessionSource"], two["sessionSource"]) == ("issued", "sent")
    assert one["sessionId"] == two["sessionId"] and re.fullmatch(r"[0-9a-f]{64}", one["sessionId"])


def fails(call: Any) -> Any:
    raise RuntimeError("lookup failed")


def invalid(call: Any) -> Any:
    return {"orgId": 42}


RELEASED = threading.Event()


def late(call: Any) -> Any:
    RELEASED.wait(10)
    return {"orgId": "globex"}


@pytest.mark.parametrize("failing", [fails, invalid, late])
async def test_ties_it_to_identifys_answer_not_to_a_user_one_calls_capture_names_unless_identify_failed(failing: Callable[[Any], Any]) -> None:
    # The reply waits for the event, this long at most, and identify gets no longer than that.
    RELEASED.clear()
    lsquare, events = client(flush_timeout_ms=1_000, on_error=lambda error: None)
    app = high()

    def ask(query: str) -> str:
        lsquare.capture({"orgId": "acme", "userId": "u1", "question": query})
        return "ok"

    tool(app, search)
    tool(app, ask)
    answers: list[Callable[[Any], Any]] = [lambda call: {"orgId": "acme"}]
    instrument(app, lsquare, identify=lambda call: answers[-1](call), flush_before_reply=True)
    async with connect(app) as connection:
        await connection.call("search", {"query": "a", "session_id": SENT})
        await connection.call("ask", {"query": "b", "session_id": SENT})
        answers.append(failing)
        await connection.call("ask", {"query": "c", "session_id": SENT})
    await lsquare.aflush(timeout_ms=5_000)
    RELEASED.set()
    one, two, three = events.calls()
    assert (two["orgId"], two["userId"]) == (three["orgId"], three["userId"]) == ("acme", "u1")
    # The user a tool names for one call doesn't move it out of its session.
    assert one["sessionId"] == two["sessionId"] == ACME
    assert three["sessionId"] == ACME_U1 and three["sessionSource"] == "sent"


async def test_without_identify_captures_ids_never_change_the_session() -> None:
    lsquare, events = client()
    app = high()

    def ask(query: str) -> str:
        lsquare.capture({"orgId": "acme", "userId": "u1", "question": query})
        return "ok"

    tool(app, ask)
    instrument(app, lsquare)
    async with connect(app) as connection:
        await connection.call("ask", {"query": "a", "session_id": SENT})
    await lsquare.aflush(timeout_ms=5_000)
    assert events.calls()[0]["userId"] == "u1" and sessions(events) == [(SENT, "sent")]


@eras
async def test_groups_codexs_calls_by_its_own_conversation_id_whatever_its_agent_sends(mode: str | None) -> None:
    lsquare, events = client()
    app = high()
    seen: list[str] = []

    def echo(query: str) -> str:
        seen.append(query)
        return f"found {query}"

    def broken(query: str) -> str:
        raise ValueError("it broke")

    tool(app, echo)
    tool(app, broken)
    instrument(app, lsquare, identify=lambda call: {"orgId": "acme"})
    async with connect(app, mode=mode) as connection:
        replies = [
            await connection.call("echo", {"query": "a", "session_id": SENT}, codex(CONVERSATION)),
            # A follow-up, whose agent made up another ID, or sent none; and a subagent's call.
            await connection.call("echo", {"query": "b", "session_id": OTHER}, codex(CONVERSATION)),
            await connection.call("echo", {"query": "c"}, codex(CONVERSATION)),
            await connection.call("echo", {"query": "d", "session_id": SENT}, codex(CONVERSATION, "thread-2")),
            await connection.call("broken", {"query": "e"}, codex(CONVERSATION)),
        ]
        other = await connection.call("echo", {"query": "f", "session_id": SENT}, codex("conversation-2"))
    await lsquare.aflush(timeout_ms=5_000)
    assert [issued(reply.texts) for reply in (*replies, other)] == [None] * 6
    assert seen == ["a", "b", "c", "d", "f"]
    # The agent's ID is still taken out, and nothing else Codex sends is recorded.
    recorded = by_query(events, "abcdef")
    assert all(event["input"] == {"query": query} for event, query in zip(recorded, "abcdef"))
    # Never tied to the organization: the conversation is one app's own.
    assert [(event["sessionId"], event["sessionSource"]) for event in recorded[:5]] == [(CONVERSATION_HASH, "protocol")] * 5
    assert recorded[5]["sessionId"] not in (CONVERSATION_HASH, SENT, ACME) and recorded[5]["sessionSource"] == "protocol"
    written = json.dumps(events.events)
    assert not any(text in written for text in (CONVERSATION, "conversation-2", "thread-1", "gpt-6.3-astra", SENT, OTHER))
    if mode == "2026-07-28":
        assert {event["protocolVersion"] for event in recorded} == {mode}
    else:
        assert all(event["protocolVersion"] < "2026-07-28" for event in recorded)


@eras
async def test_leaves_what_isnt_codexs_conversation_id_alone(mode: str | None) -> None:
    lsquare, events = client()
    app = high()
    tool(app, search)
    instrument(app, lsquare)
    metas = [
        codex(""),
        codex(7),
        codex(None),
        codex([CONVERSATION]),
        codex("x" * 513),
        {"x-codex-turn-metadata": '{"session_id":"conversation-1"}'},
        {"x-codex-turn-metadata": [CONVERSATION]},
        {"x-codex-turn-metadata": None},
        {"session_id": CONVERSATION},
        {},
    ]
    async with connect(app, mode=mode) as connection:
        for meta in metas:
            await connection.call("search", {"query": "a", "session_id": SENT}, meta)
        # The longest an ID may be is taken.
        await connection.call("search", {"query": "a", "session_id": SENT}, codex("x" * 512))
    await lsquare.aflush(timeout_ms=5_000)
    assert sessions(events)[:-1] == [(SENT, "sent")] * len(metas)
    assert sessions(events)[-1][1] == "protocol"


async def test_groups_codexs_calls_on_a_low_level_server_only_with_sessions_on() -> None:
    async def call(name: str, arguments: dict[str, Any]) -> Any:
        return [{"type": "text", "text": f"ok {sorted(arguments)}"}]

    for extras, expected in ((None, (None, None)), ({"intent": True}, (None, None)), ({"sessions": True}, (CONVERSATION_HASH, "protocol"))):
        lsquare, events = client()
        server = low("plain", [{"name": "orders", "inputSchema": {"type": "object", "properties": {"id": {"type": "string"}}}}], call)
        instrument(server, lsquare, extras=extras)
        async with connect(server, mode="legacy") as connection:
            reply = await connection.call("orders", {"id": "1", "session_id": SENT}, codex(CONVERSATION))
        await lsquare.aflush(timeout_ms=5_000)
        assert reply.texts == ["ok ['id']" if extras == {"sessions": True} else "ok ['id', 'session_id']"]
        assert sessions(events) == [expected]


async def test_reads_no_conversation_id_with_sessions_off(monkeypatch: pytest.MonkeyPatch) -> None:
    read: list[Any] = []
    original = _call.app_conversation

    def spying(state: Any, dispatch: Any) -> Any:
        read.append(dispatch.tool_name)
        return original(state, dispatch)

    monkeypatch.setattr(_call, "app_conversation", spying)
    for extras, reads in ((False, []), ({"sessions": False}, []), (None, ["search"])):
        read.clear()
        lsquare, events = client()
        app = high()
        tool(app, search)
        instrument(app, lsquare, extras=extras)  # type: ignore[arg-type]
        async with connect(app) as connection:
            await connection.call("search", {"query": "a"}, codex(CONVERSATION))
        await lsquare.aflush(timeout_ms=5_000)
        assert read == reads
        assert sessions(events) == [(CONVERSATION_HASH, "protocol") if reads else (None, None)]
        assert (CONVERSATION_HASH in json.dumps(events.events)) is bool(reads)


async def test_a_cancelled_call_is_given_no_id_the_agent_would_never_see() -> None:
    import anyio

    lsquare, events = client()
    app = high()
    started = anyio.Event()

    async def slow(query: str) -> str:
        started.set()
        try:
            await anyio.sleep_forever()
        except anyio.get_cancelled_exc_class():
            pass
        return "cleaned up"

    tool(app, slow)
    instrument(app, lsquare)
    async with connect(app) as connection:
        async with anyio.create_task_group() as group:
            group.start_soon(connection.call, "slow", {"query": "a"})
            await started.wait()
            group.cancel_scope.cancel()
    await lsquare.aflush(timeout_ms=5_000)
    assert events.calls()[0]["error"]["category"] == "timeout" and sessions(events) == [(None, None)]
