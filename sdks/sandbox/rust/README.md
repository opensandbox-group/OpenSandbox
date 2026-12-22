# OpenSandbox Rust SDK

Async Rust client for the OpenSandbox lifecycle API.

## Status

This is the initial SDK slice. It covers lifecycle operations and endpoint lookup. Pool/Redis, execd streaming, MCP, Code Interpreter, and advanced Egress helpers are planned follow-ups.

## Usage

```rust
use opensandbox::{CreateSandboxRequest, SandboxClient};

#[tokio::main]
async fn main() -> Result<(), opensandbox::Error> {
    let client = SandboxClient::builder("http://localhost:8080/v1")
        .api_key("your-api-key")
        .build()?;

    let sandbox = client
        .create(
            &CreateSandboxRequest::from_image("python:3.11")
                .entrypoint(["python", "-c", "print('hello')"])
                .timeout_seconds(600)
                .resource_limits([("cpu", "500m"), ("memory", "512Mi")]),
        )
        .await?;

    println!("created {}", sandbox.id);
    client.delete(&sandbox.id).await?;
    Ok(())
}
```

The client uses the `OPEN-SANDBOX-API-KEY` header and follows the lifecycle contract in `specs/sandbox-lifecycle.yml`.
