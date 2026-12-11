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

package sandbox

import (
	"errors"
	"fmt"
	"testing"
)

func TestErrSandboxNotReadyWrapping(t *testing.T) {
	wrapped := fmt.Errorf("%w: custom detail", ErrSandboxNotReady)

	if !errors.Is(wrapped, ErrSandboxNotReady) {
		t.Fatalf("expected errors.Is to match ErrSandboxNotReady, got false; err=%v", wrapped)
	}
}

func TestEndpointInfo_AccessVerificationRequiredTrimsWhitespace(t *testing.T) {
	for _, tok := range []string{"", " ", "\t\n "} {
		if (EndpointInfo{SecureAccessToken: tok}).AccessVerificationRequired() {
			t.Fatalf("expected AccessVerificationRequired()=false for blank token %q", tok)
		}
	}
	if !(EndpointInfo{SecureAccessToken: " tok "}).AccessVerificationRequired() {
		t.Fatalf("expected AccessVerificationRequired()=true for non-blank token")
	}
}
