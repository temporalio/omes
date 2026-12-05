from __future__ import annotations

import json
from dataclasses import dataclass, field
from typing import Any

from temporalio.converter import value_to_type


@dataclass(frozen=True)
class ActivitySpec:
    """Settings for one traffic_activity call. Durations are unscaled milliseconds."""

    duration_ms: int = 0
    input_bytes: int = 0
    output_bytes: int = 0
    fail_attempts: int = 0
    fail_mode: str = ""
    fail_after_ms: int = 0
    heartbeat_interval_ms: int = 0
    start_to_close_ms: int = 0
    schedule_to_close_ms: int = 0
    heartbeat_timeout_ms: int = 0
    retry_initial_ms: int = 0
    retry_backoff: float = 0
    retry_max_interval_ms: int = 0
    retry_max_attempts: int = 0


@dataclass(frozen=True)
class ExternalEntry:
    offset_ms: int = 0
    kind: str = ""
    name: str = ""
    bytes: int = 0


@dataclass(frozen=True)
class Profile:
    type: str = ""
    variant: str = ""
    span_ms: int = 0
    input_bytes: int = 0
    run_timeout_ms: int = 0
    external: list[ExternalEntry] = field(default_factory=list)
    params: dict[str, Any] = field(default_factory=dict)


@dataclass(frozen=True)
class ProjectConfig:
    source: str = ""
    mode: str = ""
    seed: int = 0
    time_scale: float = 0
    records_path: str = ""
    schedule: list[str] = field(default_factory=list)
    # Opt in to speculative activities and timers; workers also need TRAFFICPROFILE_WFT_LEASE.
    speculative: bool = False
    # With speculative: only waits up to this long (scaled ms) are speculative; 0 = no limit.
    speculative_max_ms: int = 0
    profiles: dict[str, Profile] = field(default_factory=dict)


def parse_profile(data: str | bytes) -> Profile:
    return value_to_type(Profile, json.loads(data))


def parse_config(data: str | bytes) -> ProjectConfig:
    """Parse the Go project config and validate the profiles used by its schedule."""
    from .app import registrations

    try:
        config: ProjectConfig = value_to_type(ProjectConfig, json.loads(data))
    except (ValueError, TypeError) as error:
        raise ValueError(f"parse config: {error}") from error

    if not config.time_scale > 0:
        raise ValueError(f"time_scale must be > 0, got {config.time_scale}")
    if not config.records_path:
        raise ValueError("records_path is required")
    if not config.schedule:
        raise ValueError("schedule is empty")

    known = {name for name, _ in registrations}
    for key in config.schedule:
        profile = config.profiles.get(key)
        if profile is None:
            raise ValueError(f"schedule key {key!r} has no profile")
        if profile.type not in known:
            raise ValueError(
                f"profile {key!r}: workflow type {profile.type!r} is not registered"
            )
        for entry in profile.external:
            if entry.kind not in ("signal", "update", "signal_with_start"):
                raise ValueError(
                    f"profile {key!r}: unknown external kind {entry.kind!r}"
                )
            if entry.kind == "signal_with_start" and entry.offset_ms != 0:
                raise ValueError(
                    f"profile {key!r}: signal_with_start must have offset_ms 0"
                )
    return config
