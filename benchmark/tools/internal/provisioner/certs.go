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

package provisioner

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"strings"
	"time"
)

const (
	ephemeralRegistryUsername = "bench"
	ephemeralRegistryPassword = "bench"
)

// RegistryCertBundle holds the benchmark-scoped self-signed CA and server TLS
// certificate/key pair for the ephemeral in-cluster registry:2 service.
type RegistryCertBundle struct {
	CACertPEM     []byte
	ServerCertPEM []byte
	ServerKeyPEM  []byte
}

// GenerateRegistryCertBundle generates a self-signed CA and a server TLS
// certificate valid for the in-cluster ephemeral registry DNS names.
func GenerateRegistryCertBundle(serviceName, namespace string, validFor time.Duration) (*RegistryCertBundle, error) {
	if validFor <= 0 {
		validFor = 7 * 24 * time.Hour
	}
	now := time.Now().UTC().Add(-5 * time.Minute)

	caKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate CA private key: %w", err)
	}
	caSerial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	caTmpl := &x509.Certificate{
		SerialNumber: caSerial,
		Subject: pkix.Name{
			Organization: []string{"OpenSandbox Benchmark"},
			CommonName:   fmt.Sprintf("%s-ca", serviceName),
		},
		NotBefore:             now,
		NotAfter:              now.Add(validFor),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign | x509.KeyUsageDigitalSignature,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	caDER, err := x509.CreateCertificate(rand.Reader, caTmpl, caTmpl, &caKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("create CA certificate: %w", err)
	}

	serverKey, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generate server private key: %w", err)
	}
	serverSerial, err := randomSerial()
	if err != nil {
		return nil, err
	}
	dnsNames := []string{
		serviceName,
		fmt.Sprintf("%s.%s", serviceName, namespace),
		fmt.Sprintf("%s.%s.svc", serviceName, namespace),
		fmt.Sprintf("%s.%s.svc.cluster.local", serviceName, namespace),
	}
	serverTmpl := &x509.Certificate{
		SerialNumber: serverSerial,
		Subject: pkix.Name{
			Organization: []string{"OpenSandbox Benchmark"},
			CommonName:   fmt.Sprintf("%s.%s.svc", serviceName, namespace),
		},
		DNSNames:              dnsNames,
		NotBefore:             now,
		NotAfter:              now.Add(validFor),
		KeyUsage:              x509.KeyUsageDigitalSignature | x509.KeyUsageKeyEncipherment,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		BasicConstraintsValid: true,
	}
	serverDER, err := x509.CreateCertificate(rand.Reader, serverTmpl, caTmpl, &serverKey.PublicKey, caKey)
	if err != nil {
		return nil, fmt.Errorf("create server certificate: %w", err)
	}
	serverKeyDER, err := x509.MarshalECPrivateKey(serverKey)
	if err != nil {
		return nil, fmt.Errorf("marshal server private key: %w", err)
	}

	return &RegistryCertBundle{
		CACertPEM:     pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: caDER}),
		ServerCertPEM: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: serverDER}),
		ServerKeyPEM:  pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: serverKeyDER}),
	}, nil
}

func randomSerial() (*big.Int, error) {
	limit := new(big.Int).Lsh(big.NewInt(1), 128)
	n, err := rand.Int(rand.Reader, limit)
	if err != nil {
		return nil, fmt.Errorf("generate certificate serial: %w", err)
	}
	return n, nil
}

func ephemeralRegistryAuthEntry() map[string]any {
	auth := base64.StdEncoding.EncodeToString([]byte(ephemeralRegistryUsername + ":" + ephemeralRegistryPassword))
	return map[string]any{
		"username": ephemeralRegistryUsername,
		"password": ephemeralRegistryPassword,
		"auth":     auth,
	}
}

// buildDockerConfigJSON builds a .dockerconfigjson payload with a non-empty auth
// entry for the benchmark ephemeral in-cluster registry:2 service so
// fast-sandbox-controller's SandboxPool RegistryReady check succeeds.
func buildDockerConfigJSON(registryHost string) ([]byte, error) {
	return mergeDockerConfigJSON(nil, registryHost)
}

// mergeDockerConfigJSON merges the ephemeral registry entry into any existing
// .dockerconfigjson payload while preserving all pre-existing registry credentials
// (e.g., private ACR credentials) and top-level Docker config fields.
func mergeDockerConfigJSON(existingRaw []byte, registryHost string) ([]byte, error) {
	cfg := make(map[string]any)
	if len(strings.TrimSpace(string(existingRaw))) > 0 {
		var parsed map[string]any
		if err := json.Unmarshal(existingRaw, &parsed); err == nil && parsed != nil {
			cfg = parsed
		}
	}
	auths, ok := cfg["auths"].(map[string]any)
	if !ok || auths == nil {
		auths = make(map[string]any)
	}
	auths[registryHost] = ephemeralRegistryAuthEntry()
	cfg["auths"] = auths
	return json.Marshal(cfg)
}

// stripRegistryFromDockerConfigJSON removes registryHost from a .dockerconfigjson
// payload. It reports whether any other registry auth entries remain so env down
// preserves pre-existing private registry credentials instead of deleting the Secret.
func stripRegistryFromDockerConfigJSON(existingRaw []byte, registryHost string) ([]byte, bool, error) {
	if len(strings.TrimSpace(string(existingRaw))) == 0 {
		return nil, false, nil
	}
	var cfg map[string]any
	if err := json.Unmarshal(existingRaw, &cfg); err != nil || cfg == nil {
		return nil, false, err
	}
	auths, ok := cfg["auths"].(map[string]any)
	if !ok || len(auths) == 0 {
		return nil, false, nil
	}
	delete(auths, registryHost)
	if len(auths) == 0 {
		return nil, false, nil
	}
	cfg["auths"] = auths
	out, err := json.Marshal(cfg)
	if err != nil {
		return nil, true, err
	}
	return out, true, nil
}

// hasNonEphemeralRegistryAuth reports whether a .dockerconfigjson payload contains
// at least one registry entry other than the ephemeral in-cluster registryHost.
func hasNonEphemeralRegistryAuth(raw []byte, ephemeralHost string) bool {
	if len(strings.TrimSpace(string(raw))) == 0 {
		return false
	}
	var cfg struct {
		Auths map[string]any `json:"auths"`
	}
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return false
	}
	for host := range cfg.Auths {
		if strings.TrimSpace(host) != "" && host != ephemeralHost {
			return true
		}
	}
	return false
}

// buildAgentRegistryJSON builds the fast-sandbox-agent-registry registry.json payload.
func buildAgentRegistryJSON(registryEndpoint string) ([]byte, error) {
	payload := map[string]any{
		"endpoint": registryEndpoint,
	}
	return json.MarshalIndent(payload, "", "  ")
}
