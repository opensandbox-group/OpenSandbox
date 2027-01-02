# Kubernetes gVisor network isolation

OpenSandbox Kubernetes sandboxes can use a gVisor RuntimeClass. The runtime provides a user-space kernel boundary. Kubernetes NetworkPolicy and the OpenSandbox egress sidecar are separate controls.

## Required validation

Before treating a deployment as isolated, verify all of the following from a newly created sandbox.

- Direct access to metadata endpoints is denied.
- Direct access to model and control-plane listeners is denied.
- The configured proxy path succeeds.
- The sandbox cannot bypass the proxy by using a literal IP address.

A NetworkPolicy object being present does not prove that a cloud metadata endpoint is blocked. Some CNI and cloud metadata paths bypass the host forwarding chains used by ordinary policy enforcement.

## OpenSandbox 1.3.1 limitation

The Kubernetes BatchSandbox provider creates an egress sidecar when a sandbox request includes a network policy. The server rejects that combination when the configured secure runtime is gVisor because the egress sidecar requires nftables capabilities that gVisor does not provide. A deployment that uses an external NetworkPolicy with networkPolicyManagement: Unmanaged must perform the metadata check above and must not claim complete egress isolation until it passes.

Operators should use a supported managed egress configuration, add a runtime-specific metadata control, or reject the deployment when the required boundary cannot be enforced. Do not rely on a proxy-only NetworkPolicy as protection for cloud metadata.

Set `kubernetes.metadata_isolation_required = true` to fail closed when the selected runtime cannot provide this boundary. In the current release, enabling this setting with gVisor rejects sandbox creation until a supported metadata control is configured.
