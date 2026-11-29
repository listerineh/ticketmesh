"""Google Cloud Pub/Sub transport, used on GCP instead of NATS.

Locally and in Compose the service talks NATS JetStream (consumer.py,
outbox.JetStreamPublisher). On Cloud Run, which scales to zero, nothing may
run in the background, so:

- the outbox relay publishes to Pub/Sub over its REST API (one topic per
  stream: the subject's first token; the subject travels as an attribute);
- Pub/Sub *pushes* each message to POST /internal/pubsub/<subscription>,
  which wakes the service, runs the same processor and answers:
    204 processed (ack)   503 transient (Pub/Sub retries with backoff)
    422 poison (retried, then parked by the subscription's dead-letter policy);
- Cloud Scheduler calls POST /internal/tick for periodic work.

Both routes are guarded by the sidecar's "google" rule: only Google-signed
OIDC tokens of the push / scheduler service accounts reach them, and the
sidecar sets X-User-Id to google:<account>.
"""

import base64
import binascii
import json
import time
from collections.abc import Awaitable, Callable, Mapping
from dataclasses import dataclass
from typing import Any, Protocol

import httpx
import structlog
from fastapi import APIRouter, Header, Request, Response
from fastapi.responses import JSONResponse
from opentelemetry import propagate, trace
from opentelemetry.trace import SpanKind

log = structlog.get_logger("pubsub")
tracer = trace.get_tracer("pubsub")

METADATA_TOKEN_URL = "http://metadata.google.internal/computeMetadata/v1/instance/service-accounts/default/token"  # noqa: S105 - a URL, not a secret
PUBSUB_API = "https://pubsub.googleapis.com"

# Outcome (a StrEnum whose values are ack / retry / poison) -> HTTP status.
STATUS = {"ack": 204, "retry": 503, "poison": 422}


class MetadataToken:
    """An OAuth access token for the service's own account, from the Cloud
    Run metadata server, cached until shortly before it expires."""

    def __init__(
        self, http: httpx.AsyncClient, url: str = METADATA_TOKEN_URL, clock: Callable[[], float] = time.monotonic
    ) -> None:
        self._http, self._url, self._clock = http, url, clock
        self._token = ""
        self._expires = 0.0

    async def get(self) -> str:
        if self._token and self._clock() < self._expires - 60:
            return self._token
        resp = await self._http.get(self._url, headers={"Metadata-Flavor": "Google"}, timeout=5)
        resp.raise_for_status()
        body = resp.json()
        self._token, self._expires = body["access_token"], self._clock() + float(body["expires_in"])
        return self._token


class PubSubPublisher:
    """outbox.Publisher over Pub/Sub's REST API (no client library: it would
    pull in a gRPC stack for one POST)."""

    def __init__(
        self,
        http: httpx.AsyncClient,
        project: str,
        *,
        emulator_host: str | None = None,
        token: Callable[[], Awaitable[str]] | None = None,
    ) -> None:
        self._http, self._project = http, project
        self._base = f"http://{emulator_host}" if emulator_host else PUBSUB_API
        self._token = None if emulator_host else (token or MetadataToken(http).get)

    async def publish(self, subject: str, payload: bytes, *, msg_id: str, headers: dict[str, str]) -> None:
        topic = subject.split(".", 1)[0]
        # Trace context and the outbox id ride as attributes; consumers
        # deduplicate on the CloudEvents id inside the payload (inbox).
        attributes = {k.lower(): v for k, v in headers.items()}
        attributes.update(subject=subject, outbox_id=msg_id)
        auth = {"Authorization": f"Bearer {await self._token()}"} if self._token else {}
        resp = await self._http.post(
            f"{self._base}/v1/projects/{self._project}/topics/{topic}:publish",
            json={"messages": [{"data": base64.b64encode(payload).decode(), "attributes": attributes}]},
            headers=auth,
            timeout=10,
        )
        resp.raise_for_status()


@dataclass(frozen=True)
class Pushed:
    subject: str
    data: bytes
    attempt: int
    message_id: str
    attributes: dict[str, str]


class BadPushError(ValueError):
    pass


