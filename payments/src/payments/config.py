"""Configuration from PAYMENTS_* environment variables, validated at startup."""

from functools import lru_cache
from typing import Literal, Self

from pydantic import Field, model_validator
from pydantic_settings import BaseSettings, SettingsConfigDict


class Settings(BaseSettings):
    model_config = SettingsConfigDict(env_prefix="PAYMENTS_", extra="ignore")

    # payments has no public API: only health endpoints, on loopback.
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

    relay_interval_s: float = Field(default=0.25, gt=0)
    drain_delay_s: float = Field(default=0, ge=0)
    log_level: str = "info"

    @model_validator(mode="after")
    def _pubsub_needs_a_project(self) -> Self:
        if self.bus == "pubsub" and not self.pubsub_project:
            raise ValueError("PAYMENTS_PUBSUB_PROJECT is required when PAYMENTS_BUS=pubsub")
        return self


@lru_cache
def settings() -> Settings:
    return Settings()  # pydantic-settings fills required fields from the environment
