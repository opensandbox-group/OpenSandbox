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
import test from "node:test";

import { exportJWK, generateKeyPair, SignJWT } from "jose";

import {
  CredentialVaultCallerAuth,
  DEFAULT_ISSUER,
  VerifyError,
  canonicalResolverAudience,
} from "../dist/resolverAuth.js";

async function mintEs512(privateKey, kid, aud, ts) {
  return await new SignJWT({
    iss: DEFAULT_ISSUER,
    aud,
    sub: "sbx-1",
    iat: ts - 10,
    exp: ts + 890,
    jti: `jti-${kid}`,
  })
    .setProtectedHeader({ alg: "ES512", typ: "JWT", kid })
    .sign(privateKey);
}

async function pubJwk(publicKey, kid) {
  const { kty, crv, x, y } = await exportJWK(publicKey);
  return { kty, crv, x, y, kid, alg: "ES512", use: "sig" };
}

function deferred() {
  let resolve;
  const promise = new Promise((r) => {
    resolve = r;
  });
  return { promise, resolve };
}

function delay(ms) {
  return new Promise((resolve) => setTimeout(resolve, ms));
}

test("JWKSClient.close() immediately rejects queued acquireSlot waiters instead of hanging for fetchTimeoutSeconds", async () => {
  const { publicKey, privateKey } = await generateKeyPair("ES512");
  const aud = canonicalResolverAudience("https://resolver.internal");
  const nowSec = 1790000100;
  const started = deferred();
  const gate = deferred();

  const auth = new CredentialVaultCallerAuth({
    jwksBase: "https://server.internal/v1/credential-vault",
    expectedAud: aud,
    maxConcurrentFetches: 1,
    fetchTimeoutSeconds: 5,
    now: () => nowSec,
    transport: async (url) => {
      started.resolve();
      await gate.promise;
      const kid = url.slice(url.lastIndexOf("/") + 1);
      return {
        status: 200,
        body: new TextEncoder().encode(JSON.stringify({ keys: [await pubJwk(publicKey, kid)] })),
      };
    },
  });

  const tok1 = await mintEs512(privateKey, "pool.p1.v1", aud, nowSec);
  const tok2 = await mintEs512(privateKey, "pool.p2.v1", aud, nowSec);

  const first = auth.verifyCaller(tok1, { documentSubject: "sbx-1" });
  await started.promise;

  const queued = auth.verifyCaller(tok2, { documentSubject: "sbx-1" }).then(
    () => ({ status: "resolved" }),
    (err) => ({ status: "rejected", err }),
  );

  await auth.close();

  const race = await Promise.race([
    queued,
    delay(150).then(() => ({ status: "still_waiting" })),
  ]);

  gate.resolve();
  await first;

  assert.notEqual(
    race.status,
    "still_waiting",
    "queued waiter remained parked after auth.close()",
  );
  assert.equal(race.status, "rejected");
  assert.ok(race.err instanceof VerifyError);
  assert.equal(race.err.code, "unknown_kid");
});

test("JWKSClient.close() prevents queued waiters from starting new fetches when an active fetch completes", async () => {
  const { publicKey, privateKey } = await generateKeyPair("ES512");
  const aud = canonicalResolverAudience("https://resolver.internal");
  const nowSec = 1790000100;
  const firstStarted = deferred();
  const firstGate = deferred();
  const fetchedKids = [];

  const auth = new CredentialVaultCallerAuth({
    jwksBase: "https://server.internal/v1/credential-vault",
    expectedAud: aud,
    maxConcurrentFetches: 1,
    fetchTimeoutSeconds: 5,
    now: () => nowSec,
    transport: async (url) => {
      const kid = url.slice(url.lastIndexOf("/") + 1);
      fetchedKids.push(kid);
      if (kid === "pool.p1.v1") {
        firstStarted.resolve();
        await firstGate.promise;
      }
      return {
        status: 200,
        body: new TextEncoder().encode(JSON.stringify({ keys: [await pubJwk(publicKey, kid)] })),
      };
    },
  });

  const tok1 = await mintEs512(privateKey, "pool.p1.v1", aud, nowSec);
  const tok2 = await mintEs512(privateKey, "pool.p2.v1", aud, nowSec);

  const first = auth.verifyCaller(tok1, { documentSubject: "sbx-1" });
  await firstStarted.promise;

  const queued = auth.verifyCaller(tok2, { documentSubject: "sbx-1" }).then(
    () => ({ status: "resolved" }),
    (err) => ({ status: "rejected", err }),
  );

  await auth.close();
  firstGate.resolve();

  await first;
  const queuedResult = await Promise.race([
    queued,
    delay(150).then(() => ({ status: "still_waiting" })),
  ]);
  await delay(20);

  assert.deepEqual(
    fetchedKids,
    ["pool.p1.v1"],
    "queued waiter launched a new JWKS transport fetch after auth.close()",
  );
  assert.equal(auth.jwksFetchCount, 1);
  assert.equal(queuedResult.status, "rejected");
});
