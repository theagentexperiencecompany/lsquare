"""instrument()'s `errors`, on each line: whether a failed call's text is recorded, and what it
loses where the tool's inputs aren't (what is taken out is tests/error_text_test.py's)."""

from __future__ import annotations

import json
from typing import Any, cast

import pytest

from helpers import Recorder
from lines import FAST, LINE, MAJOR, QUOTES_ARGUMENTS, client, connect, high, low, needs_line, only, tool
from lsquare import LSquare
from lsquare.mcp import instrument

pytestmark = [needs_line, pytest.mark.anyio]
OFF = {"sessions": False, "intent": False, "missing_tools": False}
WHOLE = "No customer called Acme Ltd"
BLANKED = "No customer called [INPUT]"


@pytest.fixture
def anyio_backend() -> str:
    return "asyncio"


async def flush(lsquare: LSquare) -> None:
    await lsquare.aflush(timeout_ms=5_000)


def thrown(q: str) -> str:
    raise ValueError(f"No customer called {q}")


def other(q: str) -> str:
    raise ValueError(f"Sign in for {q}")


def fine(q: str) -> str:
    return f"3 orders for {q}"


def boom(x: int) -> str:
    raise ValueError("it broke")


async def returning(name: str, arguments: dict[str, Any]) -> Any:
    """A low-level handler's own isError result."""
    return {"content": [{"type": "text", "text": f"No customer called {arguments['q']}"}], "isError": True}


LISTED = [{"name": "returned", "inputSchema": {"type": "object"}}]


async def failures(arguments: dict[str, Any] | None = None, **options: Any) -> tuple[dict[str, Any], dict[str, Any]]:
    """The events of a raise on a high-level server, and of an isError result a handler returns."""
    found = []
    for name, server in (("thrown", high()), ("returned", low("plain", LISTED, returning))):
        lsquare, events = client()
        if name == "thrown":
            tool(server, thrown)
        instrument(server, lsquare, extras=OFF, **options)
        async with connect(server) as connection:
            reply = await connection.call(name, arguments or {"q": "Acme Ltd"})
        await flush(lsquare)
        # What the client gets doesn't change: the tool's text, or mcp 2.x's own for a raise.
        assert reply.is_error and "[INPUT]" not in reply.texts[0]
        assert "No customer called" in reply.texts[0] or (LINE == "mcp2" and name == "thrown")
        [event] = events.calls()
        assert event["status"] == "error"
        found.append(event)
    return found[0], found[1]


async def test_with_inputs_off_records_why_a_call_failed_without_what_it_quotes_of_the_arguments() -> None:
    for results in (False, True):
        raised, returned = await failures(inputs=False, results=results, errors=True)
        assert raised["error"] == {"message": BLANKED, "type": "ValueError", "category": "thrown"}
        assert returned["error"] == {"message": BLANKED, "category": "tool_error"}
        for event in (raised, returned):
            # An isError result has the text too: it's recorded only with inputs and results both on.
            assert "input" not in event and "result" not in event and "Acme" not in json.dumps(event)


async def test_with_only_results_off_records_the_text_whole_and_not_the_result() -> None:
    for event in await failures(results=False, errors=True):
        assert event["error"]["message"] == WHOLE
        assert event["input"] == {"q": "Acme Ltd"} and "result" not in event


async def test_with_both_on_records_all_as_without_the_option() -> None:
    for event in await failures(errors=True):
        assert event["error"]["message"] == WHOLE and "result" in event


async def test_off_records_none_of_the_text_even_with_inputs_and_results_on() -> None:
    raised, returned = await failures(errors=False)
    assert raised["error"] == {"type": "ValueError", "category": "thrown"}
    assert returned["error"] == {"category": "tool_error"}
    for event in (raised, returned):
        assert event["input"] == {"q": "Acme Ltd"} and "result" not in event


