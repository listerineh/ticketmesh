"""The Pub/Sub transport without Google: requests are captured with httpx's
MockTransport, pushes are sent to the FastAPI router in-process."""

import base64
import json
from dataclasses import dataclass
from typing import Any

import httpx
import pytest
from fastapi import FastAPI

from orders import pubsub

GOOGLE = {"X-User-Id": "google:pubsub-push@p.iam.gserviceaccount.com"}


def push_body(
    subject: str = "orders.order.placed", data: bytes = b'{"id":"1"}', attempt: int | None = 2
) -> dict[str, Any]:
    body: dict[str, Any] = {
        "message": {
            "data": base64.b64encode(data).decode(),
            "attributes": {
                "subject": subject,
                "traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01",
            },
            "messageId": "123",
        },
        "subscription": "projects/p/subscriptions/payments-charges",
    }
    if attempt is not None:
        body["deliveryAttempt"] = attempt
    return body


def test_parse_push() -> None:
    p = pubsub.parse_push(push_body())
    assert (p.subject, p.data, p.attempt, p.message_id) == ("orders.order.placed", b'{"id":"1"}', 2, "123")
    assert pubsub.parse_push(push_body(attempt=None)).attempt == 1, "no dead-letter policy: first attempt"
    for bad in [{}, {"message": {}}, {"message": {"data": "!!!", "attributes": {"subject": "x"}}}, {"message": "x"}]:
        with pytest.raises(pubsub.BadPushError):
            pubsub.parse_push(bad)


async def test_publisher_uses_the_rest_api_with_the_metadata_token() -> None:
    seen: list[httpx.Request] = []

    def handler(req: httpx.Request) -> httpx.Response:
        seen.append(req)
        if req.url.host == "metadata.google.internal":
            assert req.headers["Metadata-Flavor"] == "Google"
            return httpx.Response(200, json={"access_token": "tok-1", "expires_in": 3600})
        return httpx.Response(200, json={"messageIds": ["1"]})

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
        pub = pubsub.PubSubPublisher(http, "ticketmesh-prod")
        for _ in range(2):
            await pub.publish("payments.payment.succeeded", b"{}", msg_id="m-1", headers={"traceparent": "00-x"})

    publishes = [r for r in seen if r.url.host == "pubsub.googleapis.com"]
    assert len([r for r in seen if r.url.host == "metadata.google.internal"]) == 1, "the token is cached"
    assert len(publishes) == 2
    req = publishes[0]
    assert req.url.path == "/v1/projects/ticketmesh-prod/topics/payments:publish"
    assert req.headers["Authorization"] == "Bearer tok-1"
    msg = json.loads(req.content)["messages"][0]
    assert base64.b64decode(msg["data"]) == b"{}"
    assert msg["attributes"] == {"subject": "payments.payment.succeeded", "outbox_id": "m-1", "traceparent": "00-x"}


async def test_publisher_talks_to_the_emulator_without_auth() -> None:
    seen: list[httpx.Request] = []

    def handler(req: httpx.Request) -> httpx.Response:
        seen.append(req)
        return httpx.Response(200, json={"messageIds": ["1"]})

    async with httpx.AsyncClient(transport=httpx.MockTransport(handler)) as http:
        await pubsub.PubSubPublisher(http, "local", emulator_host="pubsub:8085").publish(
            "payments.payment.failed", b"{}", msg_id="m", headers={}
        )
    [req] = seen
    assert str(req.url) == "http://pubsub:8085/v1/projects/local/topics/payments:publish"
    assert "Authorization" not in req.headers


async def test_publish_failure_raises_so_the_row_stays_in_the_outbox() -> None:
    async with httpx.AsyncClient(transport=httpx.MockTransport(lambda _: httpx.Response(503))) as http:
        with pytest.raises(httpx.HTTPStatusError):
            await pubsub.PubSubPublisher(http, "p", emulator_host="e:1").publish(
                "payments.x", b"", msg_id="m", headers={}
            )


@dataclass
class Res:
    outcome: str
    message_id: str = "m-1"
    duplicate: bool = False


def app_with(outcome: str, *, duplicate: bool = False, drain_fails: bool = False) -> tuple[FastAPI, dict[str, Any]]:
    calls: dict[str, Any] = {"processed": [], "drained": 0, "ticks": 0}

    async def process(subject: str, data: bytes, *, attempt: int = 1) -> Res:
        calls["processed"].append((subject, data, attempt))
        return Res(outcome, duplicate=duplicate)

    async def drain() -> int:
        calls["drained"] += 1
        if drain_fails:
            raise ConnectionError("pubsub down")
        return 1

    async def tick() -> dict[str, int]:
        calls["ticks"] += 1
        return {"published": 3}

    app = FastAPI()
    app.include_router(pubsub.router(process, tick=tick, after_ack=drain))
    return app, calls


async def post(app: FastAPI, path: str, body: Any, headers: dict[str, str] | None = None) -> httpx.Response:
    async with httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url="http://p") as c:
        return await c.post(path, content=json.dumps(body), headers=headers or {})


@pytest.mark.parametrize(("outcome", "status"), [("ack", 204), ("retry", 503), ("poison", 422)])
async def test_push_outcomes_map_to_what_pubsub_understands(outcome: str, status: int) -> None:
    app, calls = app_with(outcome)
    r = await post(app, "/internal/pubsub/payments-charges", push_body(), GOOGLE)
    assert r.status_code == status
    assert calls["processed"] == [("orders.order.placed", b'{"id":"1"}', 2)]
    assert calls["drained"] == (1 if outcome == "ack" else 0), "only a processed message drains the outbox"


async def test_push_is_for_google_only_and_must_be_an_envelope() -> None:
    app, calls = app_with("ack")
    assert (await post(app, "/internal/pubsub/x", push_body())).status_code == 401
    assert (await post(app, "/internal/pubsub/x", push_body(), {"X-User-Id": "user-42"})).status_code == 401
    assert (await post(app, "/internal/pubsub/x", {"nope": 1}, GOOGLE)).status_code == 422
    assert calls["processed"] == []


async def test_duplicates_do_not_drain_and_a_failed_drain_still_acks() -> None:
    app, calls = app_with("ack", duplicate=True)
    assert (await post(app, "/internal/pubsub/x", push_body(), GOOGLE)).status_code == 204
    assert calls["drained"] == 0

    app, calls = app_with("ack", drain_fails=True)
    assert (await post(app, "/internal/pubsub/x", push_body(), GOOGLE)).status_code == 204, "the effect is committed"


async def test_tick() -> None:
    app, calls = app_with("ack")
    assert (await post(app, "/internal/tick", {})).status_code == 401
    r = await post(app, "/internal/tick", {}, GOOGLE)
    assert r.status_code == 200 and r.json() == {"published": 3} and calls["ticks"] == 1


async def test_drain_stops_when_the_outbox_is_empty() -> None:
    batches = [3, 2, 0, 5]

    async def run_once() -> int:
        return batches.pop(0)

    assert await pubsub.drain(run_once) == 5 and batches == [5]


def test_pubsub_mode_needs_a_project() -> None:
    from pydantic import ValidationError

    from orders.config import Settings

    with pytest.raises(ValidationError, match="ORDERS_PUBSUB_PROJECT"):
        Settings(database_url="postgresql+asyncpg://x", client_secret="s", bus="pubsub")
    assert (
        Settings(database_url="postgresql+asyncpg://x", client_secret="s", bus="pubsub", pubsub_project="p").bus
        == "pubsub"
    )
    assert Settings(database_url="postgresql+asyncpg://x", client_secret="s").bus == "nats", (
        "local default is unchanged"
    )
