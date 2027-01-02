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
Direct egress sidecar adapter implementation.
"""

import logging
from urllib.parse import quote

import httpx

from opensandbox._httpx import (
    build_async_redirect_client_options,
    non_closing_async_transport,
)
from opensandbox.adapters.converter.credential_payload import (
    decode_vault_response,
    dump_binding_mutation_set,
    dump_bindings,
    dump_credential_mutation_set,
    dump_credentials,
)
from opensandbox.adapters.converter.exception_converter import ExceptionConverter
from opensandbox.adapters.converter.response_handler import (
    build_api_exception_from_httpx,
    handle_api_error,
    require_parsed,
)
from opensandbox.config import ConnectionConfig
from opensandbox.exceptions import SandboxApiException
from opensandbox.models.sandboxes import (
    Credential,
    CredentialBinding,
    CredentialBindingListResponse,
    CredentialBindingMetadata,
    CredentialBindingMutationSet,
    CredentialListResponse,
    CredentialMetadata,
    CredentialMutationSet,
    CredentialVaultState,
    NetworkPolicy,
    NetworkRule,
    SandboxEndpoint,
)
from opensandbox.services.egress import Egress

logger = logging.getLogger(__name__)


class EgressAdapter(Egress):
    """Direct egress sidecar adapter using the generated egress client."""

    def __init__(
        self, connection_config: ConnectionConfig, endpoint: SandboxEndpoint
    ) -> None:
        self.connection_config = connection_config
        self.endpoint = endpoint
        from opensandbox.api.egress import Client

        base_url = f"{self.connection_config.protocol}://{self.endpoint.endpoint}"
        timeout_seconds = self.connection_config.request_timeout.total_seconds()
        timeout = httpx.Timeout(timeout_seconds)
        headers = self.endpoint.build_request_headers(self.connection_config)

        self._client = Client(
            base_url=base_url,
            timeout=timeout,
            follow_redirects=self.connection_config.follow_redirects,
        )
        self._httpx_client = httpx.AsyncClient(
            base_url=base_url,
            headers=headers,
            timeout=timeout,
            transport=non_closing_async_transport(self.connection_config.transport),
            **build_async_redirect_client_options(self.connection_config, base_url),
        )
        self._client.set_async_httpx_client(self._httpx_client)

    async def aclose(self) -> None:
        """Close the adapter-owned HTTP client without closing shared transport."""
        await self._httpx_client.aclose()

    async def _request(
        self,
        method: str,
        path: str,
        *,
        operation: str,
        json_body: object | None = None,
    ) -> httpx.Response:
        response = await self._httpx_client.request(method, path, json=json_body)
        if response.status_code < 200 or response.status_code >= 300:
            logger.debug(f"{operation} failed with HTTP {response.status_code}")
            raise build_api_exception_from_httpx(response, operation)
        return response

    async def create(
        self,
        *,
        credentials: list[Credential | dict[str, object]],
        bindings: list[CredentialBinding | dict[str, object]],
    ) -> CredentialVaultState:
        try:
            body = {
                "credentials": dump_credentials(credentials),
                "bindings": dump_bindings(bindings),
            }
            response = await self._request(
                "POST",
                "/credential-vault",
                operation="Create credential vault",
                json_body=body,
            )
            return decode_vault_response(
                response, CredentialVaultState, operation="Create credential vault"
            )
        except SandboxApiException as e:
            logger.debug(
                "Failed to create credential vault via endpoint %s: HTTP %s",
                self.endpoint.endpoint,
                e.status_code,
            )
            raise
        except Exception as e:
            logger.debug(
                f"Failed to create credential vault via endpoint {self.endpoint.endpoint}",
                exc_info=e,
            )
            raise ExceptionConverter.to_sandbox_exception(e) from e

    async def get(self) -> CredentialVaultState:
        try:
            response = await self._request(
                "GET",
                "/credential-vault",
                operation="Get credential vault",
            )
            return decode_vault_response(
                response, CredentialVaultState, operation="Get credential vault"
            )
        except SandboxApiException as e:
            logger.debug(
                "Failed to get credential vault via endpoint %s: HTTP %s",
                self.endpoint.endpoint,
                e.status_code,
            )
            raise
        except Exception as e:
            logger.debug(
                f"Failed to get credential vault via endpoint {self.endpoint.endpoint}",
                exc_info=e,
            )
            raise ExceptionConverter.to_sandbox_exception(e) from e

    async def patch(
        self,
        *,
        expected_revision: int | None = None,
        credentials: CredentialMutationSet | dict[str, object] | None = None,
        bindings: CredentialBindingMutationSet | dict[str, object] | None = None,
    ) -> CredentialVaultState:
        try:
            body: dict[str, object] = {}
            if expected_revision is not None:
                body["expectedRevision"] = expected_revision
            credential_mutations = dump_credential_mutation_set(credentials)
            if credential_mutations is not None:
                body["credentials"] = credential_mutations
            binding_mutations = dump_binding_mutation_set(bindings)
            if binding_mutations is not None:
                body["bindings"] = binding_mutations
            response = await self._request(
                "PATCH",
                "/credential-vault",
                operation="Patch credential vault",
                json_body=body,
            )
            return decode_vault_response(
                response, CredentialVaultState, operation="Patch credential vault"
            )
        except SandboxApiException as e:
            logger.debug(
                "Failed to patch credential vault via endpoint %s: HTTP %s",
                self.endpoint.endpoint,
                e.status_code,
            )
            raise
        except Exception as e:
            logger.debug(
                f"Failed to patch credential vault via endpoint {self.endpoint.endpoint}",
                exc_info=e,
            )
            raise ExceptionConverter.to_sandbox_exception(e) from e

    async def delete(self) -> None:
        try:
            await self._request(
                "DELETE",
                "/credential-vault",
                operation="Delete credential vault",
            )
        except SandboxApiException as e:
            logger.debug(
                "Failed to delete credential vault via endpoint %s: HTTP %s",
                self.endpoint.endpoint,
                e.status_code,
            )
            raise
        except Exception as e:
            logger.debug(
                f"Failed to delete credential vault via endpoint {self.endpoint.endpoint}",
                exc_info=e,
            )
            raise ExceptionConverter.to_sandbox_exception(e) from e

    async def list_credentials(self) -> list[CredentialMetadata]:
        try:
            response = await self._request(
                "GET",
                "/credential-vault/credentials",
                operation="List credential vault credentials",
            )
            return decode_vault_response(
                response,
                CredentialListResponse,
                operation="List credential vault credentials",
            ).credentials
        except SandboxApiException as e:
            logger.debug(
                "Failed to list credential vault credentials via endpoint %s: HTTP %s",
                self.endpoint.endpoint,
                e.status_code,
            )
            raise
        except Exception as e:
            logger.debug(
                f"Failed to list credential vault credentials via endpoint {self.endpoint.endpoint}",
                exc_info=e,
            )
            raise ExceptionConverter.to_sandbox_exception(e) from e

    async def get_credential(self, name: str) -> CredentialMetadata:
        try:
            response = await self._request(
                "GET",
                f"/credential-vault/credentials/{quote(name, safe='')}",
                operation="Get credential vault credential",
            )
            return decode_vault_response(
                response,
                CredentialMetadata,
                operation="Get credential vault credential",
            )
        except SandboxApiException as e:
            logger.debug(
                "Failed to get credential vault credential via endpoint %s: HTTP %s",
                self.endpoint.endpoint,
                e.status_code,
            )
            raise
        except Exception as e:
            logger.debug(
                f"Failed to get credential vault credential via endpoint {self.endpoint.endpoint}",
                exc_info=e,
            )
            raise ExceptionConverter.to_sandbox_exception(e) from e

    async def list_bindings(self) -> list[CredentialBindingMetadata]:
        try:
            response = await self._request(
                "GET",
                "/credential-vault/bindings",
                operation="List credential vault bindings",
            )
            return decode_vault_response(
                response,
                CredentialBindingListResponse,
                operation="List credential vault bindings",
            ).bindings
        except SandboxApiException as e:
            logger.debug(
                "Failed to list credential vault bindings via endpoint %s: HTTP %s",
                self.endpoint.endpoint,
                e.status_code,
            )
            raise
        except Exception as e:
            logger.debug(
                f"Failed to list credential vault bindings via endpoint {self.endpoint.endpoint}",
                exc_info=e,
            )
            raise ExceptionConverter.to_sandbox_exception(e) from e

    async def get_binding(self, name: str) -> CredentialBindingMetadata:
        try:
            response = await self._request(
                "GET",
                f"/credential-vault/bindings/{quote(name, safe='')}",
                operation="Get credential vault binding",
            )
            return decode_vault_response(
                response,
                CredentialBindingMetadata,
                operation="Get credential vault binding",
            )
        except SandboxApiException as e:
            logger.debug(
                "Failed to get credential vault binding via endpoint %s: HTTP %s",
                self.endpoint.endpoint,
                e.status_code,
            )
            raise
        except Exception as e:
            logger.debug(
                f"Failed to get credential vault binding via endpoint {self.endpoint.endpoint}",
                exc_info=e,
            )
            raise ExceptionConverter.to_sandbox_exception(e) from e

    async def get_policy(self) -> NetworkPolicy:
        try:
            from opensandbox.api.egress.api.policy import get_policy
            from opensandbox.api.egress.models.network_policy import (
                NetworkPolicy as ApiNetworkPolicy,
            )
            from opensandbox.api.egress.models.policy_status_response import (
                PolicyStatusResponse,
            )
            from opensandbox.api.egress.types import Unset

            response_obj = await get_policy.asyncio_detailed(client=self._client)
            handle_api_error(response_obj, "Get egress policy")
            parsed = require_parsed(
                response_obj, PolicyStatusResponse, "Get egress policy"
            )
            policy = parsed.policy
            if isinstance(policy, Unset):
                raise SandboxApiException(
                    "Egress policy response missing policy payload",
                    status_code=int(response_obj.status_code),
                )
            if not isinstance(policy, ApiNetworkPolicy):
                raise TypeError(f"Expected NetworkPolicy, got {type(policy).__name__}")
            return NetworkPolicy.model_validate(policy.to_dict())
        except Exception as e:
            logger.debug(
                f"Failed to get egress policy from endpoint {self.endpoint.endpoint}",
                exc_info=e,
            )
            raise ExceptionConverter.to_sandbox_exception(e) from e

    async def patch_rules(self, rules: list[NetworkRule]) -> None:
        try:
            from opensandbox.api.egress.api.policy import patch_policy
            from opensandbox.api.egress.models.network_rule import (
                NetworkRule as ApiNetworkRule,
            )
            from opensandbox.api.egress.models.network_rule_action import (
                NetworkRuleAction,
            )
            from opensandbox.api.egress.types import UNSET

            response_obj = await patch_policy.asyncio_detailed(
                client=self._client,
                body=[
                    ApiNetworkRule(
                        action=NetworkRuleAction(rule.action),
                        # None here means UNSET (omit the field) in the client.
                        target=rule.target if rule.target is not None else UNSET,
                        ports=rule.ports if rule.ports is not None else UNSET,
                    )
                    for rule in rules
                ],
            )
            handle_api_error(response_obj, "Patch egress rules")
        except Exception as e:
            logger.debug(
                f"Failed to patch egress policy via endpoint {self.endpoint.endpoint}",
                exc_info=e,
            )
            raise ExceptionConverter.to_sandbox_exception(e) from e

    async def delete_rules(self, targets: list[str]) -> None:
        try:
            from opensandbox.api.egress.api.policy import delete_policy

            response_obj = await delete_policy.asyncio_detailed(
                client=self._client,
                body=list(targets),
            )
            handle_api_error(response_obj, "Delete egress rules")
        except Exception as e:
            logger.debug(
                f"Failed to delete egress rules via endpoint {self.endpoint.endpoint}",
                exc_info=e,
            )
            raise ExceptionConverter.to_sandbox_exception(e) from e
