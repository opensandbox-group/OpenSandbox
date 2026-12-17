# Copyright 2026 The OpenSandbox Authors
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

from __future__ import annotations

import asyncio
import inspect
import logging
import os
from pathlib import Path
import random
import time
from collections import namedtuple
from threading import Event, Lock, Thread
from typing import Callable, Optional

import grpc
import grpc.aio
from kubernetes.client import AuthenticationV1TokenRequest, V1TokenRequestSpec

AUDIENCE = "fast-sandbox-fastpath"
DEFAULT_AUTH_NAMESPACE = "opensandbox-system"
DEFAULT_SERVER_CALLER_SA = "opensandbox-server"
CALLER_SA_ENV_VAR = "OPENSANDBOX_FASTPATH_CALLER_SA"
_INCLUSTER_NAMESPACE_PATH = Path("/var/run/secrets/kubernetes.io/serviceaccount/namespace")

logger = logging.getLogger(__name__)


def resolve_auth_namespace(*, in_cluster: bool = True) -> str:
    env_ns = os.getenv("POD_NAMESPACE", "").strip()
    if env_ns:
        return env_ns
    if in_cluster:
        try:
            file_ns = _INCLUSTER_NAMESPACE_PATH.read_text(encoding="utf-8").strip()
            if file_ns:
                return file_ns
        except OSError:
            pass
    return DEFAULT_AUTH_NAMESPACE


def resolve_caller_service_account(service_account: Optional[str] = None) -> str:
    if service_account is not None:
        return service_account.strip()
    env_sa = os.getenv(CALLER_SA_ENV_VAR, "").strip()
    if env_sa:
        return env_sa
    return DEFAULT_SERVER_CALLER_SA


class _MintFlight:
    __slots__ = ("done", "failed")

    def __init__(self) -> None:
        self.done = Event()
        self.failed = False


def _resolve_waiter(fut: asyncio.Future[None]) -> None:
    if not fut.done():
        fut.set_result(None)


class TokenSource:
    def __init__(
        self,
        api: Callable,
        namespace: Optional[str] = None,
        service_account: Optional[str] = None,
        *,
        in_cluster: bool = True,
    ):
        resolved_namespace = (
            resolve_auth_namespace(in_cluster=in_cluster)
            if namespace is None
            else namespace.strip()
        )
        resolved_service_account = resolve_caller_service_account(service_account)
        if not resolved_namespace or not resolved_service_account:
            raise ValueError("FastPath caller namespace and ServiceAccount are required")
        self._api = api
        self._namespace = resolved_namespace
        self._service_account = resolved_service_account
        self._lock = Lock()
        self._token = ""
        self._expires = 0.0
        self._refresh = 0.0
        self._retry = 0.0
        self._backoff = 1.0
        self._flight: Optional[_MintFlight] = None
        self._async_waiters: list[tuple[asyncio.AbstractEventLoop, asyncio.Future[None]]] = []
        self._now = time.time

    def _cached_token_locked(self) -> Optional[str]:
        now = self._now()
        if bool(self._token) and now < self._expires - 5:
            if now >= self._refresh and now >= self._retry and self._flight is None:
                flight = _MintFlight()
                self._flight = flight
                Thread(target=self._mint, args=(flight,), daemon=True).start()
            return self._token
        return None

    def token(self) -> str:
        while True:
            with self._lock:
                token = self._cached_token_locked()
                if token is not None:
                    return token
                now = self._now()
                if now < self._retry:
                    raise RuntimeError(
                        "FastPath TokenRequest failed; check Kubernetes credentials and token-minting RBAC"
                    )
                if self._flight is None:
                    flight = _MintFlight()
                    self._flight = flight
                    Thread(target=self._mint, args=(flight,), daemon=True).start()
                else:
                    flight = self._flight
            flight.done.wait()
            if flight.failed:
                raise RuntimeError(
                    "FastPath TokenRequest failed; check Kubernetes credentials and token-minting RBAC"
                )

    async def atoken(self) -> str:
        """Async fast path: return cached token without thread hops; single-flight cold minting."""
        loop = asyncio.get_running_loop()
        while True:
            with self._lock:
                token = self._cached_token_locked()
                if token is not None:
                    return token
                now = self._now()
                if now < self._retry:
                    raise RuntimeError(
                        "FastPath TokenRequest failed; check Kubernetes credentials and token-minting RBAC"
                    )
                if self._flight is None:
                    flight = _MintFlight()
                    self._flight = flight
                    Thread(target=self._mint, args=(flight,), daemon=True).start()
                else:
                    flight = self._flight
                fut: asyncio.Future[None] = loop.create_future()
                self._async_waiters.append((loop, fut))
            await fut
            if flight.failed:
                raise RuntimeError(
                    "FastPath TokenRequest failed; check Kubernetes credentials and token-minting RBAC"
                )

    def _mint(self, flight: _MintFlight) -> None:
        issued = None
        exc_caught: Optional[Exception] = None
        try:
            api = self._api()
            configuration = api.api_client.configuration
            if configuration.verify_ssl is not True or not configuration.host.startswith(
                "https://"
            ):
                raise ValueError("FastPath TokenRequest requires verified Kubernetes API TLS")
            issued = api.create_namespaced_service_account_token(
                name=self._service_account,
                namespace=self._namespace,
                body=AuthenticationV1TokenRequest(
                    spec=V1TokenRequestSpec(
                        audiences=[AUDIENCE],
                        expiration_seconds=3600,
                    )
                ),
                _request_timeout=(3, 5),
            )
        except Exception as exc:
            exc_caught = exc
        waiters: list[tuple[asyncio.AbstractEventLoop, asyncio.Future[None]]] = []
        with self._lock:
            try:
                if exc_caught is not None:
                    raise exc_caught
                if issued is None or issued.status is None:
                    raise ValueError("TokenRequest returned an empty response")
                now = self._now()
                expires = issued.status.expiration_timestamp.timestamp()
                if not issued.status.token or expires <= now + 5:
                    raise ValueError("TokenRequest returned an empty or expired credential")
                self._token = issued.status.token
                self._expires = expires
                margin = min(1200, (expires - now) / 2)
                self._refresh = expires - margin * random.uniform(0.9, 1.0)
                self._retry = 0
                self._backoff = 1
            except Exception as exc:
                flight.failed = True
                self._retry = self._now() + self._backoff
                self._backoff = min(30, self._backoff * 2)
                status = getattr(exc, "status", None)
                logger.warning(
                    f"FastPath TokenRequest refresh failed: namespace={self._namespace} "
                    f"service_account={self._service_account} error_type={type(exc).__name__} "
                    f"status={status}"
                )
            finally:
                waiters = self._async_waiters
                self._async_waiters = []
                self._flight = None
                flight.done.set()
        for waiter_loop, fut in waiters:
            if not waiter_loop.is_closed():
                try:
                    waiter_loop.call_soon_threadsafe(_resolve_waiter, fut)
                except RuntimeError:
                    pass


