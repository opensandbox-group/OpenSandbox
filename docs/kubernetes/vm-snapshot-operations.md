---
title: VM snapshot runtime activation prerequisites
description: Observed runtime prerequisites and controlled acceptance sequence for the OSEP-0015 no-share path.
---

# VM snapshot runtime activation prerequisites

## VM restore execd probe before readiness

Warm prepares and verifies the snapshot artifacts. Restore still creates a Pod
for each accepted request and removes the restore scheduling gate after checking
its ownership. The standard scheduler does not bind a gated Pod; preassigning
`nodeName` would bypass that scheduler and is rejected by the restore executor.

The controller can start `/ping` while an already bound, non-host-network
Running restore Pod is not yet Ready, provided the Pod has a valid IP and its
workload container has a running container ID. The early probe has a `200ms`
deadline and is not cached. Endpoint publication still requires an authoritative
read confirming Ready, the same Pod UID, IP and running container instance, and
all existing snapshot and restore request checks. Otherwise a later reconcile
checks health again. The kubelet readiness configuration is unchanged.

The D-only canary emits `VM restore used pre-Ready execd probe` when an early
success is accepted on the endpoint publication path. Match the log by
`batchSandboxUID`, `attempt`, and `podUID`. No such event does not imply a failed
restore; readiness may have been observed first, or a speculative result may not
have been reusable. A successful Guest command through the business API checks
functionality, not latency improvement.

## VM restore polling canary

The controller watches restore Pods and also polls active `Pending` restores
once per second by default. To trial a faster fallback poll, set
`controller.snapshot.restorePollInterval: "200ms"` in Helm, or add
`--restore-poll-interval=200ms` to the manager container args in a Kustomize
overlay. The controller accepts Go durations from `200ms` to `1s`, inclusive.
Use a controller image that supports the flag. Remove the setting (or set
`1s` on the new image) to return to the default. The default chart omits the
flag so it still renders arguments compatible with older images.

The change does not affect snapshot publication waits, Pod scheduling, the
execd health gate, or the Server's own create polling. Compare both settings
using the same image, snapshot, and workload. Measure the business POST
through `202 Running` separately from controller stage timings. At `200ms`,
a continuously pending restore can schedule up to five timer-driven checks per
second before accounting for API and probe time or additional watch events.
Revert to `1s` if API `429` responses, restore errors, or sustained workqueue
backlog appear; keep the default unless latency improves without added load
problems.

Join `VM restore stage completed` events by `batchSandboxUID` and `attempt`,
and by `podUID` where present. `pod_created` also reports
`snapshotCheckDurationMs`: the preceding authoritative snapshot read, template
validation, and node-runtime checks, excluding Pod and consumer reads for
creation. `execd_healthy` records the probe that led to an endpoint write.
For earliest observed readiness and health, set `--zap-log-level=debug` in
**both** serial canary runs. Use the first `VM restore probing Ready Pod` and
first successful probe (`VM restore Ready Pod passed execd probe` or
`VM restore pre-Ready Pod passed execd probe`) for the same Pod and attempt.
An early success can precede the controller's first Ready observation. It is
logged even if readiness or another fence prevents an endpoint write. The
Pod's own `podReadyTransitionUTC` is distinct from the controller's
`readyObservedAtUTC`.
At higher concurrency, logs may be sampled; treat missing events as unmeasured.
Use the Server's existing `Running` state log to identify when it observed the
controller's success. Do not subtract kubelet and controller wall-clock
timestamps without checking clock skew.

## Shared metadata schema migration

An older SnapshotRecord CRD can lack the optional `activeRestoreReferences`
field. Older Servers can require an exact schema and reject unknown record
fields, so applying the new CRD before upgrading every shared-store consumer
can prevent those Servers from restarting or reading new records.

The compatibility rollout must first validate and deploy a bridge that accepts
both exact known schemas, reads and enforces restore references, and omits the
optional field only when its value is empty. All other schema checks and strict
API field validation remain required. Nonempty references must be persisted
unchanged before a restore is allowed; a rejected, pruned or changed reference
write is a failure, never permission to start a restore.

Acquisition must check Ready inside the repository transaction or revision CAS,
including idempotent acquisitions. Runtime status refreshes preserve all restore
references in Ready and Failed records. A Deleting record with references must
defer runtime cleanup until the consumers release them; a reconciliation pass
cannot act as an implicit release.

Inventory actual consumer images and imported modules, then roll the bridge on
the existing CRD while keeping two Server replicas available. Only after every
old consumer has exited may the shared CRD be expanded to the current schema.
Validate reference acquisition, CAS updates, delete blocking and release through
the real API before enabling dependent restores. Do not roll back to the old
codec or prune the CRD while active references remain. A bridge rollout is not
checkpoint, warm Ready or Guest-restore acceptance.

## Controller executable identity

Before updating an existing controller image, inspect the Deployment's actual
`command` and the image entrypoint. Older installations can execute `/manager`
while newer images use `/workspace/server`. A replacement layer must update the
executable selected by that installation. Verify the image file contents and
the running process's executable SHA-256 against the tested binary; a new image
tag and Ready Pod alone do not establish that the new controller code is active.
Keep the previous image available and preserve the existing Deployment settings
during a targeted update. Afterward, verify consumer retention through normal
Snapshot and BatchSandbox API operations using disposable test objects.

## Resolver file allocation

New resolver publications preserve all-zero write buffers as filesystem holes
where the filesystem supports sparse files. Logical length and every byte still
participate in the complete SHA-256 validation; trailing zero ranges are included.
Resolver files remain independent of the checkpoint source after publication.
Existing publications are not rewritten or migrated. A new snapshot published
through the normal controller and agent flow is required to validate this path.
Reduced allocation does not by itself establish Warm Ready or Guest restore.

## Isolated runtime mutation acceptance

Warm operations keep their original creation-bounded deadline. If that work
budget expires, the agent records `Failed` using a separately bounded status
request that still respects reconciler cancellation. Recorded operation IDs,
consumer finalizers and uncertain runtime resources remain protected; this
status request does not extend import, publish Ready or authorize cleanup.
An already expired Pending request is failed before reconstruction; a later
Failed reconciliation uses the existing recovery budget to verify independent
commit proof and complete owned cleanup. It never renews the import deadline.
Recovery checks the required completion marker before streaming large content,
then validates the full content and rechecks the marker before accepting it.

The agent and controller report typed preparation deadline failures as
`WARM_TIMEOUT` with the fixed message `Snapshot preparation exceeded its absolute
deadline.` This includes wrapped Go deadline errors and gRPC DeadlineExceeded.
An uncertain runtime mutation takes precedence and retains
`WARM_OPERATION_UNCERTAIN`; timeout classification never proves completion or
authorizes cleanup. Ordinary errors and cancellation retain `WARM_FAILED`.
Classification does not infer timeout from error text or elapsed wall time.
This update does not migrate historical Failed records.

### Read-only publication timing

`TestNodeWarmPublicationValidationStageTiming` measures the filesystem validation
stages against an existing completed publication. Set
`OSB_TEST_WARM_PUBLICATION_JOURNAL` to its canonical node-local publication journal
and `OSB_TEST_SNAPSHOT_UID` to the expected source UID. The test rejects unfinished
or cleanup-started publications. It runs the real path, archive, OCI and resolver
verifiers, records elapsed time and `/proc/self/io` read-byte differences, and
confirms the publication journal is unchanged. It makes no runtime or Kubernetes
mutation requests and does not prepare or restore a sandbox.

For a large source, run this opt-in test once with reduced CPU and I/O priority:

```sh
ionice -c 3 nice -n 19 ./checkpoint-agent.test \
  -test.run='^TestNodeWarmPublicationValidationStageTiming$' \
  -test.count=1 -test.v -test.timeout=15m
```

Collect Pod lifecycle and runtime-service baselines before and after the run.
Logical read bytes measure this process's filesystem reads; physical read bytes
also depend on the page cache and must not be reported as network transfer size.
Stage timing is diagnostic evidence, not a Ready or Guest-restore acceptance.

