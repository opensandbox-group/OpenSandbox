#
# Copyright 2025 The OpenSandbox Authors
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
#
"""
Synchronous Code Interpreter SDK.
"""

import contextlib
import logging
import time
from datetime import timedelta

from opensandbox.constants import DEFAULT_EXECD_PORT
from opensandbox.exceptions import (
    InvalidArgumentException,
    SandboxException,
    SandboxInternalException,
    SandboxReadyTimeoutException,
)
from opensandbox.internal.readiness import (
    ReadinessBudget,
    is_readiness_auth_error,
    validate_polling_interval,
)
from opensandbox.sync.sandbox import SandboxSync
from opensandbox.sync.services import CommandsSync, FilesystemSync, MetricsSync

from code_interpreter.sync.adapters.factory import AdapterFactorySync
from code_interpreter.sync.services.code import CodesSync

logger = logging.getLogger(__name__)

DEFAULT_READY_TIMEOUT = timedelta(seconds=30)
DEFAULT_HEALTH_CHECK_POLLING_INTERVAL = timedelta(milliseconds=200)

# Strict health check script: verifies the code interpreter runtime (Jupyter
# kernel gateway) is actually serving inside the sandbox. execd starts serving
# /ping before the entrypoint launches Jupyter, and the setup stage may run
# short-lived "jupyter kernelspec" helpers, so a daemon ping or a process-name
# grep cannot prove the runtime is ready. Probing the Jupyter listen port
# (127.0.0.1:${JUPYTER_PORT:-44771}, same default as the entrypoint) only
# passes once the server accepts connections.
RUNTIME_PROCESS_CHECK_COMMAND = (
    "bash -c 'exec 3<>/dev/tcp/127.0.0.1/${JUPYTER_PORT:-44771}' "
    "&& exit 0 || exit 1"
)


