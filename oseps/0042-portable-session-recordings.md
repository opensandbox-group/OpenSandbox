---
title: Portable Sandbox Session Recordings
authors:
  - "@yangjj-iso"
creation-date: 2026-12-01
last-updated: 2026-12-07
status: draft
---

# OSEP-0042: Portable Sandbox Session Recordings

## Summary

Let an authorized caller explicitly record a sandbox session and download a portable artifact for offline replay and review. A recording captures observed events and terminal output with bounded retention. This proposal addresses [#1286](https://github.com/opensandbox-group/OpenSandbox/issues/1286) and uses the collection primitives described in [OSEP-0019](0019-node-agent-sandbox-collection.md) where available.

OSEP-0019 covers container stdout and stderr for non-pooled Pods. A source that reuses its collection pipeline still needs an explicit session binding before it can add events to a recording. Per-command output, terminal streams and pooled workloads each need a source that can prove that binding.

## Capture and consent

Recording is disabled by default. Platform policy controls availability, data categories, storage and retention. A caller with recording permission can start or stop capture for a session it may manage. Session participants must be able to see when recording starts, what categories it includes and how long it is kept. After confirmation, capture starts at an acknowledged session boundary. Events from before the boundary are outside the recording.

Reattaching to the same active session preserves its recording state and sequence. A replacement session or sandbox generation needs fresh authorization before capture starts.

Start with platform-observed command starts and exits, managed session status and file API operation metadata. Collect terminal output only for an explicitly authorized session with a supported capture source. Terminal input, raw file contents, environment variables, authorization headers, credential material and request or response bodies are excluded from the first release. Command arguments, file paths and terminal output can still contain secrets. Limit argument and path detail by default, classify raw terminal output as sensitive before enabling it, and permit the platform to disable its export. Add optional network summaries only when egress can safely correlate the request to the same session. Limit that category to approved destination and disposition metadata. Egress must never export injected credentials, headers, query strings or payloads.

Capture is scoped to instrumented interfaces. Filesystem operations run by an arbitrary child process and traffic outside the supported egress path can escape observation. Report which sources were active and when. Treat the artifact as an observed session timeline for review and debugging.

## Event and storage model

Assign each recording a server-issued ID and a durable tenant, sandbox ID, sandbox generation and session binding. Assign every event a per-source sequence and a monotonic relative time. A recorder can produce a stable replay order across sources while retaining source order and reporting clock uncertainty. Preserve observable execution IDs and outcomes. Avoid using timestamps alone to infer cross-source causality.

Expose recording states for recording, finalizing, complete, partial, failed and expired. Apply per-recording duration, event and byte limits together with per-tenant storage quotas. The capture queue has a bounded memory budget. On storage interruption, process loss, quota exhaustion or sequence loss, report any observable gap and finalize with a partial status. Do not stall workload execution indefinitely. Seal the final manifest only after writing the available event chunks and verifying their integrity hashes. Persist metadata separately so the owner can discover a failed or partial artifact. Retries of stop and finalization should return the same result for the same recording and never reopen a sealed artifact.

Use an operator-managed encrypted store. Persist the ownership and authorization context separately from the live sandbox so access can be evaluated after sandbox deletion. At download time, enforce current tenant membership and recording export permission. Audit download and deletion using IDs, timestamps and outcomes. Keep authenticated download as the default sharing boundary and apply a bounded TTL, deletion and purge workflow to stored copies. Downloaded copies leave that lifecycle. Make that explicit during export. Server-side redaction applies before persistent storage where possible and terminal sanitization is required before formalizing shareable output.

## Portable format and replay

An export contains a versioned manifest, structured newline-delimited events, and a terminal cast when supported. Record source capabilities, gaps, time bounds, completion state, publication time and file integrity hashes in the manifest. Use an asciinema-compatible output cast for the terminal portion after approving the exact exchange format and redaction rules. Keep a structured format version independent of the CLI version so offline tools can consume known event types.

The lifecycle API should return metadata or an authenticated export stream, with machine-readable outcomes for in-progress, expired and unavailable recordings. An offline CLI can inspect a manifest or replay its cast without live sandbox access. Validate size, paths and version before consuming an artifact. Render terminal events with a safe control-sequence policy so replay cannot alter the user's clipboard, trigger terminal integrations or execute anything. Keep the export path independent of execution retries and of any future SSE resumption buffer.

## Rollout and tests

Start with one execution source and metadata-only exports. Enable terminal capture only after its consent, storage quota, redaction and rendering behavior is tested. Network attribution and an operator-approved sharing flow can follow as separate additions. Document supported runtimes, capture boundaries, schema changes and operator retention defaults.

- Verify ordering, explicit gaps, bounded capture, reattachment to the same session, fresh authorization for a replacement, resume after an interrupted upload and deterministic export after retries.
- Test cross-tenant denial, authorization changes after sandbox deletion, retention expiry, deletion, and concurrent finalization and download.
- Check that canary credentials do not appear in metadata and permitted outputs. Exercise file paths, command arguments, slow storage, malformed archives and terminal control sequences.
- For the metadata release, run a real sandbox session with a command and an observed file operation. Stop capture, delete the sandbox, and verify that the authorized export preserves the observed timeline and declares any missing sources.
- For the terminal release, repeat the workflow with an authorized terminal session and verify that offline replay renders the supported output and reports any interrupted capture.

## Review decisions

Confirm recording and export authorities, participant consent and visibility, limits and retention defaults, source coverage and the supported artifact storage and redaction contracts. Establish these before accepting a public create or recording field.
