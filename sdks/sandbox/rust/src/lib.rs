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

//! Async Rust client for the OpenSandbox lifecycle API.
//!
//! This crate follows the public lifecycle contract in `specs/sandbox-lifecycle.yml`.

use reqwest::{RequestBuilder, StatusCode, Url};
use serde::{de::DeserializeOwned, Deserialize, Serialize};
use std::collections::BTreeMap;
use std::time::Duration;
use thiserror::Error;

pub type Result<T> = std::result::Result<T, Error>;

#[derive(Debug, Error)]
pub enum Error {
    #[error("invalid OpenSandbox URL: {0}")]
    InvalidUrl(#[from] url::ParseError),
    #[error("OpenSandbox request failed: {0}")]
    Transport(#[from] reqwest::Error),
    #[error("OpenSandbox API returned {status}: {code}: {message}")]
    Api {
        status: StatusCode,
        code: String,
        message: String,
    },
    #[error("OpenSandbox response could not be decoded: {0}")]
    Decode(#[from] serde_json::Error),
}

#[derive(Clone)]
pub struct SandboxClient {
    http: reqwest::Client,
    base_url: Url,
    api_key: Option<String>,
}

impl SandboxClient {
    pub fn new(base_url: &str) -> Result<Self> {
        SandboxClientBuilder::new(base_url).build()
    }

    pub fn builder(base_url: &str) -> SandboxClientBuilder {
        SandboxClientBuilder::new(base_url)
    }

    pub async fn create(&self, request: &CreateSandboxRequest) -> Result<Sandbox> {
        self.send(self.http.post(self.url("sandboxes")?).json(request))
            .await
    }

    pub async fn get(&self, sandbox_id: &str) -> Result<Sandbox> {
        self.send(self.http.get(self.url(&format!("sandboxes/{sandbox_id}"))?))
            .await
    }

    pub async fn delete(&self, sandbox_id: &str) -> Result<()> {
        self.send_empty(
            self.http
                .delete(self.url(&format!("sandboxes/{sandbox_id}"))?),
        )
        .await
    }

    pub async fn pause(&self, sandbox_id: &str) -> Result<()> {
        self.send_empty(
            self.http
                .post(self.url(&format!("sandboxes/{sandbox_id}/pause"))?),
        )
        .await
    }

    pub async fn resume(&self, sandbox_id: &str, timeout_seconds: Option<i64>) -> Result<()> {
        let request = ResumeSandboxRequest {
            timeout: timeout_seconds,
        };
        self.send_empty(
            self.http
                .post(self.url(&format!("sandboxes/{sandbox_id}/resume"))?)
                .json(&request),
        )
        .await
    }

    pub async fn renew_expiration(&self, sandbox_id: &str, expires_at: &str) -> Result<String> {
        let request = RenewSandboxExpirationRequest {
            expires_at: expires_at.to_owned(),
        };
        let response: RenewSandboxExpirationResponse = self
            .send(
                self.http
                    .post(self.url(&format!("sandboxes/{sandbox_id}/renew-expiration"))?)
                    .json(&request),
            )
            .await?;
        Ok(response.expires_at)
    }

    pub async fn endpoint(&self, sandbox_id: &str, port: u16) -> Result<Endpoint> {
        self.send(
            self.http
                .get(self.url(&format!("sandboxes/{sandbox_id}/endpoints/{port}"))?),
        )
        .await
    }

    fn url(&self, path: &str) -> Result<Url> {
        Ok(self.base_url.join(path)?)
    }

    async fn send<T: DeserializeOwned>(&self, request: RequestBuilder) -> Result<T> {
        let response = self.authorize(request).send().await?;
        let status = response.status();
        let body = response.bytes().await?;
        if !status.is_success() {
            return Err(api_error(status, &body));
        }
        Ok(serde_json::from_slice(&body)?)
    }

    async fn send_empty(&self, request: RequestBuilder) -> Result<()> {
        let response = self.authorize(request).send().await?;
        let status = response.status();
        if !status.is_success() {
            let body = response.bytes().await?;
            return Err(api_error(status, &body));
        }
        Ok(())
    }

    fn authorize(&self, request: RequestBuilder) -> RequestBuilder {
        match &self.api_key {
            Some(api_key) => request.header("OPEN-SANDBOX-API-KEY", api_key),
            None => request,
        }
    }
}

pub struct SandboxClientBuilder {
    base_url: String,
    api_key: Option<String>,
    timeout: Duration,
}

impl SandboxClientBuilder {
    pub fn new(base_url: &str) -> Self {
        Self {
            base_url: base_url.to_owned(),
            api_key: None,
            timeout: Duration::from_secs(60),
        }
    }

    pub fn api_key(mut self, api_key: impl Into<String>) -> Self {
        self.api_key = Some(api_key.into());
        self
    }

    pub fn timeout(mut self, timeout: Duration) -> Self {
        self.timeout = timeout;
        self
    }

    pub fn build(self) -> Result<SandboxClient> {
        let mut base = self.base_url;
        if !base.ends_with('/') {
            base.push('/');
        }
        let base_url = Url::parse(&base)?;
        let http = reqwest::Client::builder().timeout(self.timeout).build()?;
        Ok(SandboxClient {
            http,
            base_url,
            api_key: self.api_key,
        })
    }
}

fn api_error(status: StatusCode, body: &[u8]) -> Error {
    #[derive(Deserialize)]
    struct ErrorResponse {
        code: Option<String>,
        message: Option<String>,
    }
    let parsed = serde_json::from_slice::<ErrorResponse>(body).ok();
    Error::Api {
        status,
        code: parsed
            .as_ref()
            .and_then(|value| value.code.clone())
            .unwrap_or_else(|| "HTTP_ERROR".to_owned()),
        message: parsed
            .and_then(|value| value.message)
            .unwrap_or_else(|| String::from_utf8_lossy(body).into_owned()),
    }
}

#[derive(Debug, Clone, Default, Serialize)]
#[serde(rename_all = "camelCase")]
pub struct CreateSandboxRequest {
    #[serde(skip_serializing_if = "Option::is_none")]
    pub image: Option<ImageSpec>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub snapshot_id: Option<String>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub timeout: Option<i64>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub resource_limits: Option<BTreeMap<String, String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub resource_requests: Option<BTreeMap<String, String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub env: Option<BTreeMap<String, String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub metadata: Option<BTreeMap<String, String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub entrypoint: Option<Vec<String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub secure_access: Option<bool>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub extensions: Option<BTreeMap<String, String>>,
}

impl CreateSandboxRequest {
    pub fn from_image(uri: impl Into<String>) -> Self {
        Self {
            image: Some(ImageSpec {
                uri: uri.into(),
                auth: None,
            }),
            ..Self::default()
        }
    }

    pub fn entrypoint(mut self, entrypoint: impl IntoIterator<Item = impl Into<String>>) -> Self {
        self.entrypoint = Some(entrypoint.into_iter().map(Into::into).collect());
        self
    }

    pub fn timeout_seconds(mut self, timeout: i64) -> Self {
        self.timeout = Some(timeout);
        self
    }

    pub fn resource_limits(
        mut self,
        resource_limits: impl IntoIterator<Item = (impl Into<String>, impl Into<String>)>,
    ) -> Self {
        self.resource_limits = Some(
            resource_limits
                .into_iter()
                .map(|(key, value)| (key.into(), value.into()))
                .collect(),
        );
        self
    }
}

#[derive(Debug, Clone, Serialize)]
pub struct ImageSpec {
    pub uri: String,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub auth: Option<ImageAuth>,
}

#[derive(Debug, Clone, Serialize)]
pub struct ImageAuth {
    pub username: String,
    pub password: String,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct Sandbox {
    pub id: String,
    pub status: SandboxStatus,
    #[serde(default)]
    pub metadata: BTreeMap<String, String>,
    #[serde(default)]
    pub extensions: BTreeMap<String, String>,
    pub platform: Option<PlatformSpec>,
    pub expires_at: Option<String>,
    pub created_at: Option<String>,
    pub entrypoint: Option<Vec<String>>,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
pub struct SandboxStatus {
    pub state: String,
    pub reason: Option<String>,
    pub message: Option<String>,
    pub last_transition_at: Option<String>,
}

#[derive(Debug, Clone, Deserialize)]
pub struct PlatformSpec {
    pub os: String,
    pub arch: String,
}

#[derive(Debug, Clone, Serialize)]
struct ResumeSandboxRequest {
    #[serde(skip_serializing_if = "Option::is_none")]
    timeout: Option<i64>,
}

#[derive(Debug, Clone, Serialize)]
#[serde(rename_all = "camelCase")]
struct RenewSandboxExpirationRequest {
    expires_at: String,
}

#[derive(Debug, Clone, Deserialize)]
#[serde(rename_all = "camelCase")]
struct RenewSandboxExpirationResponse {
    expires_at: String,
}

#[derive(Debug, Clone, Deserialize)]
pub struct Endpoint {
    pub endpoint: String,
    #[serde(default)]
    pub headers: BTreeMap<String, String>,
}