Warm publication validation checks the owned directory trees and canonical
artifact paths before reading payloads, then validates the complete resolver
inventory once alongside archive/OCI verification. It does not repeat the
cleanup-only resolver scan before that full inventory check. Final source,
runtime/BOM, disk-lease and mapping fences still apply. Publication deletion
and receipt recovery retain the complete cleanup preflight, including resolver
content verification; this read reduction does not authorize source cleanup.

Each warm publication pass runs at most two independent file verifiers at a
time: resolver validation starts with archive validation, and OCI validation
uses the next available slot. A failed check cancels the other readers and
waits for them to exit. Both the pre-Prepare and pre-Ready passes still read
and validate every representation in full. This scheduling change preserves
the creation-bounded deadline and does not reuse results across passes.

`TestNodeWarmPublicationCombinedTiming` uses the same combined file verifier
as the agent for read-only node timing. It accepts the same journal/UID
environment variables and retains the journal identity and completion checks.
Its elapsed time measures combined file verification, not end-to-end Ready.

The opt-in image cleanup, warm runtime and warm executor tests require an
explicit `OSB_TEST_ISOLATED_CONTAINERD_SOCKET` under
`/tmp/osep0015-runtime-*/containerd.sock`. The path must identify an existing
Unix socket, and its directory ancestors must be real directories. The tests
reject the shared default containerd socket before sending runtime requests.
A separate containerd namespace alone does not isolate daemon failures.

Use a dedicated daemon with separate root and state directories, then opt in
to the specific test using its `OSB_TEST_*_NAMESPACE` and evidence directory.
Prewarming imports content and owns image and lease metadata; these tests do
not create a Pod, container, task or VM. Executor acceptance uses generated
checkpoint publications and a process-local Kubernetes API and source lease
service. Its Ready result establishes component orchestration, not deployed
CR reconciliation or Guest restoration.

Keep the evidence and uncertain ownership records after a failed run. Remove
only the image and lease identities whose ownership has been verified; never
force-delete an unrelated mapping's finalizer or runtime assets.

## 2026-11-17 strict fingerprint gate

The opt-in checkpoint agent is scoped to an explicit namespace and RuntimeClass
allow-list. Its containerd paths use `/run`; the runtime/v2 shim address hash
includes the configured path string, so `/var/run` is not interchangeable for
this lookup.

Before dialing the shim, the agent validates the node-owned runtime fingerprint:
RuntimeClass, Kata commit, containerd and Firecracker versions, patch-set,
guest kernel, guest rootfs, guest agent, runtime config, and canonical CPU
feature set. Missing patch-set or guest-agent evidence fails the CR with
`RUNTIME_INCOMPATIBLE` and produces no checkpoint artifact. A workload image
digest is never accepted as the guest-agent digest.

The fingerprint also records the loaded containerd binding: handler,
configuration path, snapshotter, sandboxer, and containerd namespace. These
values are required before the shim is dialed. A RuntimeClass name that points
at the shared `kata-fc` handler cannot satisfy the no-share restore canary
contract by itself.

On November 17, 2026, v3 was deployed only to `node-221`, RuntimeClass
`kata-fc-restore-canary`, and namespace
`osep0015-runtime-20261117-strict`. A real `SandboxSnapshot` failed in one
second with `RUNTIME_INCOMPATIBLE` for missing `kataAgentDigest` and
`kataPatchSetDigest`; the test namespace and source Pod were removed afterward.

## Current acceptance boundary

As observed on November 17, 2026 at 15:56 CST, master-219 hosts the
OpenSandbox Server (`2/2` Ready) and controller (`1/1` Ready). Node-221 has
the Kata Firecracker runtime. All three existing Kata RuntimeClasses use
handler `kata-fc`. CRI reports the following effective options for that handler:

```toml
runtime_type = "io.containerd.kata.v2"
runtime_path = "/opt/kata/bin/containerd-shim-kata-v2"
snapshotter = "devmapper"
sandboxer = "podsandbox"
privileged_without_host_devices = true

[options]
ConfigPath = "/opt/kata/share/defaults/kata-containers/configuration.toml"
```

The effective Kata configuration enables `vsock_fs_daemon`. The correctly
addressed checkpoint request is rejected with
`snapshot is not supported with vsock filesystem sharing`.

The inspected deployment-branch implementation of CRI `UpdateRuntimeConfig`
handles only PodCIDR updates. `RuntimeConfig` reports configuration; it does
not register a new runtime. Adding a Kubernetes RuntimeClass alone cannot add
a handler to the loaded containerd runtime map. No supported mechanism to add
an independent handler to this running deployment was found.

::: warning Shared-node boundary
On November 17 the user explicitly authorized a controlled containerd restart
or recompilation/deployment on node-221. This exception applies to node-221;
the existing restrictions on other shared nodes and business Pod lifecycles remain.
Do not change kubelet's CRI endpoint, switch the shared default Kata
configuration, or remove business Pods to activate a test path. A temporary default-config switch can
affect concurrently created business Pods even when existing VMs keep running.
The previous temporary switch was reverted; see the
[runtime binding record](/reference/vm-snapshot-runtime-binding).
:::

## Reviewable configuration difference

The minimal Kata candidate changes one setting in a copy of node-221's
effective Firecracker configuration:

```diff
 [hypervisor.firecracker]
-vsock_fs_daemon = "/opt/kata/bin/diod"
+vsock_fs_daemon = ""
```

The copy must have its own path, for example
`/opt/kata/share/defaults/kata-containers/configuration-fc-noshare.toml`.
Keep the complete configuration and its kernel/image/binary paths; the diff
above is not a standalone configuration file. The source Alpha Pod has one
container with preinstalled execd and no volumes, init containers, or sidecars.
Clearing this field does not make arbitrary volume-bearing Pods compatible.

The candidate SHA-256 is
`d282cf9447cf5ebd0c47f684a71ff2e48720e31bc07ec2ba584d03af3f869fad`.
The restored shared default SHA-256 is
`68225a37f0f794aacfe8fb7a894306d47b1926e7ac476f82eae14d4a4c13c7f8`.
Both explicit `kata-runtime --config <candidate> env` and
`kata-runtime --config <candidate> check --no-network-checks` exited zero.
They did not create a VM and are not checkpoint/restore acceptance.

The independent handler must preserve the observed runtime path,
snapshotter and sandboxer, while selecting that independent ConfigPath.
For the reserved restore protocol its handler name must be
`kata-fc-restore-canary`; pointing a differently named RuntimeClass at the
existing shared `kata-fc` handler does not satisfy this requirement.

The following fragment was added to a copy of node-221's complete legacy
configuration, validated with `containerd config dump`, and activated by the
authorized restart at 16:01:58 CST. It is not a complete configuration:

```toml
[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.kata-fc-restore-canary]
  runtime_type = "io.containerd.kata.v2"
  runtime_path = "/opt/kata/bin/containerd-shim-kata-v2"
  snapshotter = "devmapper"
  sandboxer = "podsandbox"
  privileged_without_host_devices = true

[plugins."io.containerd.grpc.v1.cri".containerd.runtimes.kata-fc-restore-canary.options]
  ConfigPath = "/opt/kata/share/defaults/kata-containers/configuration-fc-noshare.toml"

[plugins."io.containerd.cri.v1.images".runtime_platforms.kata-fc-restore-canary]
  platform = "linux/amd64"
  snapshotter = "devmapper"
```

CRI now reports the independent handler and its no-share ConfigPath. The
shared handler still selects its original configuration. The source configuration
was restored to root:root mode 0644; its content digest is unchanged.

The first two canary checkpoints failed because Firecracker preallocated
4 GiB and 2.5 GiB memory snapshots under the node's 1.6 GiB `/run` tmpfs.
The independent no-share configuration now also sets `default_memory = 512`;
its current SHA-256 is
`0d44953f41b83bd83deff962d2536b8ab84f3a3aa0d97465ae504c54ff5972e2`.
The 512 MiB workload plus runtime overhead produced a 1 GiB memory artifact.
These sizes are evidence from this canary, not sizing guidance for arbitrary workloads.

