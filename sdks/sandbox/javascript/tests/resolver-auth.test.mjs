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

import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import https from "node:https";
import { tmpdir } from "node:os";
import path from "node:path";
import test from "node:test";
import { fileURLToPath } from "node:url";

import { exportJWK, generateKeyPair, SignJWT } from "jose";

import {
  CREDENTIAL_HEADER,
  CredentialVaultCallerAuth,
  DEFAULT_ISSUER,
  DEFAULT_MAX_CACHE_AGE_SECONDS,
  LEEWAY_SECONDS,
  MAX_POOL_NAME_LEN,
  TTL_MAX_SECONDS,
  VerifyError,
  canonicalResolverAudience,
  isValidKid,
  verifyCredential,
} from "../dist/resolverAuth.js";

const __dirname = path.dirname(fileURLToPath(import.meta.url));
const VECTORS_PATH = path.resolve(
  __dirname,
  "../../../../components/egress/pkg/credentialvault/testdata/resolver_auth_vectors.json",
);

async function mintEs512(privateKey, kid, aud, ts) {
  return await new SignJWT({ iss: DEFAULT_ISSUER, aud, sub: "sbx-1", iat: ts - 10, exp: ts + 890, jti: "n1" })
    .setProtectedHeader({ alg: "ES512", typ: "JWT", kid })
    .sign(privateKey);
}

async function pubJwk(publicKey, kid) {
  const { kty, crv, x, y } = await exportJWK(publicKey);
  return { kty, crv, x, y, kid, alg: "ES512", use: "sig" };
}

test("shared cross-language ES512 test vectors and precheck zero-HTTP", async () => {
  const vectors = JSON.parse(readFileSync(VECTORS_PATH, "utf8"));
  const c = vectors.contract;
  assert.equal(CREDENTIAL_HEADER, c.header);
  assert.equal(DEFAULT_ISSUER, c.issuer);
  assert.equal(TTL_MAX_SECONDS, c.ttl_max_seconds);
  assert.equal(LEEWAY_SECONDS, c.leeway_seconds);
  assert.equal(MAX_POOL_NAME_LEN, c.max_pool_name_length);
  assert.equal(DEFAULT_MAX_CACHE_AGE_SECONDS, 900);

  for (const tc of vectors.audience_cases) {
    assert.equal(canonicalResolverAudience(tc.endpoint), tc.expected, tc.endpoint);
  }
  for (const bad of vectors.invalid_audience_cases) {
    assert.throws(() => canonicalResolverAudience(bad), bad);
  }
  for (const k of vectors.kid_cases.valid) assert.equal(isValidKid(k), true, k);
  for (const k of vectors.kid_cases.invalid) assert.equal(isValidKid(k), false, k);

  for (const pv of vectors.positive_vectors) {
    const sub = await verifyCredential(pv.credential, {
      jwk: vectors.keys[pv.kid],
      documentSubject: pv.document_subject,
      config: {
        jwksBase: "https://server.internal/v1/credential-vault",
        expectedIssuer: pv.expected_issuer,
        expectedAudience: pv.expected_aud,
        allowedPools: pv.allowed_pools ?? null,
      },
      now: pv.now,
    });
    assert.equal(sub, pv.document_subject, pv.name);
  }

  for (const nv of vectors.negative_vectors) {
    const cfg = {
      jwksBase: "https://server.internal/v1/credential-vault",
      expectedIssuer: nv.expected_issuer,
      expectedAudience: nv.expected_aud,
      allowedPools: nv.allowed_pools ?? null,
    };
    const jwk = nv.override_jwk ?? vectors.keys[nv.kid ?? ""];
    await assert.rejects(
      () => verifyCredential(nv.credential, { jwk, documentSubject: nv.document_subject, config: cfg, now: nv.now }),
      (err) => err instanceof VerifyError && err.code === nv.expected_error,
      nv.name,
    );

    if (nv.precheck) {
      const auth = new CredentialVaultCallerAuth({
        jwksBase: cfg.jwksBase,
        expectedIssuer: cfg.expectedIssuer,
        expectedAudience: cfg.expectedAudience,
        allowedPools: cfg.allowedPools,
        transport: async () => {
          throw new Error(`precheck ${nv.name} unexpectedly invoked HTTP transport`);
        },
      });
      await assert.rejects(
        () => auth.verifyCaller(nv.credential, { documentSubject: nv.document_subject, now: nv.now }),
        (err) => err instanceof VerifyError && err.code === nv.expected_error,
        `precheck/${nv.name}`,
      );
      await auth.close();
    }
  }
});