@pytest.mark.parametrize(("inputs", "results"), [(True, True), (False, True), (True, False), (False, False)])
async def test_none_changes_nothing(inputs: bool, results: bool) -> None:
    def content(event: dict[str, Any]) -> dict[str, Any]:
        return {key: value for key, value in event.items() if key not in ("eventId", "callId", "capturedAt", "durationMs")}

    left_out, given = await failures(inputs=inputs, results=results), await failures(inputs=inputs, results=results, errors=None)
    assert [content(event) for event in left_out] == [content(event) for event in given]
    for event in left_out:
        assert event["error"].get("message") == (WHOLE if inputs and results else None)
        assert ("result" in event) == (inputs and results)


async def test_a_refusal_by_the_sdks_validation_loses_the_argument_it_quotes() -> None:
    private = "pin 9876 my-private-note"
    # The redaction would take out all of pydantic's input_value.
    lsquare, events = client(redact=False)
    app = high()
    tool(app, boom)
    instrument(app, lsquare, extras=OFF, inputs=False, results=False, errors=True)
    async with connect(app) as connection:
        reply = await connection.call("boom", {"x": private})
    await flush(lsquare)
    assert reply.is_error and (private in reply.texts[0]) == QUOTES_ARGUMENTS
    [event] = events.calls()
    assert event["error"]["category"] == "protocol" and "valid integer" in event["error"]["message"]
    assert ("input_value='[INPUT]'" in event["error"]["message"]) == QUOTES_ARGUMENTS
    assert "9876" not in json.dumps(event)


# mcp 2.x answers params that don't validate with a sentence of its own; pydantic's text is never read.
@only("mcp2", "fastmcp4")
@pytest.mark.parametrize("inputs", [True, False])
async def test_params_that_dont_validate_record_the_message_the_client_got(inputs: bool) -> None:
    lsquare, events = client()
    app = low("plain", LISTED, returning)
    instrument(app, lsquare, inputs=inputs, results=False, errors=True)
    async with connect(app, "legacy") as connection:
        with pytest.raises(Exception, match="^Invalid request parameters$"):
            await connection.session.session._dispatcher.send_raw_request("tools/call", {"name": "returned", "arguments": "Acme Ltd"})
    await flush(lsquare)
    [event] = events.calls()
    assert event["error"] == {"message": "Invalid request parameters", "type": "ValidationError", "code": -32602, "category": "protocol"}


async def test_a_function_is_asked_once_a_call_and_only_true_turns_it_on() -> None:
    recorder = Recorder()
    lsquare, events = client(logger=recorder)
    app = high()
    for each in (thrown, other, fine, boom):
        tool(app, each)
    asked: list[str] = []

    async def later() -> bool:
        return True

    def errors(name: str) -> Any:
        asked.append(name)
        if name == "other":
            raise RuntimeError("no policy")
        return later() if name == "fine" else {"thrown": True, "boom": "yes"}[name]

    instrument(app, lsquare, extras=OFF, inputs=False, errors=cast(Any, errors))
    called: list[tuple[str, dict[str, Any]]] = [("thrown", {"q": "Acme Ltd"}), ("boom", {"x": 1}), ("other", {"q": "a"}), ("other", {"q": "a"}), ("fine", {"q": "a"})]
    async with connect(app) as connection:
        for name, arguments in called:
            await connection.call(name, arguments)
    await flush(lsquare)
    assert asked == [name for name, _ in called]
    first, *rest, last = events.calls()
    assert first["error"]["message"] == BLANKED
    assert all(event["error"] == {"type": "ValueError", "category": "thrown"} for event in rest)
    assert last["status"] == "completed" and "result" in last
    said = "[lsquare] The errors function raised or returned an awaitable: errors aren't recorded for the calls it answered that way."
    assert recorder.wait_for(lambda: [line for _, line in recorder.lines] == [said])


async def test_any_other_value_is_ignored_and_says_so_once() -> None:
    recorder = Recorder()
    lsquare, events = client(logger=recorder)
    for inputs in (True, False):
        app = high()
        tool(app, thrown)
        instrument(app, lsquare, extras=OFF, inputs=inputs, errors=cast(Any, "true"))
        async with connect(app) as connection:
            await connection.call("thrown", {"q": "Acme Ltd"})
    await flush(lsquare)
    assert [event["error"].get("message") for event in events.calls()] == [WHOLE, None]
    said = "[lsquare] errors is neither True, False nor a function: it is ignored."
    assert recorder.wait_for(lambda: [line for _, line in recorder.lines] == [said])


