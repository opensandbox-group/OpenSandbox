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

import json

from fastapi import HTTPException, status
from kubernetes.client import ApiException

from opensandbox_server.services.constants import SandboxErrorCodes


def _build_sandbox_not_found_error(sandbox_id: str) -> HTTPException:
    return HTTPException(
        status_code=status.HTTP_404_NOT_FOUND,
        detail={
            "code": SandboxErrorCodes.K8S_SANDBOX_NOT_FOUND,
            "message": f"Sandbox '{sandbox_id}' not found",
        },
    )


def _build_k8s_api_error(action: str, exc: Exception) -> HTTPException:
    return HTTPException(
        status_code=status.HTTP_500_INTERNAL_SERVER_ERROR,
        detail={
            "code": SandboxErrorCodes.K8S_API_ERROR,
            "message": f"Failed to {action}: {str(exc)}",
        },
    )


def _is_not_found_error(exc: Exception) -> bool:
    if isinstance(exc, ApiException):
        return getattr(exc, "status", None) == 404
    return "not found" in str(exc).lower()


def _is_retryable_api_error(exc: ApiException) -> bool:
    return exc.status in (408, 429) or (isinstance(exc.status, int) and exc.status >= 500)


def _build_quota_exceeded_error(message: str) -> HTTPException:
    return HTTPException(
        status_code=status.HTTP_403_FORBIDDEN,
        detail={
            "code": SandboxErrorCodes.K8S_QUOTA_EXCEEDED,
            "message": f"Namespace ResourceQuota exceeded: {message}",
        },
    )


def _quota_rejection_message(exc: Exception) -> str | None:
    """Extract the K8s message when exc is a 403 quota admission rejection, else None."""
    if not isinstance(exc, ApiException) or getattr(exc, "status", None) != 403:
        return None
    body = str(getattr(exc, "body", "") or "")
    if "exceeded quota" not in body.lower():
        return None
    try:
        parsed = json.loads(body)
        message = str(parsed.get("message") or body)
    except ValueError:
        message = body
    return message