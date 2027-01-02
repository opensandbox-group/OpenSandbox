/*
 * Copyright 2026 The OpenSandbox Authors
 *
 * Licensed under the Apache License, Version 2.0 (the "License");
 * you may not use this file except in compliance with the License.
 * You may obtain a copy of the License at
 *
 *     http://www.apache.org/licenses/LICENSE-2.0
 *
 * Unless required by applicable law or agreed to in writing, software
 * distributed under the License is distributed on an "AS IS" BASIS,
 * WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
 * See the License for the specific language governing permissions and
 * limitations under the License.
 */

package com.alibaba.opensandbox.e2e;

import static org.junit.jupiter.api.Assertions.*;

import com.alibaba.opensandbox.sandbox.Sandbox;
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.Execution;
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.OutputMessage;
import com.alibaba.opensandbox.sandbox.domain.models.execd.executions.RunCommandRequest;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.Credential;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CredentialAuth;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CredentialBinding;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CredentialBindingMutationSet;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CredentialMatch;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CredentialMutationSet;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CredentialProxyConfig;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CredentialVaultCreateRequest;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CredentialVaultPatchRequest;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.CredentialVaultState;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkPolicy;
import com.alibaba.opensandbox.sandbox.domain.models.sandboxes.NetworkRule;
import java.time.Duration;
import java.util.HashMap;
import java.util.List;
import java.util.Map;
import java.util.concurrent.TimeUnit;
import java.util.stream.Collectors;
import org.junit.jupiter.api.Assumptions;
import org.junit.jupiter.api.DisplayName;
import org.junit.jupiter.api.Tag;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.api.Timeout;

/**
 * Thin JVM/Kotlin SDK Credential Vault serialization and header-injection contract test. Full
 * auth-type, placeholder, and streaming matrices run in tests/python.
 */
@Tag("e2e")
@DisplayName("Credential Vault SDK Contract Test (JVM/Kotlin SDK)")
class CredentialVaultE2ETest extends BaseE2ETest {

    private static final String DEFAULT_TARGET_HOST = "credential-vault-e2e.opensandbox.test";
    private static final Map<String, String> SECRET_VALUES =
            Map.of(
                    "bearer-token", "vault-bearer-token",
                    "runtime-token", "vault-runtime-token");

    @Test
    @Timeout(value = 5, unit = TimeUnit.MINUTES)
    void credentialVaultCreateInjectAndPatchContract() {
        String targetIp = credentialVaultTargetIp();
        Sandbox sandbox = createCredentialVaultSandbox(targetIp);

        try {
            CredentialVaultState created =
                    sandbox.credentialVault()
                            .create(
                                    CredentialVaultCreateRequest.builder()
                                            .credentials(List.of(credential("bearer-token")))
                                            .bindings(
                                                    List.of(
                                                            binding(
                                                                    "bearer",
                                                                    "/bearer",
                                                                    CredentialAuth.bearer(
                                                                            "bearer-token"))))
                                            .build());
            assertEquals(1, created.getRevision());

            String bearerPayload = curlJson(sandbox, targetIp, "/bearer");
            assertTrue(bearerPayload.contains("\"ok\":true"), bearerPayload);
            assertTrue(bearerPayload.contains("\"case\":\"bearer\""), bearerPayload);

            CredentialVaultState patched =
                    sandbox.credentialVault()
                            .patch(
                                    CredentialVaultPatchRequest.builder()
                                            .expectedRevision(created.getRevision())
                                            .credentials(
                                                    CredentialMutationSet.builder()
                                                            .add(
                                                                    List.of(
                                                                            credential(
                                                                                    "runtime-token")))
                                                            .build())
                                            .bindings(
                                                    CredentialBindingMutationSet.builder()
                                                            .add(
                                                                    List.of(
                                                                            binding(
                                                                                    "runtime-added",
                                                                                    "/runtime-added",
                                                                                    CredentialAuth
                                                                                            .apiKey(
                                                                                                    "X-Runtime-Token",
                                                                                                    "runtime-token"))))
                                                            .build())
                                            .build());
            assertEquals(2, patched.getRevision());

            String addedPayload = curlJson(sandbox, targetIp, "/runtime-added");
            assertTrue(addedPayload.contains("\"ok\":true"), addedPayload);
        } finally {
            killSandbox(sandbox);
        }
    }