async def test_takes_out_what_the_call_was_sent_though_the_tool_changed_its_arguments() -> None:
    async def call(name: str, arguments: dict[str, Any]) -> Any:
        customer, cities = arguments["q"], arguments["filter"]["cities"]
        text = f"No customer called {customer} in {cities[0]}"
        cities.clear()
        arguments.clear()
        return {"content": [{"type": "text", "text": text}], "isError": True}

    lsquare, events = client()
    server = low("plain", LISTED, call)
    instrument(server, lsquare, inputs=False, results=False, errors=True)
    async with connect(server) as connection:
        reply = await connection.call("returned", {"q": "Acme Ltd", "filter": {"cities": ["Turin"]}})
    await flush(lsquare)
    assert reply.texts == ["No customer called Acme Ltd in Turin"]
    [event] = events.calls()
    assert event["error"] == {"message": "No customer called [INPUT] in [INPUT]", "category": "tool_error"}


async def test_the_original_never_reaches_before_send_a_log_or_on_error() -> None:
    recorder = Recorder()
    seen: list[str] = []

    def before_send(event: dict[str, Any], signal: Any) -> Any:
        seen.append(json.dumps(event))
        raise RuntimeError("hook")

    lsquare, events = client(before_send=before_send, logger=recorder, on_error=recorder.on_error)
    app = high()
    tool(app, thrown)
    instrument(app, lsquare, extras=OFF, inputs=False, errors=True)
    async with connect(app) as connection:
        await connection.call("thrown", {"q": "Acme Ltd"})
    await flush(lsquare)
    assert recorder.wait_for(lambda: recorder.codes() == ["hook_failed"])
    assert len(seen) == 1 and BLANKED in seen[0] and events.calls() == []
    assert "Acme" not in seen[0] + repr([recorder.lines, [str(error) for error in recorder.errors], recorder.events])


@pytest.mark.parametrize("broken", ["sent_values", "without_sent"])
async def test_records_no_text_when_what_it_quotes_cant_be_told(broken: str, monkeypatch: pytest.MonkeyPatch) -> None:
    from lsquare.mcp import _blanking

    def fails(*args: Any) -> Any:
        raise RuntimeError("wrapper bug")

    monkeypatch.setattr(_blanking, "join" if broken == "sent_values" else "joined_prefix", fails)
    for event in await failures(inputs=False, errors=True):
        assert "message" not in event["error"] and "category" in event["error"]


async def test_records_no_text_when_there_is_too_much_to_look_for() -> None:
    for event in await failures({"q": "Acme " * 20_001}, inputs=False, errors=True):
        assert "message" not in event["error"]


async def test_a_cancelled_calls_sentence_stays_whole() -> None:
    import anyio

    lsquare, events = client()
    app = high()
    started = anyio.Event()

    async def slow(q: str) -> str:
        started.set()
        await anyio.sleep_forever()
        return "never"

    tool(app, slow)
    instrument(app, lsquare, extras=OFF, inputs=False, results=False, errors=True)
    async with connect(app) as connection:
        async with anyio.create_task_group() as group:
            # A value the sentence has too: it's the wrapper's own, and quotes nothing.
            group.start_soon(connection.call, "slow", {"q": "request"})
            await started.wait()
            group.cancel_scope.cancel()
    await flush(lsquare)
    [event] = events.calls()
    assert event["error"] == {"message": "The request was cancelled before the tool finished.", "category": "timeout"}


async def test_limited_diagnostics_have_no_text() -> None:
    def identify(call: Any) -> Any:
        raise RuntimeError("no auth")

    for inputs in (True, False):
        for event in await failures(inputs=inputs, errors=True, identify=identify):
            assert event["identity"] == "failed" and event["error"] == {"category": event["error"]["category"]}
