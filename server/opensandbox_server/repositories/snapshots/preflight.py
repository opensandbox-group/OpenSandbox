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

"""Read-only schema and authorization checks before shared metadata is opened."""

from kubernetes import client, config as kube_config

from opensandbox_server.config import AppConfig
from opensandbox_server.repositories.snapshots.kubernetes_api import (
    GROUP,
    VERSION,
    PLURAL,
    KubernetesSnapshotAPI,
)
from opensandbox_server.repositories.snapshots.serialization import metadata_spec_schema

VERBS = ("get", "list", "create", "update", "delete")


def _resolve(schema: dict, document: dict) -> dict:
    if "$ref" in schema:
        ref = schema["$ref"]
        if not isinstance(ref, str) or not ref.startswith("#/"):
            raise ValueError("Unsupported schema reference")
        resolved = document
        for key in ref[2:].split("/"):
            resolved = resolved[key.replace("~1", "/").replace("~0", "~")]
        return _resolve(resolved, document)
    if "anyOf" in schema:
        choices = [part for part in schema["anyOf"] if part.get("type") != "null"]
        if len(choices) != 1:
            raise ValueError("Unsupported metadata schema union")
        return _resolve(choices[0], document)
    return schema


def _check_schema(actual: dict, expected: dict, document: dict, contract: dict) -> None:
    actual, expected = _resolve(actual, document), _resolve(expected, contract)
    if actual.get("x-kubernetes-preserve-unknown-fields"):
        raise ValueError("Unstructured metadata schema")
    if actual.get("type") != expected.get("type"):
        raise ValueError("Metadata schema type mismatch")
    if "enum" in expected and set(actual.get("enum", [])) != set(expected["enum"]):
        raise ValueError("Metadata schema enum mismatch")
    if expected.get("format") == "date-time" and actual.get("format") != "date-time":
        raise ValueError("Metadata schema timestamp mismatch")
    if set(actual.get("required", [])) != set(expected.get("required", [])):
        raise ValueError("Metadata schema required fields mismatch")
    actual_props, expected_props = actual.get("properties", {}), expected.get("properties", {})
    if set(actual_props) != set(expected_props):
        raise ValueError("Metadata schema properties mismatch")
    for name, field in expected_props.items():
        _check_schema(actual_props[name], field, document, contract)
    if expected.get("type") == "array":
        if not isinstance(actual.get("items"), dict):
            raise ValueError("Metadata schema array items missing")
        _check_schema(actual["items"], expected["items"], document, contract)
    expected_map = expected.get("additionalProperties")
    if isinstance(expected_map, dict):
        actual_map = actual.get("additionalProperties")
        if not isinstance(actual_map, dict):
            raise ValueError("Metadata schema map mismatch")
        _check_schema(actual_map, expected_map, document, contract)
    elif actual.get("additionalProperties") not in (None, False):
        raise ValueError("Metadata schema allows unknown fields")
    for constraint in ("minLength", "minimum"):
        if constraint in expected and actual.get(constraint, float("-inf")) < expected[constraint]:
            raise ValueError("Metadata schema validation mismatch")
    if "exclusiveMinimum" in expected:
        minimum = actual.get("minimum", float("-inf"))
        if minimum <= expected["exclusiveMinimum"] and not (
            minimum == expected["exclusiveMinimum"] and actual.get("exclusiveMinimum") is True
        ):
            raise ValueError("Metadata schema positive resource constraint missing")


def validate_snapshot_metadata_api(api_client, authorization, namespace: str) -> None:
    """Fail closed without creating any resource or invoking a runtime operation."""

    def read(path):
        return api_client.call_api(
            path,
            "GET",
            response_type="object",
            auth_settings=["BearerToken"],
            _return_http_data_only=True,
            _request_timeout=(5, 15),
            header_params={"Accept": "application/json"},
        )

    try:
        discovery = read(f"/apis/{GROUP}/{VERSION}")
        resources = [item for item in discovery["resources"] if item.get("name") == PLURAL]
        if (
            len(resources) != 1
            or resources[0].get("kind") != "SnapshotRecord"
            or resources[0].get("namespaced") is not True
            or not set(VERBS).issubset(resources[0].get("verbs", []))
        ):
            raise ValueError("SnapshotRecord resource is missing or incompatible")
        document = read(f"/openapi/v3/apis/{GROUP}/{VERSION}")
        gvk = {"group": GROUP, "version": VERSION, "kind": "SnapshotRecord"}
        schemas = [
            schema
            for schema in document["components"]["schemas"].values()
            if gvk in schema.get("x-kubernetes-group-version-kind", [])
        ]
        if len(schemas) != 1:
            raise ValueError("SnapshotRecord schema is missing or ambiguous")
        contract = metadata_spec_schema()
        schema = _resolve(schemas[0]["properties"]["spec"], document)
        if "activeRestoreReferences" not in schema.get("properties", {}):
            # The sole supported legacy contract predates this optional field.
            # All remaining properties and constraints still pass the same checks.
            contract["properties"].pop("activeRestoreReferences")
        _check_schema(schema, contract, document, contract)
    except Exception as exc:
        raise RuntimeError("Kubernetes SnapshotRecord schema preflight failed") from exc

    for verb in VERBS:
        try:
            result = authorization.create_self_subject_access_review(
                client.V1SelfSubjectAccessReview(
                    spec=client.V1SelfSubjectAccessReviewSpec(
                        resource_attributes=client.V1ResourceAttributes(
                            namespace=namespace,
                            group=GROUP,
                            version=VERSION,
                            resource=PLURAL,
                            verb=verb,
                        ),
                    )
                ),
                _request_timeout=(5, 15),
            )
            status = result.status
            if (
                status is None
                or status.allowed is not True
                or status.denied is True
                or status.evaluation_error
            ):
                raise ValueError(f"Permission {verb} was denied or could not be determined")
        except Exception as exc:
            raise RuntimeError(
                f"Kubernetes SnapshotRecord permission preflight failed: {verb}"
            ) from exc


def create_checked_kubernetes_api(config: AppConfig) -> KubernetesSnapshotAPI:
    k8s = config.kubernetes
    if config.runtime.type != "kubernetes" or k8s is None or not k8s.namespace:
        raise ValueError("Shared metadata requires Kubernetes runtime and explicit namespace")
    configuration = client.Configuration()
    if k8s.kubeconfig_path:
        kube_config.load_kube_config(
            config_file=k8s.kubeconfig_path, client_configuration=configuration
        )
    else:
        kube_config.load_incluster_config(client_configuration=configuration)
    api_client = client.ApiClient(configuration)
    try:
        validate_snapshot_metadata_api(
            api_client, client.AuthorizationV1Api(api_client), k8s.namespace
        )
        return KubernetesSnapshotAPI(client.CustomObjectsApi(api_client), k8s.namespace)
    except Exception:
        api_client.close()
        raise