After restart, all 16 pre-existing Running Pods (23 containers) retained
their Pod UID, containerID, restartCount, running start time and Ready state.
Server remained 2/2 Ready. The new standard Pod used the loaded handler and
reached Ready. Its checkpoint eventually succeeded at 16:13:07 CST, after the
120-second CLI deadline; do not report that CLI call as successful. A separate
archive of its completed directory exited zero and verified
`sha256:cb6120ed2ad72c4471c86f02312b7999ed8ca6b3c761aebd5c83d1960e69e8ea`,
154020241 bytes. This establishes capture/archive only; continuity and
standard-Pod restore still require the remaining acceptance steps.

## Runtime integration still to verify

The inspected containerd deployment branch has a reserved restore protocol:

- Pod annotation `io.katacontainers.experimental.restore.manifest` contains
  a manifest SHA-256 reference, not a host path.
- The manifest resides below `<CRI root>/restore-manifests/<digest hex>`;
  its content resides below `<CRI root>/artifacts/<digest hex>`.
- CRI validates the reference and prepares a session after allocating the
  new sandbox identity. CreateContainer binds the new workload identity.
- The Kata shim distinguishes sandbox restore from workload adoption. Its
  declaration validation alone does not prove cloned block-device ownership,
  content leases, independent target devices, or restored guest processes.

These are source-level binding findings, not evidence that the deployed
binary, staged content and standard Pod lifecycle work together. Do not write
directly to containerd's metadata database or replace a kubelet-owned Task.
The OpenSandbox staging/restore adapter must be bound to a passing canary.

### Source continuation after checkpoint

The checkpoint-agent pauses a running source task before the runtime checkpoint and
resumes only the task that it paused. If `Resume` fails because the TTRPC connection
has closed (for example, `ttrpc: closed`), the agent makes up to three dial attempts
to the same shim socket and retries `Resume` once if a dial succeeds, within the
30-second recovery deadline. Semantic resume errors are not retried. If recovery
fails, the agent does not publish a successful checkpoint.

A Firecracker VM save or resume acknowledgment does not prove source continuation.
In the node-221 diagnostic on 2026-11-23, the shim logged a successful capture, but
its guest-agent health check timed out during the VM pause window. The shim then
exited, all three redials failed because its socket was gone, and the original Pod
lost readiness. Verify that the same Pod and workload still respond, and that the
canary's in-memory nonce is unchanged while its journal counter advances. Do not
use raw files from a failed attempt as a Ready template.

## Acceptance after an isolated handler is available

1. Record loaded handler/ConfigPath, exact runtime and guest BOM, artifact
   store location, device/lease ownership and the unchanged business baseline.
2. Create an independent namespace and one Alpha source Pod pinned to the
   verified node. Verify execd and a memory-only nonce/monotonic counter.
3. Checkpoint and confirm the source process continues. Verify the archive
   digest, byte count and all content required for restore.
4. Restore through standard CRI-managed Pods twice. Verify the memory-only
   nonce and process continuation, distinct new identities, writable-disk
   independence and usable execd. Entry-point re-execution is not a pass.
5. Remove only the test source and restore solely from the archived content.
   Validate disposable-agent restart/reconciliation in an isolated environment.
6. Bind the production OpenSandbox RestoreExecutor and measured fingerprints
   to the verified runtime contract. Keep VM gates closed until P0 passes.
7. Complete object-store integration, WarmMapping/lease, compatible placement,
   cross-node acceptance, deletion finalizers/GC and the remaining SDK/API
   consumers. Warm must create no VM or Task.

Master-219 currently reports only `runc` and `richrunc` through CRI. It can
remain the control-plane node. If cross-node VM acceptance is intended to
include it, a compatible Kata runtime on that node is an additional prerequisite.

## Remaining live acceptance

The independent handler is active, so standard-Pod testing can continue within
the authorized boundary. Full OSEP-0015 acceptance remains incomplete until
the continuity, archive-only restore, identity, lease, placement and cleanup
checks above pass. Keep the global VM gates disabled while collecting evidence.

### Source configuration evidence

The checkpoint gate must compare the source sandbox's verbose CRI runtime
options with the currently loaded handler. It also reads that sandbox's
`/run/vc/sbs/<sandbox ID>/persist.json` through a read-only mount: the persisted
sandbox identity, Firecracker configuration, kernel and guest-image digests,
and absence of shared filesystems must match the checkpoint profile.

The strict profile requires a regular, non-symlink Kata configuration and no
`config.d` directory at all (an empty directory is evidence that a drop-in may
have existed), or Pod configuration overrides. Configuration, kernel and
image modification/change times must predate sandbox creation by at least one
second (to cover filesystem timestamp rounding), including
ctime on Linux. An updated file cannot establish the configuration of an
already running VM; recreate only the disposable source after deploying a
new configuration. Missing source evidence fails before shim access. This
does not substitute for build provenance or the remaining restore acceptance.

The controller persists the source Pod UID when it resolves a snapshot. The
checkpoint agent requires that UID to match before creating its first claim,
so a same-name Pod replacement cannot become the source by accident.

