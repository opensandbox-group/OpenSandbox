---
title: Safe Command Retries
description: Retry a background command request without starting the command twice, with the Idempotency-Key header.
---

# Safe Command Retries

If the response to a background `POST /command` is lost, the caller cannot tell whether the command started. A retry without protection can start the command twice. To make the retry safe, send an `Idempotency-Key` header.

This guide covers background commands only. A foreground request with the header returns `400`.

## Send a key

1. Generate a key before the first attempt, for example a UUID. The key is 1 to 255 printable ASCII characters.
2. Store the key with the work item that needs the command.
3. Send the key in the `Idempotency-Key` header of the background `POST /command` request.
4. If the response is lost, send the same request again with the same key.

```bash
curl -N -X POST "$EXECD/command" \
  -H "X-EXECD-ACCESS-TOKEN: $TOKEN" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: 5f0c2b8e-1d4a-4c2e-9b7a-3f6d8e2a1c90" \
  -d '{"command": "python train.py", "background": true}'
```

## Read the response

| Request | Response |
|---|---|
| First request with a key | Starts the command, as without a key |
| Same key, same request body | Starts no process. Replays `init` with the original command ID and `execution_complete`, and sets `Idempotency-Key-Replayed: true` |
| Same key, different request body | `422` with `IDEMPOTENCY_KEY_MISMATCH` |
| Same key while the first request is still starting | `409` with `IDEMPOTENCY_KEY_IN_PROGRESS`. Retry later |
| Foreground request with a key | `400` with `NOT_SUPPORTED` |

The replayed response has the same shape as the first response, so current SDKs read the command ID from it without changes. Then use `GET /command/status/{id}` and `GET /command/{id}/logs` with that ID.

A replay does not check the `cwd` again. So a retry recovers the command ID also after the working directory was removed.

## Limits

- If no process starts, execd releases the key. For example, the `cwd` does not exist or the executable is not found. A retry with the same key runs again.
- A key expires together with the command record, 24 hours after the command finishes. After that, the same key starts a new command.
- Keys are kept in memory. After an execd restart or a non-preserving runtime init, the same key starts a new command.
- When execd runs as PID 1, an execd restart also ends the old command. In other modes, for example in pool sandboxes, the old command can still run.

For the design, see [execd](/architecture/data-plane/execd#safe-retries-for-background-commands).