def parse_push(body: Any) -> Pushed:
    """Reads Pub/Sub's push envelope:
    {"message": {"data": b64, "attributes": {...}, "messageId": ...},
     "subscription": "projects/p/subscriptions/s", "deliveryAttempt": 2}"""
    try:
        msg = body["message"]
        attributes = {str(k): str(v) for k, v in (msg.get("attributes") or {}).items()}
        data = base64.b64decode(msg.get("data") or "", validate=True)
        subject = attributes["subject"]
    except (KeyError, TypeError, AttributeError, binascii.Error) as e:
        raise BadPushError(f"not a Pub/Sub push envelope: {e}") from e
    # deliveryAttempt is present when the subscription has a dead-letter policy.
    attempt = body.get("deliveryAttempt") or 1
    return Pushed(subject, data, int(attempt), str(msg.get("messageId", "")), attributes)


class Result(Protocol):
    @property
    def outcome(self) -> str: ...
    @property
    def message_id(self) -> str: ...
    @property
    def duplicate(self) -> bool: ...


Process = Callable[..., Awaitable[Any]]  # (subject, data, *, attempt) -> Result


def _is_google(x_user_id: str | None) -> bool:
    return bool(x_user_id and x_user_id.startswith("google:"))


def router(
    process: Process,
    *,
    tick: Callable[[], Awaitable[Mapping[str, int]]],
    after_ack: Callable[[], Awaitable[Any]] | None = None,
) -> APIRouter:
    r = APIRouter()

    @r.post("/internal/pubsub/{subscription}")
    async def push(subscription: str, request: Request, x_user_id: str | None = Header(default=None)) -> Response:
        if not _is_google(x_user_id):
            return JSONResponse({"error": {"code": "unauthorized", "message": "push only"}}, status_code=401)
        try:
            pushed = parse_push(json.loads(await request.body()))
        except (BadPushError, ValueError) as e:
            log.error("bad push", subscription=subscription, err=str(e))
            return Response(status_code=422)
        parent = propagate.extract(pushed.attributes)
        with tracer.start_as_current_span(
            f"{pushed.subject} process",
            context=parent,
            kind=SpanKind.CONSUMER,
            attributes={
                "messaging.system": "gcp_pubsub",
                "messaging.destination.name": pushed.subject,
                "messaging.gcp_pubsub.delivery_attempt": pushed.attempt,
                "ticketmesh.subscription": subscription,
            },
        ) as span:
            res = await process(pushed.subject, pushed.data, attempt=pushed.attempt)
            outcome = str(res.outcome)
            span.set_attribute("ticketmesh.outcome", outcome)
            fields = {"subscription": subscription, "message_id": res.message_id, "attempt": pushed.attempt}
            if outcome == "ack":
                log.info("duplicate delivery ignored" if res.duplicate else "message processed", **fields)
                if after_ack is not None and not res.duplicate:
                    try:
                        await after_ack()  # publish what we just wrote, before the instance sleeps
                    except Exception:
                        # The effect is committed; the outbox row waits for the next tick.
                        log.exception("outbox drain after push failed", **fields)
            elif outcome == "retry":
                log.warning("transient failure, Pub/Sub will retry", err=str(getattr(res, "err", "")), **fields)
            else:
                log.error(
                    "poison message, the dead-letter policy will park it", err=str(getattr(res, "err", "")), **fields
                )
            return Response(status_code=STATUS.get(outcome, 503))

    @r.post("/internal/tick")
    async def run_tick(x_user_id: str | None = Header(default=None)) -> Response:
        if not _is_google(x_user_id):
            return JSONResponse({"error": {"code": "unauthorized", "message": "scheduler only"}}, status_code=401)
        done = dict(await tick())
        log.info("tick", **done)
        return JSONResponse(done)

    return r


async def drain(run_once: Callable[[], Awaitable[int]], *, max_passes: int = 20) -> int:
    """Publishes pending outbox rows now (scale-to-zero has no relay loop)."""
    total = 0
    for _ in range(max_passes):
        n = await run_once()
        total += n
        if n == 0:
            break
    return total
