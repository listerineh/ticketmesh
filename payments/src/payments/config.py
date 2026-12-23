"""Configuration from PAYMENTS_* environment variables, validated at startup."""

from functools import lru_cache
from typing import Literal, Self
from urllib.parse import urlsplit

from pydantic import Field, SecretStr, model_validator
from pydantic_settings import BaseSettings, SettingsConfigDict


class Settings(BaseSettings):
    model_config = SettingsConfigDict(env_prefix="PAYMENTS_", extra="ignore", hide_input_in_errors=True)

    # Health and the provider's webhook, on loopback: only the sidecar can reach it.
    host: str = "127.0.0.1"
    port: int = Field(default=8084, ge=1, le=65535)

    # postgresql+asyncpg://user:pass@host:5432/db
    database_url: str
    # The message bus: NATS JetStream locally, Pub/Sub on GCP (ADR 0009).
    bus: Literal["nats", "pubsub"] = "nats"
    nats_url: str = "nats://nats:4222"
    pubsub_project: str | None = None
    # host:port of the Pub/Sub emulator; unset on GCP.
    pubsub_emulator_host: str | None = None

    # The hosted payment page (C27, ADR 0016). Without a key there is none, and an
    # order that asks for it goes to the dead letters.
    stripe_api_url: str = "https://api.stripe.com"
    stripe_secret_key: SecretStr | None = None
    stripe_webhook_secret: SecretStr | None = None
    # Where the provider may send a buyer back: origins, separated by commas.
    return_origins: str = ""
    # tok_ok, tok_declined...: for ticketmesh's own tests, never for a deployment.
    allow_tokens: bool = False

    # Payments whose webhook may be lost (checker.py): how long one waits before we ask the
    # provider, and how often we ask. On GCP the scheduler's tick asks instead of a loop.
    check_after_s: float = Field(default=60, gt=0)
    check_interval_s: float = Field(default=30, gt=0)

    relay_interval_s: float = Field(default=0.25, gt=0)
    drain_delay_s: float = Field(default=0, ge=0)
    log_level: str = "info"

    @model_validator(mode="after")
    def _pubsub_needs_a_project(self) -> Self:
        if self.bus == "pubsub" and not self.pubsub_project:
            raise ValueError("PAYMENTS_PUBSUB_PROJECT is required when PAYMENTS_BUS=pubsub")
        return self

    @model_validator(mode="after")
    def _test_mode_only(self) -> Self:
        if self.stripe_secret_key is None:
            return self
        if not self.stripe_secret_key.get_secret_value().startswith(("sk_test_", "rk_test_")):
            raise ValueError("PAYMENTS_STRIPE_SECRET_KEY must be a test key: ticketmesh takes no real money")
        if self.stripe_webhook_secret is None or not self.stripe_webhook_secret.get_secret_value():
            raise ValueError("PAYMENTS_STRIPE_WEBHOOK_SECRET is required with PAYMENTS_STRIPE_SECRET_KEY")
        if not self.allowed_return_origins:
            raise ValueError("PAYMENTS_RETURN_ORIGINS is required with PAYMENTS_STRIPE_SECRET_KEY")
        for origin in self.allowed_return_origins:
            url = urlsplit(origin)
            local = url.hostname in ("localhost", "127.0.0.1")
            safe = url.scheme == "https" or (url.scheme == "http" and local)
            if not safe or f"{url.scheme}://{url.netloc}" != origin:
                raise ValueError(f"PAYMENTS_RETURN_ORIGINS: {origin} is not an https origin (http is for localhost)")
        return self

    @property
    def allowed_return_origins(self) -> frozenset[str]:
        return frozenset(o.strip() for o in self.return_origins.split(",") if o.strip())


@lru_cache
def settings() -> Settings:
    return Settings()  # pydantic-settings fills required fields from the environment
