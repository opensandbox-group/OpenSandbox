// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

use opensandbox::{CreateSandboxRequest, Error, SandboxClient};
use serde_json::json;
use wiremock::matchers::{body_json, header, method, path};
use wiremock::{Mock, MockServer, ResponseTemplate};

#[tokio::test]
async fn create_serializes_request_and_authenticates() {
    let server = MockServer::start().await;
    Mock::given(method("POST"))
        .and(path("/v1/sandboxes"))
        .and(header("OPEN-SANDBOX-API-KEY", "secret"))
        .and(body_json(json!({
            "image": {"uri": "python:3.11"},
            "timeout": 600,
            "resourceLimits": {"cpu": "500m", "memory": "512Mi"},
            "entrypoint": ["python", "-c", "print('hello')"]
        })))
        .respond_with(ResponseTemplate::new(201).set_body_json(json!({
            "id": "sbx-1",
            "status": {"state": "Running"},
            "metadata": {},
            "extensions": {},
            "createdAt": "2026-12-21T00:00:00Z"
        })))
        .mount(&server)
        .await;

    let client = SandboxClient::builder(&format!("{}/v1", server.uri()))
        .api_key("secret")
        .build()
        .unwrap();

    let sandbox = client
        .create(
            &CreateSandboxRequest::from_image("python:3.11")
                .entrypoint(["python", "-c", "print('hello')"])
                .timeout_seconds(600)
                .resource_limits([("cpu", "500m"), ("memory", "512Mi")]),
        )
        .await
        .unwrap();

    assert_eq!(sandbox.id, "sbx-1");
    assert_eq!(sandbox.status.state, "Running");
}

#[tokio::test]
async fn lifecycle_and_endpoint_paths_are_mapped() {
    let server = MockServer::start().await;
    for (method_name, endpoint) in [
        ("GET", "/v1/sandboxes/sbx-1"),
        ("POST", "/v1/sandboxes/sbx-1/pause"),
        ("POST", "/v1/sandboxes/sbx-1/resume"),
        ("DELETE", "/v1/sandboxes/sbx-1"),
    ] {
        let response = if method_name == "GET" {
            ResponseTemplate::new(200).set_body_json(json!({
                "id": "sbx-1", "status": {"state": "Paused"}
            }))
        } else {
            ResponseTemplate::new(if method_name == "DELETE" { 204 } else { 202 })
        };
        Mock::given(method(method_name))
            .and(path(endpoint))
            .respond_with(response)
            .mount(&server)
            .await;
    }
    Mock::given(method("GET"))
        .and(path("/v1/sandboxes/sbx-1/endpoints/8080"))
        .respond_with(ResponseTemplate::new(200).set_body_json(json!({
            "endpoint": "http://localhost:18080", "headers": {"X-Test": "value"}
        })))
        .mount(&server)
        .await;

    let client = SandboxClient::new(&format!("{}/v1", server.uri())).unwrap();
    let sandbox = client.get("sbx-1").await.unwrap();
    assert_eq!(sandbox.status.state, "Paused");
    client.pause("sbx-1").await.unwrap();
    client.resume("sbx-1", Some(600)).await.unwrap();
    client.delete("sbx-1").await.unwrap();
    let endpoint = client.endpoint("sbx-1", 8080).await.unwrap();
    assert_eq!(endpoint.headers["X-Test"], "value");
}

#[tokio::test]
async fn api_error_preserves_code_and_message() {
    let server = MockServer::start().await;
    Mock::given(method("GET"))
        .and(path("/v1/sandboxes/missing"))
        .respond_with(ResponseTemplate::new(404).set_body_json(json!({
            "code": "NOT_FOUND", "message": "sandbox missing"
        })))
        .mount(&server)
        .await;

    let client = SandboxClient::new(&format!("{}/v1", server.uri())).unwrap();
    let error = client.get("missing").await.unwrap_err();
    assert!(matches!(
        error,
        Error::Api { status, code, message }
            if status == reqwest::StatusCode::NOT_FOUND
                && code == "NOT_FOUND"
                && message == "sandbox missing"
    ));
}
