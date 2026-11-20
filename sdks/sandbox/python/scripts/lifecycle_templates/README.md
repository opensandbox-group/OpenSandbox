# Lifecycle client template

`endpoint_module.py.jinja` follows the upstream template from the locked
`openapi-python-client==0.28.0`. The only behavioral override preserves the
existing snapshot DELETE decoder: all HTTP errors attempt `ErrorResponse`
decoding, while invalid or non-JSON error bodies leave the raw response available
to the SDK response handler. This retains HTTP status, request ID, and business
error codes for the synchronous and asynchronous SDKs.

`generate_sandbox_lifecycle_api()` selects this directory automatically. When
upgrading the generator, compare the upstream template and rerun
`tests/test_vm_snapshot_contract.py`, including its transport-level deletion
error cases. Other endpoints use upstream response generation unchanged.