    private Sandbox createCredentialVaultSandbox(String targetIp) {
        String image =
                envOrDefault("OPENSANDBOX_CREDENTIAL_VAULT_E2E_SANDBOX_IMAGE", getSandboxImage());
        Map<String, String> resource = new HashMap<>();
        resource.put("cpu", envOrDefault("OPENSANDBOX_E2E_SANDBOX_CPU", "1"));
        resource.put("memory", envOrDefault("OPENSANDBOX_E2E_SANDBOX_MEMORY", "2Gi"));

        NetworkPolicy networkPolicy =
                NetworkPolicy.builder()
                        .defaultAction(NetworkPolicy.DefaultAction.DENY)
                        .addEgress(
                                NetworkRule.builder()
                                        .action(NetworkRule.Action.ALLOW)
                                        .target(credentialVaultTargetHost())
                                        .build())
                        .addEgress(
                                NetworkRule.builder()
                                        .action(NetworkRule.Action.ALLOW)
                                        .target(targetIp)
                                        .build())
                        .build();

        return Sandbox.builder()
                .connectionConfig(sharedConnectionConfig)
                .image(image)
                .resource(resource)
                .readyTimeout(Duration.ofSeconds(90))
                .timeout(Duration.ofMinutes(5))
                .networkPolicy(networkPolicy)
                .credentialProxy(CredentialProxyConfig.builder().enabled(true).build())
                .metadata(
                        Map.of(
                                envOrDefault(
                                        "OPENSANDBOX_CREDENTIAL_VAULT_E2E_LABEL_KEY",
                                        "opensandbox.e2e"),
                                envOrDefault(
                                        "OPENSANDBOX_CREDENTIAL_VAULT_E2E_LABEL_VALUE",
                                        "credential-vault")))
                .build();
    }

    private static Credential credential(String name) {
        return Credential.builder().name(name).inlineSource(SECRET_VALUES.get(name)).build();
    }

    private static CredentialBinding binding(String name, String path, CredentialAuth auth) {
        return CredentialBinding.builder()
                .name(name)
                .match(
                        CredentialMatch.builder()
                                .schemes(CredentialMatch.Scheme.HTTP)
                                .hosts(credentialVaultTargetHost())
                                .methods(List.of("GET"))
                                .paths(path)
                                .build())
                .auth(auth)
                .build();
    }

    private static String curlJson(Sandbox sandbox, String targetIp, String path) {
        String command =
                "curl --fail --silent --show-error --connect-timeout 5 --max-time 20 --resolve "
                        + credentialVaultTargetHost()
                        + ":80:"
                        + targetIp
                        + " http://"
                        + credentialVaultTargetHost()
                        + path;
        for (String secret : SECRET_VALUES.values()) {
            assertFalse(command.contains(secret), "command must not contain secret material");
        }
        Execution execution =
                sandbox.commands().run(RunCommandRequest.builder().command(command).build());
        assertNull(execution.getError(), "curl command failed");
        String stdout =
                execution.getLogs().getStdout().stream()
                        .map(OutputMessage::getText)
                        .collect(Collectors.joining());
        assertFalse(stdout.isBlank(), "curl response must not be blank");
        return stdout;
    }

    private static String credentialVaultTargetHost() {
        return envOrDefault("OPENSANDBOX_CREDENTIAL_VAULT_E2E_TARGET_HOST", DEFAULT_TARGET_HOST);
    }

    private static String credentialVaultTargetIp() {
        String targetIp = System.getenv("OPENSANDBOX_CREDENTIAL_VAULT_E2E_TARGET_IP");
        Assumptions.assumeTrue(
                targetIp != null && !targetIp.isBlank(),
                "Set OPENSANDBOX_CREDENTIAL_VAULT_E2E_TARGET_IP to run Credential Vault E2E");
        return targetIp;
    }

    private static String envOrDefault(String name, String defaultValue) {
        String value = System.getenv(name);
        return value == null || value.isBlank() ? defaultValue : value;
    }

    private static void killSandbox(Sandbox sandbox) {
        try {
            sandbox.kill();
        } catch (Exception ignored) {
        }
        try {
            sandbox.close();
        } catch (Exception ignored) {
        }
    }
}
