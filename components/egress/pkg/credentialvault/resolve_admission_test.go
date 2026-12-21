// Copyright 2026 The OpenSandbox Authors
// SPDX-License-Identifier: Apache-2.0

package credentialvault

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/alibaba/opensandbox/egress/pkg/mitm/revision"
	"github.com/stretchr/testify/require"
)

func TestReadResolveAdmission(t *testing.T) {
	validDigest := strings.Repeat("a1", 32)
	validAdmission := ResolveAdmission{
		SubjectKey: "sb-1",
		Revision: revision.Identity{
			ControlGeneration: "cg-1",
			SubjectGeneration: "sg-1",
			DecisionEpoch:     1,
			VaultRevision:     2,
			PolicyEpoch:       0,
			Digest:            validDigest,
		},
	}
	validJSON, err := json.Marshal(validAdmission)
	require.NoError(t, err)

	reqWithAdmission := func(raw string) string {
		return "/credential-vault/_resolve?admission=" + url.QueryEscape(raw)
	}

	got, err := ReadResolveAdmission(nil)
	require.NoError(t, err)
	require.Nil(t, got)

	got, err = ReadResolveAdmission(httptest.NewRequest("POST", "/credential-vault/_resolve", nil))
	require.NoError(t, err)
	require.Nil(t, got)

	got, err = ReadResolveAdmission(httptest.NewRequest("POST", reqWithAdmission(string(validJSON)), nil))
	require.NoError(t, err)
	require.Equal(t, &validAdmission, got)

	// Single-sandbox sidecar admissions may carry an empty subjectKey string;
	// type validation still rejects non-string values.
	sidecarAdmission := validAdmission
	sidecarAdmission.SubjectKey = ""
	sidecarJSON, err := json.Marshal(sidecarAdmission)
	require.NoError(t, err)
	got, err = ReadResolveAdmission(httptest.NewRequest("POST", reqWithAdmission(string(sidecarJSON)), nil))
	require.NoError(t, err)
	require.Equal(t, &sidecarAdmission, got)

	invalidTargets := map[string]string{
		"mixed with clientIp":  reqWithAdmission(string(validJSON)) + "&clientIp=10.0.0.1",
		"duplicate admission":  reqWithAdmission(string(validJSON)) + "&admission=" + url.QueryEscape(string(validJSON)),
		"oversized payload":    reqWithAdmission(`{"subjectKey":"` + strings.Repeat("x", 4100) + `","revision":{}}`),
		"extra top-level key":  reqWithAdmission(`{"subjectKey":"sb-1","extra":1,"revision":{"controlGeneration":"c","subjectGeneration":"s","decisionEpoch":1,"vaultRevision":1,"policyEpoch":0,"digest":"` + validDigest + `"}}`),
		"missing revision key": reqWithAdmission(`{"subjectKey":"sb-1","revision":{"controlGeneration":"c","subjectGeneration":"s","decisionEpoch":1,"vaultRevision":1,"digest":"` + validDigest + `"}}`),
		"null revision field":  reqWithAdmission(`{"subjectKey":"sb-1","revision":{"controlGeneration":"c","subjectGeneration":"s","decisionEpoch":1,"vaultRevision":1,"policyEpoch":null,"digest":"` + validDigest + `"}}`),
		"zero decision epoch":  reqWithAdmission(`{"subjectKey":"sb-1","revision":{"controlGeneration":"c","subjectGeneration":"s","decisionEpoch":0,"vaultRevision":1,"policyEpoch":0,"digest":"` + validDigest + `"}}`),
		"zero vault revision":  reqWithAdmission(`{"subjectKey":"sb-1","revision":{"controlGeneration":"c","subjectGeneration":"s","decisionEpoch":1,"vaultRevision":0,"policyEpoch":0,"digest":"` + validDigest + `"}}`),
		"negative policyEpoch": reqWithAdmission(`{"subjectKey":"sb-1","revision":{"controlGeneration":"c","subjectGeneration":"s","decisionEpoch":1,"vaultRevision":1,"policyEpoch":-1,"digest":"` + validDigest + `"}}`),
		"uppercase digest":     reqWithAdmission(`{"subjectKey":"sb-1","revision":{"controlGeneration":"c","subjectGeneration":"s","decisionEpoch":1,"vaultRevision":1,"policyEpoch":0,"digest":"` + strings.ToUpper(validDigest) + `"}}`),
		"short digest":         reqWithAdmission(`{"subjectKey":"sb-1","revision":{"controlGeneration":"c","subjectGeneration":"s","decisionEpoch":1,"vaultRevision":1,"policyEpoch":0,"digest":"abcd"}}`),
		"null subjectKey":      reqWithAdmission(`{"subjectKey":null,"revision":{"controlGeneration":"c","subjectGeneration":"s","decisionEpoch":1,"vaultRevision":1,"policyEpoch":0,"digest":"` + validDigest + `"}}`),
		"malformed json":       reqWithAdmission(`{not-json`),
	}
	for name, target := range invalidTargets {
		t.Run(name, func(t *testing.T) {
			got, err := ReadResolveAdmission(httptest.NewRequest("POST", target, nil))
			require.Error(t, err)
			require.Nil(t, got)
		})
	}
}