_CallDetails = namedtuple(
    "_CallDetails", "method timeout metadata credentials wait_for_ready compression"
)


class _Details(_CallDetails, grpc.ClientCallDetails):
    pass


class CredentialInterceptor(grpc.UnaryUnaryClientInterceptor):
    def __init__(self, source: TokenSource):
        self._source = source

    def intercept_unary_unary(self, continuation, client_call_details, request):
        from opensandbox_server.services.fast_sandbox.fastpath_client import FastPathUnavailable

        try:
            token = self._source.token()
        except Exception:
            raise FastPathUnavailable(
                "credentials-unavailable", "FastPath caller credential unavailable"
            ) from None
        metadata = [
            (k, v)
            for k, v in (client_call_details.metadata or ())
            if k.lower() != "authorization"
        ]
        metadata.append(("authorization", f"Bearer {token}"))
        return continuation(
            _Details(
                client_call_details.method,
                client_call_details.timeout,
                metadata,
                client_call_details.credentials,
                client_call_details.wait_for_ready,
                client_call_details.compression,
            ),
            request,
        )


class AsyncCredentialInterceptor(grpc.aio.UnaryUnaryClientInterceptor):
    def __init__(self, source: TokenSource):
        self._source = source

    async def intercept_unary_unary(self, continuation, client_call_details, request):
        from opensandbox_server.services.fast_sandbox.fastpath_client import FastPathUnavailable

        try:
            atoken = getattr(self._source, "atoken", None)
            token = (
                await atoken()
                if inspect.iscoroutinefunction(atoken)
                else await asyncio.to_thread(self._source.token)
            )
        except Exception:
            raise FastPathUnavailable(
                "credentials-unavailable", "FastPath caller credential unavailable"
            ) from None
        raw_metadata = client_call_details.metadata or ()
        metadata = grpc.aio.Metadata(
            *((k, v) for k, v in raw_metadata if k.lower() != "authorization"),
            ("authorization", f"Bearer {token}"),
        )
        new_details = grpc.aio.ClientCallDetails(
            method=client_call_details.method,
            timeout=client_call_details.timeout,
            metadata=metadata,
            credentials=client_call_details.credentials,
            wait_for_ready=client_call_details.wait_for_ready,
        )
        return await continuation(new_details, request)
