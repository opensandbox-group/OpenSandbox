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

using System.Text.Json;
using OpenSandbox.Models;
using Xunit;

namespace OpenSandbox.E2ETests;

/// <summary>
/// Thin C# SDK Credential Vault serialization and header-injection contract test.
/// Full auth-type, placeholder, and streaming matrices run in tests/python.
/// </summary>
[Collection("CSharp E2E Tests")]
public class CredentialVaultE2ETests : IClassFixture<E2ETestFixture>
{
    private const string DefaultTargetHost = "credential-vault-e2e.opensandbox.test";

    private static readonly IReadOnlyDictionary<string, string> SecretValues = new Dictionary<string, string>
    {
        ["bearer-token"] = "vault-bearer-token",
        ["runtime-token"] = "vault-runtime-token"
    };

    private readonly E2ETestFixture _fixture;

    public CredentialVaultE2ETests(E2ETestFixture fixture)
    {
        _fixture = fixture;
    }

    [Fact(Timeout = 5 * 60 * 1000)]
    public async Task CredentialVault_Create_Inject_And_Patch_Contract()
    {
        var targetIp = CredentialVaultTargetIp();
        if (targetIp is null)
        {
            return;
        }

        var sandbox = await CreateCredentialVaultSandboxAsync(targetIp);

        try
        {
            var state = await sandbox.CreateCredentialVaultAsync(
                Credentials("bearer-token"),
                new[]
                {
                    Binding("bearer", "/bearer", BearerAuth("bearer-token"))
                });
            Assert.Equal(1, state.Revision);
            AssertStateDoesNotContainSecrets(state);

            using (var response = await CurlJsonAsync(sandbox, targetIp, "/bearer"))
            {
                AssertJsonCase(response, "bearer", expectedOk: true, Array.Empty<string>());
            }

            state = await sandbox.PatchCredentialVaultAsync(new CredentialVaultPatchRequest
            {
                ExpectedRevision = state.Revision,
                Credentials = new CredentialMutationSet
                {
                    Add = Credentials("runtime-token")
                },
                Bindings = new CredentialBindingMutationSet
                {
                    Add = new[]
                    {
                        Binding(
                            "runtime-added",
                            "/runtime-added",
                            ApiKeyAuth("X-Runtime-Token", "runtime-token"))
                    }
                }
            });
            Assert.Equal(2, state.Revision);
            AssertStateDoesNotContainSecrets(state);

            using (var response = await CurlJsonAsync(sandbox, targetIp, "/runtime-added"))
            {
                AssertJsonCase(response, "runtime-added", expectedOk: true, Array.Empty<string>());
            }
        }
        finally
        {
            await KillSandboxAsync(sandbox);
        }
    }

    private async Task<Sandbox> CreateCredentialVaultSandboxAsync(string targetIp)
    {
        return await Sandbox.CreateAsync(new SandboxCreateOptions
        {
            ConnectionConfig = _fixture.ConnectionConfig,
            Image = Environment.GetEnvironmentVariable("OPENSANDBOX_CREDENTIAL_VAULT_E2E_SANDBOX_IMAGE")
                ?? _fixture.DefaultImage,
            Resource = new Dictionary<string, string>
            {
                ["cpu"] = Environment.GetEnvironmentVariable("OPENSANDBOX_E2E_SANDBOX_CPU") ?? "1",
                ["memory"] = Environment.GetEnvironmentVariable("OPENSANDBOX_E2E_SANDBOX_MEMORY") ?? "2Gi"
            },
            ReadyTimeoutSeconds = 90,
            TimeoutSeconds = 5 * 60,
            NetworkPolicy = new NetworkPolicy
            {
                DefaultAction = NetworkRuleAction.Deny,
                Egress = new List<NetworkRule>
                {
                    new() { Action = NetworkRuleAction.Allow, Target = CredentialVaultTargetHost() },
                    new() { Action = NetworkRuleAction.Allow, Target = targetIp }
                }
            },
            CredentialProxy = new CredentialProxyConfig { Enabled = true },
            Metadata = new Dictionary<string, string>
            {
                [Environment.GetEnvironmentVariable("OPENSANDBOX_CREDENTIAL_VAULT_E2E_LABEL_KEY") ?? "opensandbox.e2e"] =
                    Environment.GetEnvironmentVariable("OPENSANDBOX_CREDENTIAL_VAULT_E2E_LABEL_VALUE") ?? "credential-vault"
            }
        });
    }

