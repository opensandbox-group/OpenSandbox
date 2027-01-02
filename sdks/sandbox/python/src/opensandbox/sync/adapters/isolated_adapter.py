#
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
#
"""
Synchronous isolated session adapter implementation.
"""

import logging
import weakref
from urllib.parse import quote

import httpx

from opensandbox._httpx import (
    build_redirect_client_options,
    non_closing_sync_transport,
)
from opensandbox.adapters.converter.command_execution import (
    decode_sse_event_data,
    infer_foreground_exit_code,
    require_command_terminal,
)
from opensandbox.adapters.converter.exception_converter import ExceptionConverter
from opensandbox.adapters.converter.response_handler import (
    build_api_exception_from_httpx,
)
from opensandbox.adapters.isolated_adapter import (
    TAIL_CURSOR_HEADER,
    _build_attach_info,
    _build_background_event_stream_error,
    _build_session_state,
    _is_event_stream_response,
)
from opensandbox.adapters.sse import iter_sse_events
from opensandbox.config.connection_sync import ConnectionConfigSync
from opensandbox.exceptions import InvalidArgumentException
from opensandbox.models.execd import Execution
from opensandbox.models.execd_sync import ExecutionHandlersSync
from opensandbox.models.isolated import (
    CreateIsolatedSessionRequest,
    IsolatedBackgroundRun,
    IsolatedCapabilities,
    IsolatedRunLogs,
    IsolatedRunOpts,
    IsolatedRunStatus,
    IsolatedSessionInfo,
    IsolatedSessionState,
    IsolatedSessionSummary,
)
from opensandbox.models.sandboxes import SandboxEndpoint
from opensandbox.sync.adapters.converter.execution_event_dispatcher import (
    ExecutionEventDispatcherSync,
)
from opensandbox.sync.adapters.isolated_filesystem_adapter import (
    IsolatedFilesystemAdapterSync,
)
from opensandbox.sync.services.filesystem import FilesystemSync
from opensandbox.sync.services.isolated import (
    IsolationServiceSync,
    IsolationServiceSyncMixin,
    IsolationSessionSync,
)
from opensandbox.transport import sse_timeout, streaming_transport

logger = logging.getLogger(__name__)


class IsolationSessionHandleSync(IsolationSessionSync):
    """Sync handle to a single isolated session."""

    def __init__(
        self, info: IsolatedSessionInfo, adapter: "IsolatedSessionsAdapterSync"
    ):
        self._info = info
        self._adapter = adapter
        self._files: IsolatedFilesystemAdapterSync | None = None

    @property
    def session_id(self) -> str:
        return self._info.session_id

    @property
    def info(self) -> IsolatedSessionInfo:
        return self._info

    @property
    def files(self) -> FilesystemSync:
        if self._files is None:
            self._files = IsolatedFilesystemAdapterSync(
                self._adapter.connection_config,
                self._adapter.execd_endpoint,
                self._info.session_id,
            )
            self._adapter._register_session_files(self._files)
        return self._files

    def run(
        self,
        code: str,
        *,
        opts: IsolatedRunOpts | None = None,
        handlers: ExecutionHandlersSync | None = None,
    ) -> Execution:
        return self._adapter._run(
            self._info.session_id, code, opts=opts, handlers=handlers
        )

    def run_background(
        self,
        code: str,
        *,
        opts: IsolatedRunOpts | None = None,
    ) -> IsolatedBackgroundRun:
        return self._adapter._run_background(
            self._info.session_id, code, opts=opts
        )

    def run_status(self, run_id: str) -> IsolatedRunStatus:
        return self._adapter._run_status(self._info.session_id, run_id)

    def run_logs(self, run_id: str, cursor: int = 0) -> IsolatedRunLogs:
        return self._adapter._run_logs(
            self._info.session_id, run_id, cursor=cursor
        )

    def get(self) -> IsolatedSessionState:
        return self._adapter._get(self._info.session_id)

    def close(self) -> None:
        """Close the lazily created session filesystem client, if any."""
        if self._files is not None:
            self._files.close()

    def delete(self) -> None:
        self._adapter._delete(self._info.session_id)
        self.close()


