from __future__ import annotations

import logging
import os
from collections.abc import Awaitable, Callable, Sequence
from dataclasses import dataclass, replace
from datetime import timedelta
from typing import Any

from temporalio.client import (
    Client,
    Interceptor,
    OutboundInterceptor,
    StartWorkflowInput,
    WorkflowHandle,
)
from temporalio.common import (
    SearchAttributeKey,
    SearchAttributePair,
    SearchAttributes,
    TypedSearchAttributes,
)
from temporalio.runtime import (
    LoggingConfig,
    PrometheusConfig,
    Runtime,
    TelemetryConfig,
    TelemetryFilter,
)
from temporalio.service import RPCError, RPCStatusCode, TLSConfig

_EXECUTION_ID_KEY = SearchAttributeKey.for_keyword("OmesExecutionID")


class ExecutionIDInterceptor(Interceptor):
    def __init__(self, execution_id: str, logger: logging.Logger) -> None:
        self._execution_id = execution_id
        self._logger = logger

    def intercept_client(self, next: OutboundInterceptor) -> OutboundInterceptor:
        return _ExecutionIDOutbound(next, self._execution_id, self._logger)


class _ExecutionIDOutbound(OutboundInterceptor):
    def __init__(
        self, next: OutboundInterceptor, execution_id: str, logger: logging.Logger
    ) -> None:
        super().__init__(next)
        self._execution_id = execution_id
        self._logger = logger
        self._disabled = False

    async def start_workflow(
        self, input: StartWorkflowInput
    ) -> WorkflowHandle[Any, Any]:
        if self._disabled:
            return await self.next.start_workflow(input)

        attributes = input.search_attributes
        tagged: TypedSearchAttributes | SearchAttributes
        if attributes is None or isinstance(attributes, TypedSearchAttributes):
            typed = attributes or TypedSearchAttributes.empty
            if _EXECUTION_ID_KEY in typed:
                return await self.next.start_workflow(input)
            tagged = typed.updated(
                SearchAttributePair(_EXECUTION_ID_KEY, self._execution_id)
            )
        else:
            if _EXECUTION_ID_KEY.name in attributes:
                return await self.next.start_workflow(input)
            tagged = {**attributes, _EXECUTION_ID_KEY.name: [self._execution_id]}

        try:
            return await self.next.start_workflow(
                replace(input, search_attributes=tagged)
            )
        except RPCError as error:
            if (
                error.status != RPCStatusCode.INVALID_ARGUMENT
                or _EXECUTION_ID_KEY.name not in error.message
            ):
                raise
            if not self._disabled:
                self._disabled = True
                self._logger.warning(
                    "Namespace rejected search attribute %s; starting workflows without it: %s",
                    _EXECUTION_ID_KEY.name,
                    error,
                )
            # The server rejected the tagged request before starting the workflow.
            return await self.next.start_workflow(input)


def _build_tls_config(
    *,
    tls: bool,
    tls_cert_path: str,
    tls_key_path: str,
    tls_server_name: str | None = None,
    disable_host_verification: bool = False,
) -> TLSConfig | None:
    if disable_host_verification:
        logging.getLogger(__name__).warning(
            "disable_host_verification is not supported by the Python SDK; ignoring"
        )
    if tls_cert_path:
        if not tls_key_path:
            raise ValueError("Client cert specified, but not client key!")
        with open(tls_cert_path, "rb") as cert_file:
            client_cert = cert_file.read()
        with open(tls_key_path, "rb") as key_file:
            client_key = key_file.read()
        return TLSConfig(
            client_cert=client_cert,
            client_private_key=client_key,
            domain=tls_server_name,
        )
    if tls_key_path:
        raise ValueError("Client key specified, but not client cert!")
    if tls:
        return TLSConfig(domain=tls_server_name)
    return None


def _build_api_key(auth_header: str) -> str | None:
    return auth_header.removeprefix("Bearer ") if auth_header else None


def _build_runtime(prom_listen_address: str | None) -> Runtime:
    prometheus = (
        PrometheusConfig(bind_address=prom_listen_address, durations_as_seconds=True)
        if prom_listen_address
        else None
    )
    return Runtime(
        telemetry=TelemetryConfig(
            metrics=prometheus,
            logging=LoggingConfig(
                filter=TelemetryFilter(
                    core_level=os.getenv("TEMPORAL_CORE_LOG_LEVEL", "INFO"),
                    other_level="WARN",
                )
            ),
        ),
        **_heartbeat_kwargs(),
    )


def _heartbeat_kwargs() -> dict[str, timedelta]:
    # Workflow Task leases need worker heartbeats well inside the task timeout (SDK default 60 s).
    seconds = os.getenv("OMES_WORKER_HEARTBEAT_INTERVAL_S")
    if not seconds:
        return {}
    return {"worker_heartbeat_interval": timedelta(seconds=float(seconds))}


@dataclass(frozen=True)
class ClientConfig:
    target_host: str
    namespace: str
    api_key: str | None
    tls: TLSConfig | None
    runtime: Runtime
    # Custom factories should forward these to the Temporal client.
    interceptors: Sequence[Interceptor] = ()


ClientFactory = Callable[[ClientConfig], Awaitable[Client]]


async def default_client_factory(config: ClientConfig) -> Client:
    return await Client.connect(
        target_host=config.target_host,
        namespace=config.namespace,
        api_key=config.api_key,
        tls=config.tls,
        runtime=config.runtime,
        interceptors=config.interceptors,
    )


def build_client_config(
    *,
    server_address: str,
    namespace: str,
    auth_header: str,
    tls: bool,
    tls_cert_path: str,
    tls_key_path: str,
    tls_server_name: str | None = None,
    disable_host_verification: bool = False,
    prom_listen_address: str | None = None,
    interceptors: Sequence[Interceptor] = (),
) -> ClientConfig:
    return ClientConfig(
        target_host=server_address,
        namespace=namespace,
        api_key=_build_api_key(auth_header),
        tls=_build_tls_config(
            tls=tls,
            tls_cert_path=tls_cert_path,
            tls_key_path=tls_key_path,
            tls_server_name=tls_server_name,
            disable_host_verification=disable_host_verification,
        ),
        runtime=_build_runtime(prom_listen_address),
        interceptors=interceptors,
    )
