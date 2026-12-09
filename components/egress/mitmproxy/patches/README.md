# Vendored mitmproxy patches

The egress image applies every `*.patch` in this directory to the installed
mitmproxy package during the Docker build (`components/egress/Dockerfile`).
Patches are std unified diffs applied with `patch -p1` against the package
directory, so they only stay valid for the exact mitmproxy version pinned in
`../requirements-mitmproxy.txt`. When that pin changes, re-verify each patch
against the new upstream source and regenerate it if the context drifted.

| Patch | Upstream behavior | Why we patch it |
|---|---|---|
| `close-client-connection-on-upstream-error.patch` | After an upstream failure, mitmproxy sends a locally generated 502 and keeps the client connection reusable. | Keep-alive HTTP/2 clients (e.g. Go's `http2.Transport`) never re-dial: the dead server connection stays cached for that client connection, so every retry fails in milliseconds and the daemon is stuck in a permanent 502 loop until restart ([#3510](https://github.com/opensandbox-group/OpenSandbox/issues/3510)). The patch closes the client connection after the error response; HTTP/1.1 already did this and the extra command is idempotent. |