test("JWKSClient lifecycle, 15m refresh, 404/503, singleflight, and concurrency cap", async () => {
  const { publicKey, privateKey } = await generateKeyPair("ES512");
  const kid = "sbx.default.sbx-1.a1b2c3d4e5f6";
  const jwk = await pubJwk(publicKey, kid);
  const aud = canonicalResolverAudience("https://resolver.internal:443/");
  let nowSec = 1790000100;
  let mode = "ok";

  const auth = new CredentialVaultCallerAuth({
    jwksBase: "https://server.internal/v1/credential-vault",
    expectedAud: aud,
    now: () => nowSec,
    transport: async () => {
      if (mode === "ok") return { status: 200, body: new TextEncoder().encode(JSON.stringify({ keys: [jwk] })) };
      if (mode === "404") return { status: 404, body: new TextEncoder().encode("{}") };
      return { status: 503, body: new TextEncoder().encode("{}") };
    },
  });

  assert.equal(await auth.verifyCaller(await mintEs512(privateKey, kid, aud, nowSec), { documentSubject: "sbx-1" }), "sbx-1");
  assert.equal(auth.jwksFetchCount, 1);

  mode = "503";
  nowSec += 899;
  assert.equal(await auth.verifyCaller(await mintEs512(privateKey, kid, aud, nowSec), { documentSubject: "sbx-1" }), "sbx-1");
  assert.equal(auth.jwksFetchCount, 1);

  nowSec += 2;
  await assert.rejects(
    async () => auth.verifyCaller(await mintEs512(privateKey, kid, aud, nowSec), { documentSubject: "sbx-1" }),
    (err) => err instanceof VerifyError && err.code === "unknown_kid",
  );
  mode = "ok";
  assert.equal(await auth.verifyCaller(await mintEs512(privateKey, kid, aud, nowSec), { documentSubject: "sbx-1" }), "sbx-1");
  assert.equal(auth.jwksFetchCount, 3);

  mode = "404";
  nowSec += 901;
  await assert.rejects(
    async () => auth.verifyCaller(await mintEs512(privateKey, kid, aud, nowSec), { documentSubject: "sbx-1" }),
    (err) => err instanceof VerifyError && err.code === "unknown_kid",
  );
  await assert.rejects(
    async () => auth.verifyCaller(await mintEs512(privateKey, kid, aud, nowSec), { documentSubject: "sbx-1" }),
    (err) => err instanceof VerifyError && err.code === "unknown_kid",
  );
  assert.equal(auth.jwksFetchCount, 4);
  await auth.close();

  // Singleflight + concurrency cap.
  let active = 0;
  let maxActive = 0;
  let release;
  const gate = new Promise((r) => {
    release = r;
  });
  const conc = new CredentialVaultCallerAuth({
    jwksBase: "https://server.internal/v1/credential-vault",
    expectedAud: aud,
    maxConcurrentFetches: 2,
    now: () => nowSec,
    transport: async (url) => {
      active += 1;
      maxActive = Math.max(maxActive, active);
      await gate;
      active -= 1;
      const k = url.slice(url.lastIndexOf("/") + 1);
      return { status: 200, body: new TextEncoder().encode(JSON.stringify({ keys: [await pubJwk(publicKey, k)] })) };
    },
  });
  const kids = ["pool.p1.v1", "pool.p1.v1", "pool.p1.v1", "pool.p2.v1", "pool.p3.v1"];
  const tokens = await Promise.all(kids.map((k) => mintEs512(privateKey, k, aud, nowSec)));
  const pending = tokens.map((tok) => conc.verifyCaller(tok, { documentSubject: "sbx-1" }));
  await new Promise((r) => setTimeout(r, 40));
  release();
  assert.deepEqual(await Promise.all(pending), ["sbx-1", "sbx-1", "sbx-1", "sbx-1", "sbx-1"]);
  assert.ok(maxActive <= 2);
  assert.equal(conc.jwksFetchCount, 3);
  await conc.close();

  // Caller-supplied Set for allowedAlgs must still normalize allowedPools, default issuer, and validate alg allowlist.
  const poolKid = "pool.pool-a.v1";
  const poolJwk = await pubJwk(publicKey, poolKid);
  const poolTok = await mintEs512(privateKey, poolKid, aud, nowSec);
  const setAuth = new CredentialVaultCallerAuth({
    jwksBase: "https://server.internal/v1/credential-vault",
    expectedAud: aud,
    allowedPools: ["pool-a"],
    allowedAlgs: new Set(["ES512"]),
    now: () => nowSec,
    transport: async () => ({ status: 200, body: new TextEncoder().encode(JSON.stringify({ keys: [poolJwk] })) }),
  });
  assert.equal(await setAuth.verifyCaller(poolTok, { documentSubject: "sbx-1" }), "sbx-1");
  await setAuth.close();

  assert.equal(
    await verifyCredential(poolTok, {
      jwk: poolJwk,
      documentSubject: "sbx-1",
      config: {
        jwksBase: "https://server.internal/v1/credential-vault",
        expectedAudience: aud,
        allowedPools: null,
        allowedAlgs: new Set(["ES512"]),
      },
      now: nowSec,
    }),
    "sbx-1",
  );
  await assert.rejects(
    () =>
      verifyCredential(poolTok, {
        jwk: poolJwk,
        documentSubject: "sbx-1",
        config: {
          jwksBase: "https://server.internal/v1/credential-vault",
          expectedAudience: aud,
          allowedAlgs: new Set(["HS256"]),
        },
        now: nowSec,
      }),
    /allowedAlgs/,
  );
});