    private static IReadOnlyList<Credential> Credentials(params string[] names)
    {
        return names.Select(name => new Credential
        {
            Name = name,
            Source = new InlineCredentialSource { Value = SecretValues[name] }
        }).ToList();
    }

    private static CredentialBinding Binding(string name, string path, CredentialAuth auth)
    {
        return new CredentialBinding
        {
            Name = name,
            Match = new CredentialMatch
            {
                Schemes = new[] { "http" },
                Hosts = new[] { CredentialVaultTargetHost() },
                Methods = new[] { "GET" },
                Paths = new[] { path }
            },
            Auth = auth
        };
    }

    private static CredentialAuth BearerAuth(string credential)
    {
        return new CredentialAuth { Type = "bearer", Credential = credential };
    }

    private static CredentialAuth ApiKeyAuth(string name, string credential)
    {
        return new CredentialAuth { Type = "apiKey", Name = name, Credential = credential };
    }

    private static async Task<JsonDocument> CurlJsonAsync(
        Sandbox sandbox,
        string targetIp,
        string path)
    {
        var command =
            $"curl --fail --silent --show-error --connect-timeout 5 --max-time 20 " +
            $"--resolve {CredentialVaultTargetHost()}:80:{targetIp} " +
            $"http://{CredentialVaultTargetHost()}{path}";
        foreach (var secret in SecretValues.Values)
        {
            Assert.DoesNotContain(secret, command, StringComparison.Ordinal);
        }

        var result = await sandbox.Commands.RunAsync(command);
        Assert.Null(result.Error);
        Assert.Equal(0, result.ExitCode);
        var stdout = string.Join("", result.Logs.Stdout.Select(output => output.Text));
        Assert.False(string.IsNullOrWhiteSpace(stdout));
        return JsonDocument.Parse(stdout);
    }

    private static void AssertJsonCase(
        JsonDocument payload,
        string expectedCase,
        bool expectedOk,
        IReadOnlyList<string> expectedMissingOrInvalid)
    {
        var root = payload.RootElement;
        Assert.Equal(expectedOk, root.GetProperty("ok").GetBoolean());
        Assert.Equal(expectedCase, root.GetProperty("case").GetString());
        var missingOrInvalid = root
            .GetProperty("missingOrInvalid")
            .EnumerateArray()
            .Select(item => item.GetString() ?? string.Empty)
            .ToArray();
        Assert.Equal(expectedMissingOrInvalid, missingOrInvalid);
    }

    private static void AssertStateDoesNotContainSecrets(CredentialVaultState state)
    {
        var payload = JsonSerializer.Serialize(state);
        foreach (var secret in SecretValues.Values)
        {
            Assert.DoesNotContain(secret, payload, StringComparison.Ordinal);
        }
    }

    private static string CredentialVaultTargetHost()
    {
        return Environment.GetEnvironmentVariable("OPENSANDBOX_CREDENTIAL_VAULT_E2E_TARGET_HOST")
            ?? DefaultTargetHost;
    }

    private static string? CredentialVaultTargetIp()
    {
        var targetIp = Environment.GetEnvironmentVariable("OPENSANDBOX_CREDENTIAL_VAULT_E2E_TARGET_IP");
        return string.IsNullOrWhiteSpace(targetIp) ? null : targetIp;
    }

    private static async Task KillSandboxAsync(Sandbox sandbox)
    {
        try
        {
            await sandbox.KillAsync();
        }
        catch (Exception ex)
        {
            Console.Error.WriteLine($"KillSandboxAsync: sandbox.KillAsync() failed during cleanup: {ex}");
        }

        await sandbox.DisposeAsync();
    }
}