The immutable deployment boundary is the trusted host mount `KATA_EVIDENCE_ROOT`
(default `/opt/kata`, set from the chart's `kataRootPath`). Configuration and
boot assets must reside inside it. The gate also checks each parent directory
within that mount before and after hashing, so an atomic directory release
cannot substitute older pre-staged files for a running source's assets.
Keep this mount and its host ancestry stable for the source lifetime; source
creation-time asset provenance remains required for complete acceptance.

## 2026-11-17 standard Pod restore canary (phase-one and phase-two)

With the user-authorized node-221 restart, the independent `kata-fc-restore-canary` handler loaded the no-share configuration (`0d44953f41b83bd83deff962d2536b8ab84f3a3aa0d97465ae504c54ff5972e2`). A standard Pod carrying the restore manifest reached `VM snapshot loaded outcome=CONFIRMED`, guest personalization, and `CRI VM restore workload admitted`.

The phase-two workload required a checkpoint OCI index image. A diagnostic image was registered in the node-local `k8s.io` content store and the restored Pod became `1/1 Running`. Its in-memory nonce matched the source (`6b1ead97280ca2427e4fe68d8d89a040b0a70dfc42d35464a88d7af725b5343a`); the counter and journal remained consistent; hostname, machine-id, Pod IP, Pod UID, sandbox ID, and container ID were new; and `GET /ping` on execd returned HTTP 200. After deleting the source test Pod, a second restore was run sequentially and showed a distinct identity and writable marker; the second instance nonce was not separately queried before cleanup. `/run` is a 1.6 GiB tmpfs, so concurrent 1 GiB memory restores are unsafe; test instances were run one at a time.

This is runtime evidence for the reserved CRI protocol, not full OSEP-0015 production acceptance. The manifest, artifact directory, and checkpoint OCI image were hand-staged diagnostic fixtures; the archive was independently verified and extracted to a fresh `/data` directory in 166.1 seconds; measured BOM/lease ownership, production RestoreExecutor binding, WarmMapping, cross-node placement, and GC/finalizer remain incomplete. The temporary `/usr/local/bin/containerd-shim-kata-v2` symlink used to expose the installed `/opt/kata/bin` binary was removed after the probe.

Evidence: `.tmp-osep0015/verification-20261117/standard-pod-restore-20261117.json`.



## OCI checkpoint artifact staging

The OCI builder accepts both the existing nested `checkpoint/` layout and the
flat directory emitted by Kata's shim checkpoint RPC. Flat Kata input must
contain non-empty `memory`, `state`, `config.dump`, and `status.dump` files,
valid source identities, and the two raw writable-drive files declared in
`config.dump`. Missing or escaping disk paths fail before layout publication.
The complete directory is preserved in the OCI payload, so a verified backup
can be extracted and packaged without the original source directory. This
packaging step does not establish trusted profile or disk ownership evidence.

The archive extractor accepts GNU tar backups with a `.` or `./` directory
entry and legacy GNU sparse disk members. Sparse members are expanded through
Go's tar reader, preserving logical offsets and zero-filled holes. The root
entry is ignored only when it is a directory; traversal, links, special files,
invalid sparse maps, size mismatches, and digest mismatches remain rejected.
Archive compatibility does not establish runtime restore compatibility.

The trusted resolver staging directory must also contain both raw writable
drives from `config.dump`. Staging validates the checkpoint source identity and
binds each drive's guest and slot to the manifest's infra/workload declarations.
Missing disks, unsafe filenames, unsupported formats, and conflicting bindings
must fail before publishing a resolver manifest. These checks complete the local
file set; they do not supply missing build provenance or device ownership.

The node-side checkpoint agent keeps the legacy `tar.gz` archive path as its default. When `--oci-layout-root` is explicitly configured, it also emits an OCI v1 layout containing:

- an uncompressed deterministic tar blob with the complete checkpoint directory;
- a `application/vnd.containerd.container.checkpoint.config.v1+proto` blob whose protobuf `Any.Value` is `spec.dump`;
- an OCI index with the containerd checkpoint media types and runtime annotation;
- content-addressed blobs under `blobs/sha256/`, published with an atomic directory rename.

`SandboxSnapshot.status.artifactMediaType` records whether the published URI addresses an OCI index. With the checkpoint agent's OCI layout root enabled, the agent imports that layout into the configured containerd namespace using `ctr images import --no-unpack` and publishes the resulting image reference only after the import succeeds. The controller's Kubernetes restore executor then creates a deterministic standard Pod, waits for Pod Ready, and requires execd `GET /ping` to pass before marking the BatchSandbox successful.

`--restore-artifact-root` must identify the deployed CRI plugin's resolver root,
which can differ from containerd's top-level root. The current deployment uses
`/data/var/lib/containerd/io.containerd.grpc.v1.cri`. Confirm the resolver's
configured root before enabling publication; placing manifests one directory
higher produces `artifact unavailable` even when the files exist on the node.

### Optional terminal checkpoint scratch cleanup

In checkpoint-agent watch mode, `--cleanup-terminal-scratch` (default `false`)
reclaims only `<scratch-dir>/<snapshot-uid>/checkpoint` for captures created and
registered while the flag was enabled. Existing unregistered directories remain
untouched. Keep this directory tree writable only by the agent and trusted node
runtime. Archives, OCI layouts, resolver artifacts, publication journals, leases,
and Warm data remain subject to their existing lifecycle.

Cleanup requires a matching, completed publication writer record. For a failed
snapshot or an orphan, the agent checks the original CRI sandbox and workload
on the node before and after a direct execd `/ping`. It uses the literal
`EXECD_ACCESS_TOKEN` configured on the source workload when present; it does not
read Secrets or follow redirects. If recovery cannot be confirmed, the agent retains
scratch and sets `sandbox.opensandbox.io/terminal-scratch-review` on the failed
snapshot. This does not change the snapshot phase. The agent retries temporary
source read or health-check failures; it retains scratch if the original source
has been removed, replaced, or terminated. Keep archive, OCI, resolver, and
lease roots outside all `<scratch-dir>/<snapshot-uid>/checkpoint` trees.

On startup, the agent checks registered scratch directories. It can identify
an orphan only through a non-cached, all-namespace list of `sandboxsnapshots`
in the `sandbox.opensandbox.io` API group. A namespace-scoped Role does not
provide this permission; to enable orphan cleanup for such an installation,
grant `list` on this resource with a ClusterRole and ClusterRoleBinding. No
cluster-wide write permission is needed. Without that read, the startup sweep
retains potential orphans and logs the error; watched terminal snapshots still
reconcile normally. Orphan cleanup also requires a sealed writer record and a
healthy original source. Disabling the flag stops new enrollment and cleanup;
it does not restore a directory that has already been removed.

After a restore deadline, the executor deletes only the Pod belonging to the
same accepted BatchSandbox and snapshot before publishing `RESTORE_TIMEOUT`.
It rereads the request, preserves completed or changed requests, and uses Pod
UID/resourceVersion deletion preconditions. Unrelated Pods are left intact.
Deletion errors are retried before settling the request so a failed restore
cannot silently leave kubelet retrying a sandbox indefinitely.

The importer stages its temporary transport archive beside the OCI layout and
removes it after success or failure. This supports minimal agent images without
`/tmp`. Production transport uses an uncompressed GNU PAX sparse tar, because
the node's `ctr images import` rejects an outer gzip stream. The OCI payload
writer preserves all-zero extents as filesystem holes while hashing the complete
logical byte stream. GNU tar carries these holes in PAX sparse version 1.0;
the default GNU sparse member type `S` is unsuitable because containerd's OCI
importer ignores it. The OCI index, logical blob contents, digests, and checkpoint
media types remain unchanged. The image must provide GNU tar with PAX sparse
support. The layout's parent directory must be writable and have enough space
for the stored nonzero extents and tar metadata.

The controller chart now exposes an optional `checkpointAgent.restoreArtifactRoot` mount for the CRI trusted resolver root. The production watch path uses the node measurement provider: it reads the checkpoint `config.dump`, Kata `persist.json`, runtime BOM paths, and device-mapper UUID/lease evidence from the node. Missing DM UUID or lease evidence is a capability failure; `DM_NAME` is never substituted for a UUID. The file evidence adapter remains available only when `RESTORE_MANIFEST_INPUT_MODE=file` is explicitly set for a diagnostic run and cannot publish a trusted manifest. Enabling the resolver root without measured evidence, an OCI artifact store, or a containerd importer is fail-closed: the agent refuses to call the checkpoint shim and reports `CAPABILITY_NOT_SUPPORTED`.

The node measurement provider binds each checkpoint drive's `drive_N` slot to
Kata's persisted block-device index N. Checkpoint drive arrays may list workload
before infra; array position is not evidence of disk ownership and must not be
used to associate a guest with a DM device or lease.

The source snapshot key comes from the matching container's containerd metadata,
using the same socket and namespace as checkpoint/import. The container ID and
snapshotter must match before its `SnapshotKey` is accepted. `drive_N` is a
Firecracker slot and must never be substituted for a containerd snapshot key.

Containerd snapshot retention and exclusive target-device ownership are separate
proofs. When `DM_LEASE_ROOT` is configured, the checkpoint agent creates and
verifies a lease for each exact `snapshots/<snapshotter>` resource in the same
socket/namespace. It records that source-retention binding under
`DM_LEASE_ROOT/<snapshot-uid>/<measured-dm-uuid>`. Repeated snapshots of one VM
therefore retain independent evidence; they do not overwrite the first
snapshot's lease. The node provider reads only the current snapshot's evidence.
A lease entry without a resource reference is insufficient. Source retention
does not establish exclusive target-device ownership or a completed handoff.

## Node-local checkpoint image names

New checkpoint publications import an explicitly tagged, Docker-normalized name
(for example, `docker.io/osb-vm-snap/<snapshot-uid>:latest`). The exact same name
is sealed in the publication journal, exposed in `restoreImageRef`, and used by
the restore Pod. The registry portion is part of the local CRI lookup key, not
a registry dependency: restore keeps `imagePullPolicy: Never`.

Existing publications retain their recorded references. Cleanup and warm source
verification still verify the exact historical name, artifact identity and
runtime ownership; do not retag or rewrite old snapshots to fix image lookup.

## 2026-11-18 live schema and controller follow-up

The cluster's older SandboxSnapshot schema pruned `artifactMediaType`,
`restoreImageRef`, `restoreManifestDigest`, `sourcePodUID`, and seven loaded
runtime binding fields. Additive, resource-version-fenced CRD patches restored
these fields; a separate additive patch enabled BatchSandbox
`spec.restoreFromSnapshot`. The node agent alone cannot repair schema pruning.

The v10 capture/import CR reached `Succeed` in 439 seconds but lost the fields
above. After the schema correction, `snapshot-oci-schema-v11-20261118` reached
`Succeed` in 378 seconds (16:36:42–16:43:00 CST) and retained its image reference,
source Pod UID, and full runtime binding. Its OCI index is 538 bytes; that is
the index document size, not the full checkpoint size. Its accompanying archive
is 127,804,360 bytes. The node-local containerd image was read back successfully.

The deployed controller was then replaced with the current OpenSandbox binary
at the deployment's actual `/manager` command path. A first disposable restore
request on the old controller incorrectly created an ordinary Pod. Its CR and
Pod were recorded and cleaned up. On the updated controller, the second request
recognized the restore marker and failed with `RUNTIME_INCOMPATIBLE` because
the snapshot had no restore manifest. No restore Pod or endpoint was created.
This proves the missing-manifest rejection, not a successful restore.

The agent deployment still has no `--restore-artifact-root`; the v11 snapshot
therefore does not contain `restoreManifestDigest`. On node-221 both measured
source DM UUIDs are empty. The existing containerd lease list does not establish
a durable, per-device checkpoint ownership handoff. Do not fill these fields
from DM names, arbitrary lease files, or drive-slot strings to pass admission.
The source CPU template is also empty; the separate T2 issue remains deferred.
Trusted manifest publication, standard-Pod restore, restored health/endpoint,
and archive-only cold restore remain unaccepted.

During this follow-up Server remained 2/2 Ready, source Pod UID
`a91c0e3f-0e95-4edc-95df-53c5dee1caab` remained Running with zero restarts, and
node-221 containerd stayed at PID 827841 with zero service restarts. Only the
OpenSandbox controller rollout changed the observed Pod baseline. No Kata,
containerd, or Firecracker source was modified.

### Restore Pod identity gate

The node measurement provider is the trusted producer for the resolver manifest.
`Agent.ProcessSnapshot` requires its explicit trusted-provider marker before a
configured `RestoreArtifactRoot` can publish. A manually prepared file evidence
manifest leaves that marker unset and therefore fails before the runtime
checkpoint call.

The restore executor must verify an existing deterministic Pod before using its
readiness or execd health. Its controller owner must be the current BatchSandbox
UID, and its snapshot UID/generation, manifest digest, image, RuntimeClass, and
source-node placement must match the current restore request. A terminating Pod
cannot complete a restore. Template labels and annotations cannot override the
executor's ownership and snapshot identity markers. A conflicting existing Pod
fails the restore without modifying or deleting that Pod.

The measured manifest provider requires the device evidence lease ID, the
runtime-verified lease ID, and the deterministic ID for the snapshot UID and
source snapshot key to be identical. It fails closed if the snapshot UID or
lease verifier is missing. The default containerd verifier also checks the
lease's snapshot UID/key ownership labels, resource reference, and expiry. A
well-formed device evidence file alone cannot authorize manifest publication.

The local OCI restore path requires a SHA-256 manifest reference and an explicit
source node. A conflicting `nodeName` or hostname selector is rejected. The
production executor uses the manager's uncached API reader for these gates and
checks the snapshot's recorded RuntimeClass against the requested RuntimeClass
before Pod creation and again after execd responds. It rechecks the snapshot
and the same Pod UID after execd responds. A lost Ready
condition, changed Pod IP, or missing IP prevents success.

Before success, the executor publishes the existing
`sandbox.opensandbox.io/endpoints` JSON array so Server direct endpoint lookup
can reach execd. This metadata patch uses an optimistic resource-version lock.
Both endpoint publication and terminal status writes reject a replaced or
changed BatchSandbox request. A failure phase and its reason condition are
written together, under the same request fence.

Late execution results cannot overwrite an existing terminal phase or its
original conditions, including after a status update conflict. Only an explicit
retry can clear a terminal phase. Endpoint publication also rejects an already
terminal request, and its resource-version lock covers concurrent status writes.

See the [2026-11-18 local validation report](/reference/osep-0015-local-restore-validation-20261118)
for tested behavior, environment limitations, and remaining production blockers.

### Artifact cleanup implementation status

WarmMapping resources now define a namespaced node-local preparation request.
Their persisted operation binding records snapshot UID/generation, source node,
RuntimeClass, manifest and OCI descriptor. The shared snapshot cleanup gate
includes pending, ready, failed and deleting mappings, and retains the previous
binding when a request changes. Missing authoritative reads or corrupt ownership
records retain the snapshot finalizer. Install the WarmMapping CRD and list RBAC
before deploying code that uses this gate.

The local warm journal now seals the mapping UID/generation/operation, source
binding, runtime socket/namespace/snapshotter, operation-owned image/lease,
content descriptors and original absolute deadline. Atomic synced writes and a
node kernel lock preserve earlier intent and monotonic receipts across process
replacement. Corrupt or conflicting records are retained and rejected. This is
an executor prerequisite; the journal does not itself claim a mapping, verify
publication/runtime compatibility, import content, or authorize cleanup.

The warm agent now has a claim and read-only publication verification boundary.
A claim persists the consumer finalizer before reading the source, binds a live
snapshot UID/generation and uses a resource-version status update. Its absolute
deadline is bounded by the request creation time plus fifteen minutes. Existing
or partial operations are rejected rather than overwritten. Publication checks
compare the sealed journal, archive inventory, OCI index and referenced blobs,
resolver files, exact UID-bound disk leases, RuntimeClass handler, and measured
node runtime/BOM. Extra OCI transport files and malformed layout metadata fail
validation. On a non-source target, the source containerd is unreachable, so the
agent verifies the publisher's sealed shared lease evidence for every source
disk instead of querying source-local leases; it still creates its own target
image and content lease. The node executor now uses these helpers through its
manager watch.

The resource and consumer protection alone do not perform warming. Node import,
content leases and owned mapping cleanup are connected through the agent;
public warm routes and deployed acceptance remain tracked separately.
A Ready mapping must reflect verified runtime
content; it must never be used as evidence that Guest restoration succeeded.

The node warm runtime adapter reserves an operation-owned image and content
lease before reusing the existing no-unpack importer. It verifies content-store
bytes rather than trusting image metadata alone, and protects the index plus
both blobs under the content lease. Cleanup validates all ownership before
removing the exact image target and its content lease; it leaves content GC,
source disk leases, tasks and containers alone. Callers must hold the mapping
operation lock, persist the warm journal before effects, and revalidate live
Kubernetes ownership. Adapter tests do not constitute a registered warm agent
or deployed lifecycle acceptance.

The node-local warm executor now connects claim, publication verification,
durable start/completion receipts, runtime import, fresh identity checks and
Ready CAS. Ready revalidation hashes the retained publication and actual runtime
content without extending the original import deadline. Deletion and spec
changes account for the old binding before clearing it; cleanup failures retain
the consumer finalizer and explicit pending evidence. The checkpoint-agent
watcher now registers this executor, but this change has not been deployed.

The WarmMapping control-plane controller persists the consumer finalizer before
reading the source. It enforces the creation-bounded fifteen-minute timeout for
unfinished preparation, checks target node availability and source identity, and
never claims a node operation or publishes Ready. The recorded source node is
publication provenance, not a placement constraint: an unclaimed request may
target any Ready node, while the agent must still prove the sealed source
publication and matching runtime fingerprint before importing. A completed Ready
mapping does not
expire merely because the original preparation deadline passes. The agent
revalidates it every thirty seconds and when its source changes. Snapshot and
node watches include both the requested source/target and the previous binding
so a spec edit cannot hide old assets. Authoritative read failures retain the
existing status and consumer protection.

Snapshot deletion requests dependent WarmMapping deletion with UID and resource
version preconditions after persisting their consumer finalizers. A never-claimed
consumer can finish deletion in the control plane; a claimed consumer waits for
its owning node to remove only its operation-owned image and content lease.
Deleting all warm consumers does not acknowledge source-publication cleanup or
release active restore protection. A missing node retains cleanup-pending
evidence. Install the WarmMapping CRD and updated status/finalizer RBAC before
deploying the controller and agent. Namespaced agents keep namespaced mutations
and receive only read access to cluster-scoped RuntimeClasses.

Public DELETE for a VM snapshot polls the live Kubernetes API for finalizer
completion for up to 30 seconds, separately from Kubernetes request timeouts.
It returns `204` only after runtime cleanup is confirmed and the snapshot record
is removed. If cleanup is still pending it returns `409`; background
reconciliation continues without waiting in that polling loop. If the record
has already been removed by the time a later request starts, it returns `404`.
`204` does not imply that containerd collected content held by other references.

Warm commands on Linux inherit the mapping UID lock, including the no-unpack
importer and sparse tar subprocesses. A child surviving agent termination keeps
the lock until it exits. This is process exclusion, not proof that an uncertain
runtime RPC completed. A started operation without a positive completion receipt
retains `WARM_OPERATION_UNCERTAIN`; missing or corrupt journals also fail closed.
Automatic recovery of those uncertain operations remains incomplete.

Before publication preflight, a preparation-only journal records immutable
ownership with no content or runtime receipts. Verified content must be sealed
in a separate synced write before mutation start. A preflight failure can
therefore release its consumer during deletion without pretending an import
completed. A missing/corrupt journal is different: it retains protection.

Consumer protection is being connected before node artifact deletion. Restore
requests must persist their consumer finalizer before the authoritative snapshot
read. VM snapshot deletion checks persisted restore requests and restore Pods
through the uncached API reader, including requests that have not created a Pod
and terminating consumers. Read failures retain the cleanup finalizer. This
code is not deployed until the node cleanup acknowledgment path is complete.

Restore attempts use the absolute persisted deadline, including time spent
writing metadata. New restore Pods are created with an executor scheduling gate
and without a preassigned `nodeName`; the strict source-node selector preserves
node-local placement. A later reconcile revalidates the live consumer and
snapshot before removing only that gate with a Pod resource-version lock.
Deleting consumers wait for all precisely owned Pods to disappear. A delayed
Pod creation after consumer deletion remains unscheduled and cannot be activated
by an expired or deleted request. Caller-supplied scheduling gates are retained.

VM artifact deletion is being completed in stages. The local store cleanup
capability addresses the archive, interrupted archive publication, and OCI
layout by snapshot UID, including failures before status publication. It must
reject unsafe paths and preserve other snapshots. Lease cleanup must verify
the UID/key labels, deterministic lease ID, and exact snapshotter resource
before releasing a retention lease. Neither operation deletes a source Pod,
containerd task, source snapshot, or device.

These component capabilities do not by themselves complete template deletion.
The node agent now has a journal-backed cleanup acknowledgment path and shares
the uncached consumer gate. It validates configured roots and runtime context,
preflights owned paths, removes only an imported image's exact OCI target,
checks resolver manifests against UID-bound disk leases and file inventories,
and releases verified snapshot retention leases. Cleanup workers serialize on
a node-local file lock. Persisted cleanup progress allows retry after local
files have been removed but a runtime or API write failed.
On Linux, deletion synchronizes the surviving parent directory on each storage
filesystem before recording completion. A directory sync failure leaves cleanup
in progress and prevents acknowledgment; retries repeat deletion and sync.

A publication must carry the new `publisherFinished` journal receipt before
automatic cleanup is allowed. The agent writes it after publication operations
have returned successfully. It also writes the receipt if the checkpoint RPC
acknowledges completion but source `Resume` fails before any artifact or lease
is published. That snapshot remains Failed; the receipt only permits normal
UID-scoped deletion after the claim deadline and consumer checks. If the
checkpoint and any retention lease preparation have completed, a synchronous
failure in the built-in local archive or OCI publishing and verification steps
can also record the end of the writer, even at the operation deadline. After
OCI import explicitly returns success, the same receipt can record a returned
manifest input, build, or resolver staging failure. The manifest digest must
still be journaled before staging can write the final resolver paths. This
receipt neither marks the snapshot Ready nor grants cleanup before the existing
ownership, deadline and consumer checks. For a new local publication, any
preexisting output in the cleanup scope is a conflict and stops the operation
before checkpoint; a matching UID path is not sufficient evidence of ownership.
A failed or ambiguous CRI import or an unknown checkpoint RPC outcome does not
authorize cleanup. Unsealed publications remain
cleanup-pending unless their success can be verified through the sealed
publication adoption path. New read-only BatchSandbox RBAC is required for the
agent's consumer check. This code is not yet deployed or accepted against the
complete node lifecycle.

When Kubernetes starts a finalizer-protected DELETE, its metadata generation
advances once without changing the snapshot spec. The agent uses the capture
generation encoded by the UID-scoped claim to read the original journal; the
acknowledgment and compare-and-swap still use the current deletion generation.
A gap greater than one, mismatched claim, or unfinished publication does not
permit cleanup. Cleanup-oriented WarmMapping recovery uses the same capture
identity, but new warm requests still reject a deleting snapshot.

Checkpoint publication stage logs correlate the claimed snapshot UID,
operation, node, and claim deadline with OCI import, manifest input (including
BOM measurement), manifest build, its nested memory and state hashes, manifest
journal seal, and resolver staging. A stage start without a finish means its
return was not observed; it does not prove the stage consumed the entire
remaining window. Nested hash durations are part of the build duration.
These logs do not change the deadline or establish API readiness or cleanup.

The gzip archive writer favors encoding speed for large sparse checkpoint disks.
It still archives and verifies their complete logical contents; no media type,
OCI layout, archive reader, or existing artifact is changed. Capture, archive,
OCI and runtime import still count against the operation deadline.

The controller finalizer still needs deployed node cleanup acceptance, with
active restore protection and durable ownership records for partial publishes.
Do not report lifecycle garbage collection as accepted until those gates and
node tests pass. Existing releases retain their current deletion behavior until
the complete controller/agent change is deployed.

The node publication journal records the snapshot UID, generation, checkpoint
operation, node, configured roots, and image reference before the checkpoint
RPC. A checkpoint file inventory records names, sizes, and SHA-256 digests
without copying guest tokens. Bindings added before image import or resolver
publication cannot replace a previously recorded digest or file inventory.
Corrupt records and root/owner mismatches stop publication. This journal is a
prerequisite for cleanup recovery; its presence alone does not acknowledge
cleanup, authorize historical asset adoption, or complete prewarming.

With a sealed inventory, checkpoint publication checks the archive and OCI
outer digest and length during the same pass that verifies the contained
files. Resolver staging reuses the measured manifest whose digest was recorded
in the journal. It still revalidates the full source inventory and verifies
copied objects before publishing the digest-addressed directory.

Import, archive, OCI, and resolver temporary files are staged under recorded
snapshot UID and operation directories. A process exit can leave partial files,
but a replacement worker can identify that operation's residual files without
sweeping historical random temporary files. The journal also seals the
containerd socket, namespace, and snapshotter used for import and retention
leases. Changed runtime context or divergent import and restore image
references stop publication before checkpointing.

Successful VM snapshots with a complete sealed publication journal can recover
a missing publisher-completion receipt during deletion. Recovery requires a
matching observed generation, source Pod/task claim, node, artifact descriptor,
restore image and manifest digest. The agent verifies archive and OCI bytes,
the complete resolver file set, the exact imported image and both UID-bound
disk retention leases before writing the receipt. A fresh authoritative
snapshot/consumer check fences that write; normal cleanup and acknowledgment
gates still apply afterward.

This recovery does not reconstruct absent journals or checkpoint-node claims,
and does not infer completion for failed or interrupted runtime calls. Those
cases retain cleanup-pending ownership evidence. This behavior requires the
updated agent to be deployed and separately accepted on test-owned resources.

### Explicit restore continuation tests

The controller flag `--enable-restore-continuation-test` defaults to `false`.
When it is enabled and the BatchSandbox annotation
`sandbox.opensandbox.io/restore-continuation-test` is `true`, the executor uses
the supplied workload image to create a normal Pod on the recorded source node
with the selected RuntimeClass. It removes the Kata restore manifest and
containerd restore annotations. Snapshot identity, attempt, ownership,
placement, readiness, and execd `/ping` gates still apply before endpoint
publication and the successful phase transition. Changes to the continuation
annotation invalidate in-flight endpoint and status publication.

This test validates lifecycle handling after the runtime boundary. It does not
prove Guest memory/device restoration, CPU compatibility, or cold restoration
after deleting the source Pod. Record continuation results separately from
real snapshot restoration and disable the controller flag after testing.

On November 18, 2026, the explicit continuation test on node-221 reached Pod
Ready at 21:03:44 CST and BatchSandbox `Succeed` at 21:03:45 CST, following
creation at 21:03:40 CST. Execd `/ping` returned HTTP 200 and the endpoint
annotation contained the test Pod IP. The test resources were removed and the
previous controller image and arguments restored afterward. Real Guest restore
remains blocked by the CPU profile mismatch; source-deletion cold restore was
not executed.

### Public prewarming admission

The Server needs read-only Node get/list permission and WarmMapping get/list/create/delete. It cannot write warm status. Install the WarmMapping CRD/controller/agent before enabling public warm traffic. The admission request pins sandbox.opensandbox.io/warm-snapshot-uid and sandbox.opensandbox.io/warm-snapshot-generation; controller and agent must reject replaced sources before claim. Both nodes currently inspected on November 19 lack the required opensandbox.io/runtime=kata-firecracker pool label; configure approved runtime pool membership before deployed acceptance. This phase does not label shared nodes automatically.

Repeated POST of a Failed mapping returns 409 while UID/resource-version-preconditioned deletion and owned cleanup complete. Missing consumer protection is an ownership error; do not force-remove finalizers. GET reports the last verified agent observation and cannot establish current containerd availability or Guest readiness by itself.

### Foreground requests and retained verification

The node agent keeps one WarmMapping worker. A new/Pending request, an explicit
consumer deletion, or a bound spec change can cancel the parallel read-only
publication/runtime revalidation of an existing Ready mapping. The worker waits
for both readers to exit before yielding; Prepare, journal recovery and runtime
cleanup are outside that cancellation scope. An authoritative list after reader
registration covers requests that arrived before the watch notification could
reach the registered reader. It uses the configured namespace, or all namespaces
when the agent has no namespace restriction, then filters by node ownership.

Yielding preserves the last verified Ready state, original operation, completion
time, journal, images and lease. It neither reports a validation failure nor
starts cleanup. The complete retained validation restarts on a later reconcile;
partial reads never become successful hash evidence. Historical nondeleting
Failed operations do not permanently prevent retained checks, including uncertain
operations whose cleanup remains blocked. Their ordinary recovery and cleanup
reconciliation remains active.

This changes admission latency, not the original creation-bounded 900-second
deadline or the number of concurrent import workers. Other foreground work,
recovery, cleanup and reader cancellation still consume queue time. Sustained
foreground traffic can delay retained checks. GET remains the last verified
observation and does not prove present runtime/Guest availability. Deployment and
a new real sample are required before claiming the performance issue resolved.

### Prewarming disk headroom

Before the first runtime mutation, the agent measures available space on the
configured checkpoint scratch filesystem, where the owned OCI import staging
directory is created. It requires at least twice the larger of the snapshot's
artifact descriptor size and the complete verified OCI content size. The index
descriptor alone does not represent the VM payload. Insufficient space or a
failed measurement produces `Failed` / `WARM_FAILED` before image or lease
creation; the preparation-only journal can then be finalized without runtime
cleanup.

This check measures a point-in-time water mark, not a capacity reservation. It
does not measure a separately mounted containerd content filesystem. Operators
must provision and monitor both filesystems. This behavior still requires the
updated agent deployment and real CR acceptance.

### Prewarming claim recovery

The agent syncs a preparation-only ownership journal before submitting the
WarmMapping status claim. A replacement worker can resume that exact persisted
claim after a lost API response, provided all source, deadline, runtime and
consumer fences still pass. Journal failures prevent the API claim.

A status conflict may leave an unclaimed preparation journal. Deleting an
unclaimed mapping may release its consumer only after checking every journal
under that mapping UID: all must be complete preparation-only or positively
completed-cleanup records with
matching namespace, name, node, root and creation-bounded deadline. These small
audit records are retained. Unknown files, corrupt or sealed records, runtime
start evidence, and mismatched identities keep deletion blocked.

Missing journals for older claims and started runtime calls without positive
completion receipts remain fail-closed. The new ordering prevents the
claim-before-intent crash window; it does not reconstruct lost runtime history
or prove that an interrupted containerd RPC stopped.

### Prewarming runtime completion recovery

New attempts seal completion-fence protocol 1 before runtime writes. After the
main image, all content bytes and the exact content lease are verified, the last
runtime mutation creates a separate `osb-warm-completed/<operation-key>` image.
Its target matches the artifact index; its ownership labels and immutable record
hash bind the request, runtime, content inventory and deadline. Create never
overwrites an existing object. There are two images and one content lease for a
completed new attempt, with no tasks or containers.

A replacement agent holds the UID lock and revalidates the current consumer. It
can recover a missing local completion receipt only by reading this exact final
commit marker and verifying all main image, content and lease evidence. No import
or runtime mutation is replayed. A lost final Create response may be recovered
after its marker becomes visible. Once that final Create commits, every earlier
mutation has returned and the old process cannot issue future writes after losing
its inherited UID lock. Cleanup removes only the two operation-owned images and
the content lease, preserving source retention and ordinary content GC.

Unmarked, partial or legacy uncertain attempts remain cleanup-pending; a full
content inventory alone is insufficient. Missing/corrupt/foreign evidence cannot
be repaired or relabeled during adoption. This closes the final-commit/local-
receipt crash window; it does not prove quiescence for earlier interrupted RPCs.

### Prewarming missing-journal recovery

A genuinely absent current-operation warm journal can be rebuilt only when the
protocol-1 final commit image, exact main image, complete content bytes and owned
lease match an independently reverified sealed source publication and persisted
API ownership. Mutable request spec fields cannot replace the old binding.
Existing corrupt or late journals are preserved and block reconstruction.

Reconstruction syncs sealed intent, started and finished receipts separately.
Its immutable completionRecovery flag prevents a restart between saves from
falling through to import: every unfinished reconstruction must reverify the
source and final commit proof, without runtime writes. The consumer finalizer
and authoritative source binding are checked again before saving. A deleting
source is readable only for cleanup-oriented recovery while its exact snapshot
cleanup finalizer remains present. Normal import admission still rejects it.

A retained Ready mapping can recover after its original warm deadline; an expired
Pending request cannot become Ready. Failed, deleted or spec-changed mappings
use the recovered old ownership only for cleanup. Legacy/unmarked or partial
runtime effects, missing publication journals and ambiguous historical assets
remain cleanup-pending. This requires updated-agent deployment and separate
deployed API/CR acceptance; component evidence does not establish Guest restore.

### Node runtime heartbeat rollout

Node-runtime heartbeat admission implements OSEP-0015 sections 10 and 12. It uses a dedicated Lease in the checkpoint-agent deployment namespace
for each node UID and RuntimeClass, with a fixed five-minute TTL and measured
fingerprint. The lease holder and Pod owner bind the reporter identity. This
requires scoped Lease publication and read-only Node, RuntimeClass and reporter
Pod access; it does not require Node patch permission. Publish fresh compatible
records before enabling a controller that requires them. Missing, expired or
incompatible evidence blocks new restore activation; API uncertainty is retried.
The agent measures every minute and uses measurement start time for freshness.
A failed measurement cannot renew evidence and invalidates only its exactly owned
Lease. A competing live reporter or malformed/foreign record cannot be overwritten.

The controller reads Node, RuntimeClass, Lease and reporter Pod directly from the
API. It requires a Ready, schedulable node with the runtime-pool and hostname
labels, a live matching reporter UID and exact whole-fingerprint equality. The
checks run before creating the gated Pod, before removing its scheduling gate,
and after execd health before publishing an endpoint. Authoritative missing,
expired, future-dated or incompatible evidence returns RUNTIME_INCOMPATIBLE;
transport and RBAC failures remain retryable. Existing successful sandboxes are
not stopped by a later heartbeat expiry.

Set POD_NAME, POD_UID, NODE_NAME and POD_NAMESPACE through the downward API;
watch mode requires the deployment identity, even when --watch-namespace selects
another source namespace. The chart grants Lease get/create/update/delete and
reporter-Pod get only in the deployment namespace, plus read-only Node and
RuntimeClass access. The controller uses its deployment namespace for evidence
and needs RuntimeClass get and Lease get. Manual installations must add these
permissions and owner environment variables before updating the agent.

Roll out the reporter/RBAC first, verify fresh records for each admitted class,
and then roll out the gated controller. An old agent that publishes no heartbeat
will cause new restores to fail closed after the controller update. This local
implementation does not establish that either deployment step has occurred.

Source-node locality remains mandatory while artifacts and disk retention are
local. Heartbeat admission does not establish cross-node artifact availability,
Warm scheduling preference, CPU/device restore acceptance or Guest health. This
implementation phase does not authorize runtime or component redeployment.

### Restored sandbox expiration and renewal

A completed restore must continue to follow spec.expireTime without rerunning
the restore executor or rereading the original snapshot. Its terminal restore
result cannot discard the expiry timer. Pending restore polling uses the earlier
of its poll interval and TTL.

Expiration must reread an apparently expired restore consumer directly from the
API. A renewed or removed TTL is honored. Delete uses the exact UID and resource
version so concurrent renewal cannot delete the renewed sandbox. An accepted
expiration delete returns before runtime execution; existing restore-consumer
finalizers still wait for their operation deadline and precisely owned Pods.
The local lifecycle regression suite verifies terminal scheduling, pending TTL,
renewal/removal and conditional deletion races. Independent API manager tests
exercise automatic expiration and renewed deadlines. These checks do not
establish deployment acceptance or Guest restore.

### Runtime rollout preflight

Before updating a node worker, run the real node measurement path with the
proposed deployment inputs. CONTAINERD_VERSION must exactly match the CRI
Version response RuntimeVersion; a formatted ctr client/version banner is not
the same value. A mismatch must block rollout without weakening fingerprint
comparison. The read-only opt-in TestNodeRuntimePreflightLive exercises the
loaded handler, physical CPU and complete asset/BOM hashes without checkpoint,
import, Pod creation or Guest startup. Set OSB_TEST_NODE_RUNTIME_PREFLIGHT=1,
OSB_TEST_NODE_RUNTIME_CLASS, and an absolute task-owned
OSB_TEST_NODE_RUNTIME_EVIDENCE_DIR along with the actual runtime environment.
Run it on Linux with access to the existing runtime socket and asset paths.

The controller chart injects POD_NAMESPACE from metadata.namespace by default
so the heartbeat reader uses the deployment namespace. Existing explicit
POD_NAMESPACE entries in extraEnv remain supported and are not duplicated;
such an override must identify the namespace containing the trusted reporter
records, with the corresponding read permissions. Manual deployments must
configure this identity before enabling the strict reader.

### Warm claim timestamp precision

Warm claims persist their start time at whole-second precision before writing
the node journal, matching the Kubernetes metav1.Time JSON representation.
Fractional wall-clock time must not make the journal disagree with the API
after a successful claim.

A historical preparation-only journal whose start time differs solely by this
serialization truncation may account for a failed or deleting operation without
changing the journal or touching the runtime. Its complete remaining ownership
must still match. This exception only releases cleanup fences; it cannot resume
import, admit a different source/runtime, or accept sealed or started attempts.

### CRI-managed warm images

The containerd CRI image service can add `io.cri-containerd.image=managed`
asynchronously to both the operation image and its final completion image.
Warm preparation, retained verification, recovery and cleanup accept that exact
optional image label. All OpenSandbox ownership and completion labels must still
match; unknown extra labels, a different CRI label value, changed image targets,
and changed lease labels remain errors. This compatibility does not authorize
replaying or cleaning an interrupted operation that lacks its final completion
image. Preserve its journal, image, lease and consumer protection for investigation.

Warm preparation hashes imported content, checks its operation lease and sealed
digest/size metadata before creating the final completion image, then performs
a final full-byte verification. It avoids a redundant full read immediately
before that final write. Recovery and retained Ready verification still hash
all content bytes; a metadata check never substitutes for either the initial
import verification or the final completion verification.

Retained Ready verification, failed-attempt completion recovery and cleanup may
need to read multi-GiB content. Each such invocation has a fifteen-minute work
budget, capped by its caller's context, while waiting for the mapping lock is
still bounded to thirty seconds. This does not renew the persisted import
deadline: a new or resumed Pending preparation remains bounded by creation time
plus fifteen minutes. A Ready mapping is not expired merely because its original
preparation deadline passed; source, fingerprint, content and ownership checks
still have to finish before a successful revalidation.

Before a new Prepare mutates runtime metadata, it inspects the sealed image,
lease and completion identities. If no completion exists, local transport hashes
and existing runtime content hashes run as two concurrent read-only checks.
Both must finish successfully before another inspection using the parent context
allows any lease, image or import write. A failed check cancels its peer and waits
for it to exit. Missing content does not excuse corruption or a read error in
another descriptor. A completion found at either inspection requires full
completion verification without new mutations. Imported content and final
completion retain their full-byte checks and the original absolute deadline.

After a successful Prepare, publication revalidation and runtime completion/content
verification run concurrently. Both must succeed, and the publication content
inventory must match the sealed receipt, before the final source and mapping
fences and Ready status CAS. A failed branch cancels its peer; the executor waits
for both readers to exit before reporting failure or allowing later cleanup.
Publication retains its two-reader limit, so this phase can have at most two
local file readers and one runtime content reader. The original absolute deadline,
full hashes, completion checks and retained Ready rules remain unchanged. Measure
node I/O contention before relying on a deployed latency improvement.

Publication file diagnostics distinguish `publication_resolver_inventory`,
`publication_archive_inventory` and `publication_oci_inventory` for each
`publicationPass` (`initial` or `revalidate`) and warm operation identity.
Each admitted branch logs its start and actual exit, elapsed time, original
deadline budget, outcome, `admissionDelaySeconds` and `instrumentedReadBytes`.
Admission delay includes scheduling and waiting for the existing two-reader
limit; it is not a measurement of physical disk queuing. After all readers exit,
`warm publication branches joined` lists started and unstarted branches. An
unstarted branch has no successful or zero-duration span.

`instrumentedReadBytes` sums actual byte counts returned by instrumented file
readers, including a read returning both data and an error. Archive bytes are
counted before gzip decoding; decoded tar bytes are not counted again. Resolver
object readers and OCI index/config/blob/marker readers are counted independently.
This excludes unwrapped `os.ReadFile`, metadata operations, runtime RPCs and
other OS reads; it is neither total process I/O nor physical disk I/O. Counts
are isolated by branch, pass and operation. Runtime Verify does not inherit
publication counters. Calls without a publication diagnostic scope retain the
original readers and emit no publication branch diagnostics. Diagnostics do not
change scheduling, artifact reads, validation results or the absolute deadline.

On November 19, 2026, an acceptance test sent a label-only raw Images.Update
request without an image Target. The deployed containerd converted the missing
descriptor before applying the field mask and panicked, causing one systemd
restart. That test call has been removed. A separate containerd namespace does
not isolate the daemon or its RPC failures. Do not repeat this probe against a
shared runtime; runtime mutation experiments require an isolated daemon first.

### Logical restore template and RuntimeClass

`RESTORE_LOGICAL_TEMPLATE` identifies the node-owned restore template, for
example `firecracker-x86-v1`. It is separate from the Kubernetes RuntimeClass
name, for example `kata-fc-restore-canary`. The agent uses this trusted setting
for both warm publication validation and successful-publication receipt
recovery. RuntimeClass, handler, full runtime fingerprint, source workload,
measured BOM, profile evidence and complete artifact bytes remain independently
validated. A caller cannot select or override the trusted template.

If no separate logical template is configured, the node publication provider's
existing RuntimeClass default remains supported. Set the same explicit logical
template on the publishing and validating agent when these identities differ.
A missing or different configuration cannot authorize a previously published
distinct template, including during cleanup-receipt recovery.
