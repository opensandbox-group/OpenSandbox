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

package signature

import (
	"crypto/subtle"
	"errors"
	"net/http"
	"strings"
)

const (
	// OpenSandboxSecureAccessHeader is the secure-access header field name;
	// use OpenSandboxSecureAccessCanonical when looking up the HTTP header map.
	OpenSandboxSecureAccessHeader = "OpenSandbox-Secure-Access"
)

var (
	OpenSandboxSecureAccessCanonical = http.CanonicalHeaderKey(OpenSandboxSecureAccessHeader)

	ErrSecureHeaderMismatch  = errors.New("signature: secure access header mismatch")
	ErrSignatureRequired     = errors.New("signature: signature required for this sandbox")
	ErrVerifierNotConfigured = errors.New("signature: ingress verifier not configured")
)

// SecureAccessHeaderInfo reports field presence: present iff the header field
// is sent (values may be empty) and the trimmed first value for comparison.
func SecureAccessHeaderInfo(r *http.Request) (present bool, value string) {
	if r == nil {
		return false, ""
	}
	vs := r.Header.Values(OpenSandboxSecureAccessCanonical)
	if len(vs) == 0 {
		return false, ""
	}
	return true, strings.TrimSpace(vs[0])
}

func secureAccessTokenEqualConstantTime(a, b string) bool {
	if len(a) == 0 || len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

type IngressAccessInput struct {
	Secure                    bool
	ExpectedAccessToken       string
	SecureAccessHeaderPresent bool
	RequestedAccessToken      string
	ExpiresB36                string
	Signature                 string
	PreVerifiedSignedRoute    bool
	SandboxID                 string
	Port                      int
	Verifier                  *Verifier
}

// CheckIngressSecureAccess enforces secure access: if OpenSandbox-Secure-Access
// is present, compare to the expected token (constant-time) and 401 on
// mismatch (no route-signature fallback). If absent, accept a pre-verified
// signed route scope (f2.) or verify route signature+expiry.
func CheckIngressSecureAccess(in IngressAccessInput) error {
	if !in.Secure {
		return nil
	}

	at := strings.TrimSpace(in.ExpectedAccessToken)
	if in.SecureAccessHeaderPresent {
		if at != "" && secureAccessTokenEqualConstantTime(strings.TrimSpace(in.RequestedAccessToken), at) {
			return nil
		}
		return ErrSecureHeaderMismatch
	}
	if in.PreVerifiedSignedRoute {
		return nil
	}
	if in.Signature != "" && strings.TrimSpace(in.ExpiresB36) != "" {
		if in.Verifier == nil || !in.Verifier.Enabled() {
			return ErrVerifierNotConfigured
		}
		return in.Verifier.VerifySignature(in.Signature, in.SandboxID, in.Port, in.ExpiresB36)
	}
	return ErrSignatureRequired
}

// HTTPStatusForIngressErr maps secure-access errors to response statuses.
func HTTPStatusForIngressErr(err error) int {
	if err == nil {
		return 0
	}
	if errors.Is(err, ErrUnauthorized) ||
		errors.Is(err, ErrAccessExpired) ||
		errors.Is(err, ErrSecureHeaderMismatch) ||
		errors.Is(err, ErrSignatureRequired) {
		return http.StatusUnauthorized
	}
	if errors.Is(err, ErrVerifierNotConfigured) {
		return http.StatusServiceUnavailable
	}
	return http.StatusBadRequest
}