class IsolatedSessionsAdapterSync(IsolationServiceSyncMixin, IsolationServiceSync):
    """Synchronous adapter for isolated session endpoints.

    ``run_once``/``session`` are inherited from
    :class:`IsolationServiceSyncMixin`.
    """

    CREATE_PATH = "/v1/isolated/session"
    SESSION_PATH = "/v1/isolated/session/{session_id}"
    RUN_PATH = "/v1/isolated/session/{session_id}/run"
    RUN_STATUS_PATH = "/v1/isolated/session/{session_id}/runs/{run_id}"
    RUN_LOGS_PATH = "/v1/isolated/session/{session_id}/runs/{run_id}/logs"
    SESSIONS_PATH = "/v1/isolated/sessions"
    CAPABILITIES_PATH = "/v1/isolated/capabilities"

    def __init__(
        self,
        connection_config: ConnectionConfigSync,
        execd_endpoint: SandboxEndpoint,
    ) -> None:
        self.connection_config = connection_config
        self.execd_endpoint = execd_endpoint

        base_url = f"{self.connection_config.protocol}://{self.execd_endpoint.endpoint}"
        timeout_seconds = self.connection_config.request_timeout.total_seconds()
        timeout = httpx.Timeout(timeout_seconds)

        headers = self.execd_endpoint.build_request_headers(self.connection_config)

        self._httpx_client = httpx.Client(
            base_url=base_url,
            headers=headers,
            timeout=timeout,
            transport=non_closing_sync_transport(self.connection_config.transport),
            **build_redirect_client_options(self.connection_config, base_url),
        )

        sse_headers = {
            **headers,
            "Accept": "text/event-stream",
            "Cache-Control": "no-cache",
        }
        # SSE bootstraps keep only the wake-timeout retry: a non-idempotent
        # status opt-in would cause duplicate execution on a resent SSE POST.
        self._sse_client = httpx.Client(
            headers=sse_headers,
            timeout=sse_timeout(timeout_seconds),
            transport=non_closing_sync_transport(
                streaming_transport(self.connection_config.transport)
            ),
            **build_redirect_client_options(self.connection_config, base_url),
        )
        self._session_files: weakref.WeakSet[IsolatedFilesystemAdapterSync] = (
            weakref.WeakSet()
        )

    def _register_session_files(
        self, files: IsolatedFilesystemAdapterSync
    ) -> None:
        self._session_files.add(files)

    def close(self) -> None:
        """Close adapter-owned HTTP, SSE, and session filesystem clients."""
        try:
            self._httpx_client.close()
        finally:
            try:
                self._sse_client.close()
            finally:
                for files_adapter in list(self._session_files):
                    try:
                        files_adapter.close()
                    except Exception:
                        logger.debug(
                            "Error closing isolated session filesystem adapter",
                            exc_info=True,
                        )

    def _get_url(self, path: str) -> str:
        return (
            f"{self.connection_config.protocol}://{self.execd_endpoint.endpoint}{path}"
        )

    def create(
        self, request: CreateIsolatedSessionRequest
    ) -> IsolationSessionHandleSync:
        try:
            url = self._get_url(self.CREATE_PATH)
            body = request.model_dump(exclude_none=True)
            response = self._httpx_client.post(url, json=body)
            if response.status_code not in (200, 201):
                raise build_api_exception_from_httpx(
                    response, "create isolated session"
                )
            data = response.json()
            info = IsolatedSessionInfo(**data)
            return IsolationSessionHandleSync(info, self)
        except Exception as e:
            raise ExceptionConverter.to_sandbox_exception(e) from e

    def attach(self, session_id: str) -> IsolationSessionHandleSync:
        if not (session_id and session_id.strip()):
            raise InvalidArgumentException("session_id cannot be empty")
        try:
            url = self._get_url(
                self.SESSION_PATH.format(session_id=quote(session_id, safe=""))
            )
            response = self._httpx_client.get(url)
            if response.status_code != 200:
                raise build_api_exception_from_httpx(
                    response, "attach isolated session"
                )
            info = _build_attach_info(session_id, response.json())
            return IsolationSessionHandleSync(info, self)
        except Exception as e:
            raise ExceptionConverter.to_sandbox_exception(e) from e

    def _get(self, session_id: str) -> IsolatedSessionState:
        if not (session_id and session_id.strip()):
            raise InvalidArgumentException("session_id cannot be empty")
        try:
            url = self._get_url(
                self.SESSION_PATH.format(session_id=quote(session_id, safe=""))
            )
            response = self._httpx_client.get(url)
            if response.status_code != 200:
                raise build_api_exception_from_httpx(
                    response, "get isolated session"
                )
            return _build_session_state(response.json())
        except Exception as e:
            raise ExceptionConverter.to_sandbox_exception(e) from e

    def _run(
        self,
        session_id: str,
        code: str,
        *,
        opts: IsolatedRunOpts | None = None,
        handlers: ExecutionHandlersSync | None = None,
    ) -> Execution:
        if not (session_id and session_id.strip()):
            raise InvalidArgumentException("session_id cannot be empty")
        if not (code and code.strip()):
            raise InvalidArgumentException("code cannot be empty")

        opts = opts or IsolatedRunOpts()
        json_body: dict = {"code": code}
        if opts.envs:
            json_body["envs"] = opts.envs
        if opts.timeout_seconds is not None:
            json_body["timeout_seconds"] = opts.timeout_seconds

        url = self._get_url(self.RUN_PATH.format(session_id=quote(session_id, safe="")))

        try:
            execution = Execution(id=None, execution_count=None, result=[], error=None)
            dispatcher = ExecutionEventDispatcherSync(execution, handlers)

            with self._sse_client.stream("POST", url, json=json_body) as response:
                if response.status_code != 200:
                    response.read()
                    raise build_api_exception_from_httpx(
                        response, "run in isolated session"
                    )
                for event in iter_sse_events(response):
                    event_node = decode_sse_event_data(event.data)
                    if event_node is None:
                        continue
                    dispatcher.dispatch(event_node)

            require_command_terminal(execution)
            execution.exit_code = infer_foreground_exit_code(execution)
            return execution
        except Exception as e:
            raise ExceptionConverter.to_sandbox_exception(e) from e

    def _run_background(
        self,
        session_id: str,
        code: str,
        *,
        opts: IsolatedRunOpts | None = None,
    ) -> IsolatedBackgroundRun:
        if not (session_id and session_id.strip()):
            raise InvalidArgumentException("session_id cannot be empty")
        if not (code and code.strip()):
            raise InvalidArgumentException("code cannot be empty")

        opts = opts or IsolatedRunOpts()
        json_body: dict = {"code": code, "background": True}
        if opts.envs:
            json_body["envs"] = opts.envs
        # timeout_seconds is foreground-only and deliberately not sent.

        url = self._get_url(self.RUN_PATH.format(session_id=quote(session_id, safe="")))

        try:
            with self._httpx_client.stream(
                "POST", url, json=json_body
            ) as response:
                if 200 <= response.status_code < 300 and _is_event_stream_response(
                    response.headers
                ):
                    raise _build_background_event_stream_error(response)
                response.read()
                if response.status_code != 202:
                    raise build_api_exception_from_httpx(
                        response, "run background in isolated session"
                    )
                return IsolatedBackgroundRun(**response.json())
        except Exception as e:
            raise ExceptionConverter.to_sandbox_exception(e) from e

    def _run_status(
        self, session_id: str, run_id: str
    ) -> IsolatedRunStatus:
        if not (session_id and session_id.strip()):
            raise InvalidArgumentException("session_id cannot be empty")
        if not (run_id and run_id.strip()):
            raise InvalidArgumentException("run_id cannot be empty")
        try:
            url = self._get_url(
                self.RUN_STATUS_PATH.format(
                    session_id=quote(session_id, safe=""),
                    run_id=quote(run_id, safe=""),
                )
            )
            response = self._httpx_client.get(url)
            if response.status_code != 200:
                raise build_api_exception_from_httpx(
                    response, "get isolated run status"
                )
            return IsolatedRunStatus(**response.json())
        except Exception as e:
            raise ExceptionConverter.to_sandbox_exception(e) from e

    def _run_logs(
        self,
        session_id: str,
        run_id: str,
        *,
        cursor: int = 0,
    ) -> IsolatedRunLogs:
        if not (session_id and session_id.strip()):
            raise InvalidArgumentException("session_id cannot be empty")
        if not (run_id and run_id.strip()):
            raise InvalidArgumentException("run_id cannot be empty")
        if cursor < 0:
            raise InvalidArgumentException("cursor cannot be negative")
        try:
            url = self._get_url(
                self.RUN_LOGS_PATH.format(
                    session_id=quote(session_id, safe=""),
                    run_id=quote(run_id, safe=""),
                )
            )
            params = {"cursor": cursor} if cursor else None
            response = self._httpx_client.get(url, params=params)
            if response.status_code != 200:
                raise build_api_exception_from_httpx(
                    response, "get isolated run logs"
                )
            next_cursor = response.headers.get(TAIL_CURSOR_HEADER)
            if next_cursor is not None:
                try:
                    cursor_value = int(next_cursor)
                except (TypeError, ValueError):
                    cursor_value = cursor + len(response.content)
            else:
                cursor_value = cursor + len(response.content)
            return IsolatedRunLogs(text=response.text, cursor=cursor_value)
        except Exception as e:
            raise ExceptionConverter.to_sandbox_exception(e) from e

    def _delete(self, session_id: str) -> None:
        if not (session_id and session_id.strip()):
            raise InvalidArgumentException("session_id cannot be empty")
        try:
            url = self._get_url(
                self.SESSION_PATH.format(session_id=quote(session_id, safe=""))
            )
            response = self._httpx_client.delete(url)
            if response.status_code not in (200, 204):
                raise build_api_exception_from_httpx(
                    response, "delete isolated session"
                )
        except Exception as e:
            raise ExceptionConverter.to_sandbox_exception(e) from e

    def list(self) -> list[IsolatedSessionSummary]:
        try:
            url = self._get_url(self.SESSIONS_PATH)
            response = self._httpx_client.get(url)
            if response.status_code != 200:
                raise build_api_exception_from_httpx(
                    response, "list isolated sessions"
                )
            data = response.json()
            return [
                IsolatedSessionSummary(**item) for item in data.get("sessions", [])
            ]
        except Exception as e:
            raise ExceptionConverter.to_sandbox_exception(e) from e

    def capabilities(self) -> IsolatedCapabilities:
        try:
            url = self._get_url(self.CAPABILITIES_PATH)
            response = self._httpx_client.get(url)
            if response.status_code != 200:
                raise build_api_exception_from_httpx(
                    response, "get capabilities"
                )
            return IsolatedCapabilities(**response.json())
        except Exception as e:
            raise ExceptionConverter.to_sandbox_exception(e) from e
