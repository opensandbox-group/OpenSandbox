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

package auth

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSandfsID(t *testing.T) {
	for _, valid := range []string{"ssw-sandfs-8e4f2a91", "ssw-sandfs-abc123"} {
		id, err := SandfsID(valid)
		if err != nil || id != valid[len(SandboxIDPrefix):] {
			t.Fatalf("%s: got %q, %v", valid, id, err)
		}
	}
	for _, invalid := range []string{"", "sandfs-8e4f2a91", "fsb-1234", "ssw-sandfs-", "ssw-sandfs-../x", "ssw-sandfs-ABC", "ssw-sandfs-a/b"} {
		if _, err := SandfsID(invalid); err == nil {
			t.Errorf("%q must be rejected", invalid)
		}
	}
}

func writeRing(t *testing.T, keys map[string][]byte, active string) string {
	t.Helper()
	encoded := make(map[string]string, len(keys))
	for kid, key := range keys {
		encoded[kid] = base64.StdEncoding.EncodeToString(key)
	}
	raw, _ := json.Marshal(map[string]any{"active": active, "keys": encoded})
	path := filepath.Join(t.TempDir(), "keys.json")
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

// derive mirrors the server's ExecdTokenManager: base64url(HMAC(master, nonce)).
func derive(key []byte, nonce string) string {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(nonce))
	return base64.RawURLEncoding.EncodeToString(mac.Sum(nil))
}

func TestVerifierAcceptsEveryRetainedKey(t *testing.T) {
	old, current := []byte("old-old-old-old-old-old-old-old!"), []byte("new-new-new-new-new-new-new-new!")
	path := writeRing(t, map[string][]byte{"k1": old, "k2": current}, "k2")
	v, err := NewVerifier(path)
	if err != nil {
		t.Fatal(err)
	}
	sandbox := "ssw-sandfs-8e4f2a91"
	if !v.Verify(sandbox, derive(current, sandbox)) {
		t.Error("token minted with the active kid must verify")
	}
	if !v.Verify(sandbox, derive(old, sandbox)) {
		t.Error("token minted with a retained kid must verify (rotation contract)")
	}
	if v.Verify(sandbox, derive(current, "ssw-sandfs-other")) {
		t.Error("a token minted for another sandbox must not verify")
	}
	if v.Verify(sandbox, "") || v.Verify(sandbox, "bogus") {
		t.Error("empty or bogus tokens must not verify")
	}
}

func TestVerifierReloadsRotatedRing(t *testing.T) {
	first := []byte("first-first-first-first-first-first!")
	second := []byte("second-second-second-second-second!")
	path := writeRing(t, map[string][]byte{"k1": first}, "k1")
	v, err := NewVerifier(path)
	if err != nil {
		t.Fatal(err)
	}
	sandbox := "ssw-sandfs-00000001"
	if !v.Verify(sandbox, derive(first, sandbox)) {
		t.Fatal("initial key must verify")
	}
	// Rotate: only the new kid stays. mtime granularity means the reload check
	// also keys on time, so force a reload by touching the mtime forward.
	rotated := writeRing(t, map[string][]byte{"k2": second}, "k2")
	raw, _ := os.ReadFile(rotated)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	future := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(path, future, future)
	v.lastCheck = time.Time{}
	if v.Verify(sandbox, derive(first, sandbox)) {
		t.Error("a retired kid must stop verifying after rotation")
	}
	if !v.Verify(sandbox, derive(second, sandbox)) {
		t.Error("the new active kid must verify after rotation")
	}
}

func TestVerifierRejectsMalformedRing(t *testing.T) {
	cases := map[string]string{
		"not json":           ";;;",
		"short key":          `{"active":"k1","keys":{"k1":"AAAA"}}`,
		"active not in keys": `{"active":"k9","keys":{"k1":"` + base64.StdEncoding.EncodeToString([]byte("k1-k1-k1-k1-k1-k1-k1-k1-k1-k1-k1!")) + `"}}`,
		"empty keys":         `{"active":"k1","keys":{}}`,
	}
	for name, content := range cases {
		path := filepath.Join(t.TempDir(), "keys.json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := NewVerifier(path); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}
