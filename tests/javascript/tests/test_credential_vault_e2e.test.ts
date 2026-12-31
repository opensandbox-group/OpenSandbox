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

import { expect, test } from "vitest";

import { Sandbox, type Credential, type CredentialAuth, type CredentialBinding } from "@alibaba-group/opensandbox";

import { createConnectionConfig, getSandboxImage } from "./base_e2e.ts";

const DEFAULT_TARGET_HOST = "credential-vault-e2e.opensandbox.test";

const SECRET_VALUES: Record<string, string> = {
  "bearer-token": "vault-bearer-token",
  "runtime-token": "vault-runtime-token",
};

const credentialVaultTest = process.env.OPENSANDBOX_CREDENTIAL_VAULT_E2E_TARGET_IP ? test : test.skip;

// Thin JS/TS SDK Credential Vault serialization and header-injection contract test.
// Full auth-type, placeholder, and streaming matrices run in tests/python.
credentialVaultTest("credential vault create, inject, and patch contract", async () => {
  const targetIp = credentialVaultTargetIp();
  const sandbox = await createCredentialVaultSandbox(targetIp);

  try {
    const created = await sandbox.credentialVault.create({
      credentials: credentialVaultCredentials("bearer-token"),
      bindings: [
        credentialVaultBinding("bearer", "/bearer", { type: "bearer", credential: "bearer-token" }),
      ],
    });
    expect(created.revision).toBe(1);
    expect(JSON.stringify(created)).not.toContain(SECRET_VALUES["bearer-token"]);

    const bearerResp = await curlJson(sandbox, targetIp, "/bearer");
    expect(bearerResp.ok).toBe(true);
    expect(bearerResp.case).toBe("bearer");

    const patched = await sandbox.credentialVault.patch({
      expectedRevision: created.revision,
      credentials: { add: credentialVaultCredentials("runtime-token") },
      bindings: {
        add: [
          credentialVaultBinding("runtime-added", "/runtime-added", {
            type: "apiKey",
            name: "X-Runtime-Token",
            credential: "runtime-token",
          }),
        ],
      },
    });
    expect(patched.revision).toBe(2);

    const addedResp = await curlJson(sandbox, targetIp, "/runtime-added");
    expect(addedResp.ok).toBe(true);
  } finally {
    await killSandbox(sandbox);
  }
}, 5 * 60_000);

function credentialVaultTargetHost(): string {
  return process.env.OPENSANDBOX_CREDENTIAL_VAULT_E2E_TARGET_HOST ?? DEFAULT_TARGET_HOST;
}

function credentialVaultTargetIp(): string {
  const targetIp = process.env.OPENSANDBOX_CREDENTIAL_VAULT_E2E_TARGET_IP;
  if (!targetIp) {
    throw new Error("set OPENSANDBOX_CREDENTIAL_VAULT_E2E_TARGET_IP to run Credential Vault E2E");
  }
  return targetIp;
}

async function createCredentialVaultSandbox(targetIp: string): Promise<Sandbox> {
  const image = process.env.OPENSANDBOX_CREDENTIAL_VAULT_E2E_SANDBOX_IMAGE ?? getSandboxImage();
  return Sandbox.create({
    connectionConfig: createConnectionConfig(),
    image,
    resource: {
      cpu: process.env.OPENSANDBOX_E2E_SANDBOX_CPU ?? "1",
      memory: process.env.OPENSANDBOX_E2E_SANDBOX_MEMORY ?? "2Gi",
    },
    readyTimeoutSeconds: 90,
    timeoutSeconds: 5 * 60,
    networkPolicy: {
      defaultAction: "deny",
      egress: [
        { action: "allow", target: credentialVaultTargetHost() },
        { action: "allow", target: targetIp },
      ],
    },
    credentialProxy: { enabled: true },
    metadata: {
      [process.env.OPENSANDBOX_CREDENTIAL_VAULT_E2E_LABEL_KEY ?? "opensandbox.e2e"]:
        process.env.OPENSANDBOX_CREDENTIAL_VAULT_E2E_LABEL_VALUE ?? "credential-vault",
    },
  });
}

function credentialVaultCredentials(...names: string[]): Credential[] {
  return names.map((name) => ({
    name,
    source: {
      type: "inline",
      value: SECRET_VALUES[name],
    },
  }));
}

function credentialVaultBinding(
  name: string,
  path: string,
  auth: CredentialAuth,
): CredentialBinding {
  return {
    name,
    match: {
      schemes: ["http"],
      hosts: [credentialVaultTargetHost()],
      methods: ["GET"],
      paths: [path],
    },
    auth,
  };
}

async function curlJson(
  sandbox: Sandbox,
  targetIp: string,
  path: string,
): Promise<Record<string, unknown>> {
  const command =
    `curl --fail --silent --show-error --connect-timeout 5 --max-time 20 ` +
    `--resolve ${credentialVaultTargetHost()}:80:${targetIp} ` +
    `http://${credentialVaultTargetHost()}${path}`;
  for (const secret of Object.values(SECRET_VALUES)) {
    expect(command).not.toContain(secret);
  }
  const result = await sandbox.commands.run(command);
  expect(result.error).toBeUndefined();
  expect(result.exitCode).toBe(0);
  const stdout = result.logs.stdout.map((part) => part.text).join("");
  expect(stdout).not.toBe("");
  return JSON.parse(stdout) as Record<string, unknown>;
}

async function killSandbox(sandbox: Sandbox): Promise<void> {
  try {
    await sandbox.kill();
  } finally {
    await sandbox.close();
  }
}
