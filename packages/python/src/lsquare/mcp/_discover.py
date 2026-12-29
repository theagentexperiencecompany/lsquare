"""What a `tools/list` says besides its reply, ported from `discover()` in
packages/lsquare/src/mcp/index.ts: the tools the server offers, and on the first page, that the
organization `identify` gives has connected. In the background: the reply never changes, and waits
for it only with `flush_before_reply`, as a call's does.
"""

from __future__ import annotations

import concurrent.futures
import contextlib
import time
import uuid
from collections.abc import Callable
from typing import Any

from .._jsjson import dumps
from .._client import Origin
from ._call import (
    IDENTIFY_WAIT_S,
    WAIT_UNTIL_S,
    Dispatch,
    IdentifyInput,
    Identifying,
    State,
    Waits,
    _done,
    _iso_now,
    check_identity,
    hand_over,
    handed,
    on_time,
    sent_by,
    server_info,
    server_name,
)
from ._catalog import definition_of, keep_parameters, on_day, unsent

#: The organizations a process remembers as recorded today. Past it, it starts over: their events
#: have the same IDs, so none counts twice.
MAX_CONNECTIONS = 10_000

#: In place of a call's ID where a list's sending is waited for: its events are given instead.
NO_CALL = ""

#: Queues an event of a list, by its kind. False when it isn't.
Queue = Callable[[Any, dict[str, Any]], bool]


def note_parameters(state: State, tools: Any) -> None:
    """Keeps the parameters' names of a page the SDK asked for itself, for the tools' calls: no app
    asked for it, so nothing else is recorded. Never raises."""
    try:
        if state.settings.discovery and isinstance(tools, list):
            keep_parameters(state.internal.discovery, server_name(state), tools)
    except Exception:
        pass


def discover(state: State, dispatch: Dispatch, tools: Any, first: bool) -> Waits | None:
    """Records what a page of a server's tools says, as its own handler gave it, before the extras
    change anything of it: the tools not sent yet today and, on the first page, the connection.
    Handed to `wait_until` where there is one. Returns what the reply may wait for (see
    `listing_sent`). Never awaits, nor raises."""
    try:
        internal, settings = state.internal, state.settings
        if not settings.discovery or not isinstance(tools, list) or internal.closed:
            return None
        context = dispatch.context
        # A tools/list handler set after the wrapper that calls it (middleware on mcp 1.x) runs it
        # again, on the same request: recorded once.
        if context is not None:
            if context in state.discovered:
                return None
            with contextlib.suppress(TypeError):  # one no weak reference can follow: recorded all the same
                state.discovered.add(context)
        reply_waits = settings.wait_until is None and settings.flush_before_reply
        listed = time.monotonic()
        reply_by = listed + internal.flush_timeout_ms / 1000
        origin = internal.origin()
        listing = str(uuid.uuid4())
        queued: list[Any] = []

        def queue(kind: Any, record: dict[str, Any]) -> bool:
            entry = internal.announce(kind, record, listing, origin)
            if entry is not None:
                queued.append(entry)
            return entry is not None

        head = {"capturedAt": _iso_now(), "server": server_info(state)}
        on_day(internal.discovery, head["capturedAt"][:10])
        keep_parameters(internal.discovery, server_name(state), tools)
        definitions = [found for tool in tools if (found := definition_of(tool, settings.descriptions)) is not None]
        unsent(internal.discovery, server_name(state), definitions, lambda group, digests: queue("tools", {**head, "tools": group, "digests": digests}))
        built: concurrent.futures.Future[None] = concurrent.futures.Future()
        # As a call's event does, it waits for identify as long as the reply does, a second at most.
        limit_s = internal.flush_timeout_ms / 1000 if reply_waits and internal.flush_timeout_ms > 0 else IDENTIFY_WAIT_S
        connecting = first and _connect(state, dispatch, head, listed + min(IDENTIFY_WAIT_S, limit_s), queue, built, listing, origin)
        if not connecting:
            _done(built)
            if not queued:
                return None
        waits = Waits(built, queued, reply_waits, reply_by, reply_by if reply_waits else listed + WAIT_UNTIL_S)
        if settings.wait_until is not None:
            hand_over(settings.wait_until, handed(internal, NO_CALL, waits))
        return waits
    except Exception:
        # Unrecorded: the list goes back as it is.
        return None


async def listing_sent(state: State, waits: Waits | None) -> None:
    """With `flush_before_reply`, waits for a list's events to be sent, as a call's reply does."""
    if waits is not None and waits.reply_waits:
        await sent_by(state.internal, NO_CALL, waits.built, waits.reply_by, waits.turns)


def _connect(
    state: State,
    dispatch: Dispatch,
    head: dict[str, Any],
    deadline: float,
    queue: Queue,
    built: concurrent.futures.Future[None],
    listing: str,
    origin: Origin,
) -> bool:
    """Asks `identify` which organization the list is for, and queues its connection, unless this
    process has today; `built` is done once that is settled. A list takes at most half of the hook
    limit, so calls always have theirs. What it learns of the ID fields stays out of what the client
    knows of a call's (see `Internal.identified`), which has arguments to find them in. False when
    identify isn't asked."""
    internal, hook = state.internal, state.settings.identify
    if hook is None or internal.identifying["active"] * 2 >= internal.max_concurrent_hooks:
        return False
    # Read now: a reconnect while identify runs doesn't change them.
    record = {**head, "client": dispatch.client(), "protocolVersion": dispatch.version()}
    server, context = server_name(state), dispatch.context
    run = internal.identify(hook, lambda signal: IdentifyInput("", {}, context, signal, "tools/list"), origin)
    if run is None:
        return False
    identify = Identifying(started=True, run=run, deadline=deadline)

    def conclude() -> None:
        try:
            ok, ids, _, why = check_identity(internal, run.future) if on_time(identify) else (False, {}, None, "took longer than its deadline")
            if internal.closed:
                return
            org_id = ids.get("orgId")
            if org_id is None:
                internal.warn_once(
                    "connection-unidentified",
                    f"[lsquare] identify {'gave no orgId' if ok else why} for a tools/list, which has no tool name or arguments: "
                    "an organization that connects isn't recorded until its first call.",
                )
                return
            discovery, key = internal.discovery, dumps([org_id, server])
            with discovery.lock:
                # One that answered past midnight is of the day before, which may be recorded no
                # longer: queued all the same.
                today = discovery.day == record["capturedAt"][:10]
                if today and key in discovery.connections:
                    return
                if queue("connection", {**record, "orgId": org_id}) and today:
                    if len(discovery.connections) >= MAX_CONNECTIONS:
                        discovery.connections.clear()
                    discovery.connections.add(key)
        except Exception:
            # Unrecorded: nothing waits on it but the flushes, which then go on.
            pass
        finally:
            _done(built)

    #: What identify's settling runs, until `built` is done: its future keeps its callbacks for as
    #: long as it runs, past its deadline perhaps, and they mustn't keep the request (see `_call.hand_off`).
    on_settled = [conclude]

    def settled(_: Any) -> None:
        for fn in list(on_settled):
            fn()

    def at_deadline() -> None:
        # One that settled in time is being concluded where it did.
        if not on_time(identify):
            conclude()
            run.abort()

    # Tracked before anything can conclude it, so the event it queues is this list's. shutdown()
    # ends it still waiting, with nothing to report.
    internal.track(listing, built, origin, lambda: _done(built), listing=True)
    cancel = internal.timer(deadline - time.monotonic(), at_deadline)

    def over(_: Any) -> None:
        cancel()
        on_settled.clear()

    built.add_done_callback(over)
    run.future.add_done_callback(settled)
    return True