class CodeInterpreterSync:
    """
    Synchronous Code Interpreter SDK providing secure, isolated code execution capabilities.

    This class mirrors the async :class:`code_interpreter.code_interpreter.CodeInterpreter`, but all
    operations are **blocking** and executed in the current thread.

    It wraps an existing :class:`opensandbox.sync.sandbox.SandboxSync` instance and adds
    code-execution APIs (contexts, run with SSE streaming, interrupts) on top.

    Notes:

    - **Blocking**: Do not call these methods directly from an asyncio event loop thread.
      If you need non-blocking behavior, prefer the async :class:`~code_interpreter.code_interpreter.CodeInterpreter`.
    - **Lifecycle**: Remote lifecycle is owned by the underlying sandbox; call methods on
      ``interpreter.sandbox`` for pause/resume/kill/renew/metrics/info/endpoints.

    Usage Example:

    ```python
    from opensandbox.sync.sandbox import SandboxSync
    from code_interpreter.sync.code_interpreter import CodeInterpreterSync
    from code_interpreter.models.code_sync import SupportedLanguageSync

    sandbox = SandboxSync.create(
        "opensandbox/code-interpreter:latest",
        entrypoint=["/opt/code-interpreter/code-interpreter.sh"],
    )
    interpreter = CodeInterpreterSync.create(sandbox=sandbox)

    ctx = interpreter.codes.create_context(SupportedLanguageSync.PYTHON)
    result = interpreter.codes.run("print('hi')", context=ctx)

    interpreter.close()
    sandbox.kill()
    sandbox.close()
    ```
    """

    def __init__(self, sandbox: SandboxSync, code_service: CodesSync) -> None:
        """Internal constructor; use create()."""
        self._sandbox = sandbox
        self._code_service = code_service

    @property
    def sandbox(self) -> SandboxSync:
        return self._sandbox

    @property
    def id(self) -> str:
        """The underlying sandbox ID."""
        return self._sandbox.id

    @property
    def files(self) -> FilesystemSync:
        return self._sandbox.files

    @property
    def commands(self) -> CommandsSync:
        return self._sandbox.commands

    def close(self) -> None:
        """
        Release resources owned by the code interpreter.

        Closes the HTTP clients used by the code execution service. The
        underlying sandbox is NOT affected; manage its lifecycle separately
        (``sandbox.kill()`` / ``sandbox.close()``). Safe to call multiple times.
        """
        close = getattr(self._code_service, "close", None)
        if close is not None:
            close()

    def __enter__(self) -> "CodeInterpreterSync":
        return self

    def __exit__(self, exc_type, exc, tb) -> None:
        self.close()

    @property
    def metrics(self) -> MetricsSync:
        return self._sandbox.metrics

    @property
    def codes(self) -> CodesSync:
        return self._code_service

    def ping(self) -> bool:
        """
        Check if the code execution service (execd) is responsive.

        Returns:
            True if the code execution service is responsive, False otherwise

        Raises:
            SandboxApiException: If execd rejects the credentials with HTTP 401 or 403.
        """
        return self._code_service.ping()

    def _probe_health(self) -> bool:
        return self.ping() and self._is_runtime_process_alive()

    def is_healthy(self) -> bool:
        """
        Check if the code interpreter is healthy (strict check).

        Healthy means both:

        - the code execution service (execd) answers ``GET /ping``; and
        - the code interpreter runtime (Jupyter kernel gateway) is serving
          inside the sandbox, verified by probing its listen port through the
          execd command API.

        Exceptions raised by either leg are treated as unhealthy.

        Returns:
            True if healthy, False otherwise
        """
        try:
            return self._probe_health()
        except Exception:
            return False

    def _is_runtime_process_alive(self) -> bool:
        """
        Check if the code interpreter runtime (Jupyter) is serving.
        """
        try:
            execution = self._sandbox.commands.run(RUNTIME_PROCESS_CHECK_COMMAND)
            # Only a confirmed exit code 0 counts; a dropped stream is unknown.
            return execution.error is None and execution.exit_code == 0
        except Exception as error:
            if is_readiness_auth_error(error):
                raise
            return False

    def check_ready(
        self,
        timeout: timedelta,
        polling_interval: timedelta,
    ) -> None:
        """
        Wait for the code interpreter to pass the strict health check with polling (blocking).

        Raises:
            SandboxApiException: If the built-in execd ping or runtime check receives HTTP 401 or 403.
            SandboxReadyTimeoutException: if the health check doesn't pass within timeout
        """
        logger.info(
            f"Waiting for code interpreter {self.id} to pass health check "
            f"(timeout: {timeout.total_seconds()}s)"
        )

        budget = ReadinessBudget(timeout, polling_interval)
        attempt = 0

        while time.monotonic() < budget.deadline:
            attempt += 1
            try:
                # Both the execd ping and the runtime command share this deadline.
                probe = (
                    self._probe_health
                    if "is_healthy" not in self.__dict__
                    and type(self).is_healthy is CodeInterpreterSync.is_healthy
                    else self.is_healthy
                )
                healthy = budget.run_sync(probe)
            except SandboxReadyTimeoutException:
                break
            except Exception as error:
                if is_readiness_auth_error(error):
                    raise
                healthy = False
            if healthy:
                logger.info(
                    f"Code interpreter {self.id} passed health check "
                    f"after {attempt} attempts"
                )
                return

            remaining = budget.deadline - time.monotonic()
            if remaining <= 0:
                break
            time.sleep(min(budget.interval, remaining))

        raise SandboxReadyTimeoutException(
            f"Code interpreter {self.id} health check timed out after "
            f"{timeout.total_seconds()}s ({attempt} attempts). The code execution "
            f"service (execd) or the interpreter runtime (Jupyter) did not become "
            f"ready. Pass skip_health_check=True to skip this check."
        )

    @classmethod
    def create(
        cls,
        sandbox: SandboxSync,
        *,
        ready_timeout: timedelta = DEFAULT_READY_TIMEOUT,
        health_check_polling_interval: timedelta = DEFAULT_HEALTH_CHECK_POLLING_INTERVAL,
        skip_health_check: bool = False,
    ) -> "CodeInterpreterSync":
        """
        Create a CodeInterpreterSync from an existing SandboxSync instance (blocking).

        By default a strict health check runs before the interpreter is returned:
        the code execution service (execd) must answer ``GET /ping`` AND the
        code interpreter runtime process (Jupyter kernel gateway) must be
        running inside the sandbox, both within ``ready_timeout``. Set
        ``skip_health_check=True`` to opt out.

        Args:
            sandbox: Existing sandbox instance to wrap with code execution capabilities
            ready_timeout: Maximum time to wait for the code execution service health check
            health_check_polling_interval: Time between health check attempts
            skip_health_check: If True, do not wait for the code execution service
                to become ready; the returned interpreter may fail on first use

        Returns:
            CodeInterpreterSync instance wrapping the sandbox

        Raises:
            InvalidArgumentException: If sandbox is not provided
            SandboxApiException: If the built-in readiness check receives HTTP 401 or 403.
            SandboxException: If creation fails
            SandboxReadyTimeoutException: If the code execution service health check
                times out and ``skip_health_check`` is False
            SandboxInternalException: If internal service initialization fails
        """
        if sandbox is None:
            raise InvalidArgumentException("Sandbox instance must be provided")
        if not skip_health_check:
            validate_polling_interval(health_check_polling_interval)

        logger.info(f"Creating code interpreter from sandbox: {sandbox.id}")
        factory = AdapterFactorySync(sandbox.connection_config)
        try:
            endpoint = sandbox.get_endpoint(DEFAULT_EXECD_PORT)
            code_service = factory.create_code_execution_service(endpoint)

            interpreter = cls(sandbox, code_service)
            try:
                if not skip_health_check:
                    interpreter.check_ready(ready_timeout, health_check_polling_interval)
            except BaseException:
                # Don't leak the service's clients on a failed creation.
                with contextlib.suppress(Exception):
                    interpreter.close()
                raise

            logger.info(f"Code interpreter {sandbox.id} created successfully")
            return interpreter
        except Exception as e:
            if isinstance(e, SandboxException):
                raise
            raise SandboxInternalException(
                f"Failed to create code interpreter: {e}", cause=e
            ) from e