test("JWKSClient real HTTPS with CA pinning and no redirects", async () => {
  assert.throws(
    () => new CredentialVaultCallerAuth({ jwksBase: "http://s/v1", expectedAud: "credential-resolver@https://r" }),
    /https:\/\//,
  );
  const certDir = mkdtempSync(path.join(tmpdir(), "opensandbox-js-jwks-"));
  const keyPath = path.join(certDir, "server.key");
  const certPath = path.join(certDir, "server.crt");
  try {
    execFileSync("openssl", [
      "req", "-x509", "-newkey", "ec", "-pkeyopt", "ec_paramgen_curve:prime256v1",
      "-keyout", keyPath, "-out", certPath, "-days", "1", "-nodes",
      "-subj", "/CN=127.0.0.1", "-addext", "subjectAltName=IP:127.0.0.1,DNS:localhost",
    ]);
    const { publicKey, privateKey } = await generateKeyPair("ES512");
    const kid = "pool.team.a.v1";
    const jwk = await pubJwk(publicKey, kid);
    const aud = canonicalResolverAudience("https://resolver.internal");
    const nowSec = 1790000100;

    const server = https.createServer({ key: readFileSync(keyPath), cert: readFileSync(certPath) }, (req, res) => {
      if (req.url === `/v1/credential-vault/jwks/${kid}`) {
        res.writeHead(200, { "content-type": "application/json" });
        res.end(JSON.stringify({ keys: [jwk] }));
        return;
      }
      if (req.url === "/v1/credential-vault/jwks/pool.redir.v1") {
        res.writeHead(302, { location: `/v1/credential-vault/jwks/${kid}` });
        res.end();
        return;
      }
      if (req.url === "/v1/credential-vault/jwks/pool.huge.v1") {
        res.writeHead(200, { "content-type": "application/json" });
        res.end("x".repeat(1024 * 1024 + 64));
        return;
      }
      res.writeHead(404).end("{}");
    });
    await new Promise((r) => server.listen(0, "127.0.0.1", r));
    try {
      const base = `https://127.0.0.1:${server.address().port}/v1/credential-vault`;
      const tok = await mintEs512(privateKey, kid, aud, nowSec);

      const untrusted = new CredentialVaultCallerAuth({ jwksBase: base, expectedAud: aud, now: () => nowSec });
      await assert.rejects(() => untrusted.verifyCaller(tok, { documentSubject: "sbx-1" }), (e) => e instanceof VerifyError);
      await untrusted.close();

      const pinned = new CredentialVaultCallerAuth({ jwksBase: base, expectedAud: aud, caCertFile: certPath, now: () => nowSec });
      assert.equal(await pinned.verifyCaller(tok, { documentSubject: "sbx-1" }), "sbx-1");
      await assert.rejects(
        async () => pinned.verifyCaller(await mintEs512(privateKey, "pool.redir.v1", aud, nowSec), { documentSubject: "sbx-1" }),
        (e) => e instanceof VerifyError,
      );
      await assert.rejects(
        async () => pinned.verifyCaller(await mintEs512(privateKey, "pool.huge.v1", aud, nowSec), { documentSubject: "sbx-1" }),
        (e) => e instanceof VerifyError && e.code === "unknown_kid",
      );
      await pinned.close();
    } finally {
      await new Promise((r) => server.close(r));
    }
  } finally {
    rmSync(certDir, { recursive: true, force: true });
  }
});
