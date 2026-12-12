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

package main

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixtureArgs(overrides map[string]string) []string {
	var args []string
	for _, input := range []struct{ flag, fixture string }{
		{"--batchsandbox", "batchsandbox.yaml"}, {"--pools", "pools.yaml"},
		{"--before", "profile-before.yaml"}, {"--after", "profile-after.yaml"},
	} {
		path, ok := overrides[input.flag]
		if !ok {
			path = filepath.Join("testdata", input.fixture)
		}
		args = append(args, input.flag, path)
	}
	return args
}

func capacityRow(name string, allocated, desired int) string {
	cell := fmt.Sprintf("Rejected (capacity exhausted: poolMax=8, allocated=%d, desired=%d)", allocated, desired)
	return fmt.Sprintf("| %s | %s | %s |", name, cell, cell)
}

func assertReport(t *testing.T, overrides map[string]string, inOrder ...string) string {
	t.Helper()
	var stdout, stderr bytes.Buffer
	if code := run(fixtureArgs(overrides), &stdout, &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("run = %d, stderr = %q", code, stderr.String())
	}
	report := stdout.String()
	rest := report
	for _, part := range inOrder {
		i := strings.Index(rest, part)
		if i < 0 {
			t.Fatalf("expected %q in order in report:\n%s", part, report)
		}
		rest = rest[i+len(part):]
	}
	return report
}

func TestReviewFixtures(t *testing.T) {
	t.Run("weight change and capacity rejection", func(t *testing.T) {
		assertReport(t, nil,
			"- **Before** pool-b (highest weighted score 75)",
			"- **After** pool-a (lexicographically first Pool name at tied score 0)",
			"**Selection changed** · pool-b → pool-a",
			"| pool-a | 25 | 0 |", "| pool-b | 75 | 0 |", capacityRow("pool-full", 7, 2))
	})
	t.Run("all pools rejected", func(t *testing.T) {
		assertReport(t, map[string]string{"--batchsandbox": "testdata/batchsandbox-too-large.yaml"},
			"- **Before** No eligible Pool", "- **After** No eligible Pool",
			"**Selection stayed the same**",
			capacityRow("pool-a", 6, 7), capacityRow("pool-b", 2, 7), capacityRow("pool-full", 7, 7))
	})
	t.Run("tie despite reverse input order", func(t *testing.T) {
		assertReport(t, map[string]string{"--pools": "testdata/pools-tie.yaml"},
			"- **Before** pool-a (lexicographically first Pool name at tied score 75)",
			"- **After** pool-a (lexicographically first Pool name at tied score 0)",
			"**Selection stayed the same**", "| pool-a | 75 | 0 |", "| pool-b | 75 | 0 |")
	})
}

func TestReviewDateLikeLabels(t *testing.T) {
	profiles := make(map[string]string)
	for flag, fixture := range map[string]string{"--before": "profile-before.yaml", "--after": "profile-after.yaml"} {
		profile := readFixture(t, fixture)
		profile = strings.Replace(profile, `"predicate": ["capacity"]`, `"predicate": ["capacity", "labelselector"]`, 1)
		profile = strings.Replace(profile, `"pluginConf": [`, `"pluginConf": [{"name":"labelselector","args":{"keys":["release"]}},`, 1)
		profiles[flag] = writeSnapshot(t, profile)
	}

	for _, tt := range []struct{ name, sandboxLabel, poolLabel string }{
		{"unquoted sandbox label", "2026-12-12", `"2026-12-12"`},
		{"unquoted pool label", `"2026-12-12"`, "2026-12-12"},
		{"tagged sandbox label", "!!timestamp 2026-12-12", `"2026-12-12"`},
		{"tagged pool label", "2026-12-12", "!!timestamp 2026-12-12"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			sbx := reviseFixture(t, "batchsandbox.yaml", "spec:", "  labels:\n    release: "+tt.sandboxLabel+"\nspec:")
			pools := readFixture(t, "pools.yaml")
			pools = strings.ReplaceAll(pools, "    spec:", "      labels:\n        release: "+tt.poolLabel+"\n    spec:")
			assertReport(t, map[string]string{
				"--batchsandbox": sbx, "--pools": writeSnapshot(t, pools),
				"--before": profiles["--before"], "--after": profiles["--after"],
			},
				"- **Before** pool-b (highest weighted score 75)",
				"- **After** pool-a (lexicographically first Pool name at tied score 0)",
				"| pool-a | 25 | 0 |", "| pool-b | 75 | 0 |", capacityRow("pool-full", 7, 2))
		})
	}
}

func TestReviewSnapshotValues(t *testing.T) {
	t.Run("empty list", func(t *testing.T) {
		pools := writeSnapshot(t, "apiVersion: v1\nkind: List\nitems: []\n")
		report := assertReport(t, map[string]string{"--pools": pools},
			"- **Before** No eligible Pool", "- **After** No eligible Pool")
		if strings.Contains(report, "| Pool |") {
			t.Fatalf("unexpected table for an empty list:\n%s", report)
		}
	})
	t.Run("explicit zero counts", func(t *testing.T) {
		pools := readFixture(t, "pools-tie.yaml")
		pools = strings.Replace(pools, "poolMax: 8", "poolMax: 0", 1)
		pools = strings.Replace(pools, "allocated: 2", "allocated: 0", 1)
		pools = strings.Replace(pools, "total: 8", "total: 0", 1)
		assertReport(t, map[string]string{"--pools": writeSnapshot(t, pools)},
			"- **Before** pool-a (highest weighted score 75)", "| pool-a | 75 | 0 |",
			"| pool-b | Rejected (capacity exhausted: poolMax=0, allocated=0, desired=2) | Rejected (capacity exhausted: poolMax=0, allocated=0, desired=2) |")
	})
	t.Run("omitted replicas means one", func(t *testing.T) {
		sbx := reviseFixture(t, "batchsandbox.yaml", "  replicas: 2\n", "")
		assertReport(t, map[string]string{"--batchsandbox": sbx}, "| pool-full | 12.5 | 0 |")
	})
	t.Run("unknown plugins are skipped", func(t *testing.T) {
		profile := readFixture(t, "profile-before.yaml")
		profile = strings.ReplaceAll(profile, `"capacity"`, `"unknown-predicate"`)
		profile = strings.ReplaceAll(profile, `"resbalance"`, `"unknown-scorer"`)
		assertReport(t, map[string]string{"--before": writeSnapshot(t, profile)},
			"- **Before** pool-a (lexicographically first Pool name at tied score 0)", "| pool-full | 0 | Rejected (")
	})
	t.Run("only one profile rejects all pools", func(t *testing.T) {
		profile := readFixture(t, "profile-after.yaml")
		profile = strings.Replace(profile, `"predicate": ["capacity"]`, `"predicate": ["capacity", "labelselector"]`, 1)
		profile = strings.Replace(profile, `"pluginConf": [`, `"pluginConf": [{"name":"labelselector","args":{"keys":["team|dev"]}},`, 1)
		assertReport(t, map[string]string{"--after": writeSnapshot(t, profile)},
			"- **After** No eligible Pool", "pool-b → No eligible Pool",
			"| pool-a | 25 | Rejected (label key &#34;team&#124;dev&#34; missing on sandbox) |")
	})
}

func TestReviewErrors(t *testing.T) {
	for _, tt := range []struct {
		name, flag, fixture, old, replacement string
		want                                  string
	}{
		{"malformed YAML", "--batchsandbox", "batchsandbox.yaml", "spec:", "spec: [", "read YAML"},
		{"duplicate YAML key", "--batchsandbox", "batchsandbox.yaml", "  replicas: 2", "  replicas: 2\n  replicas: 3", "read YAML"},
		{"invalid tagged timestamp", "--batchsandbox", "batchsandbox.yaml", "spec:", "  labels:\n    release: !!timestamp invalid\nspec:", "as a !!timestamp"},
		{"multiple YAML documents", "--batchsandbox", "batchsandbox.yaml", "  replicas: 2", "  replicas: 2\n---\nkind: Pool", "single YAML document"},
		{"wrong BatchSandbox version", "--batchsandbox", "batchsandbox.yaml", "/v1alpha1", "/v1", "apiVersion"},
		{"wrong BatchSandbox kind", "--batchsandbox", "batchsandbox.yaml", "kind: BatchSandbox", "kind: Pool", `kind must be "BatchSandbox"`},
		{"named pool reference", "--batchsandbox", "batchsandbox.yaml", `"*"`, "pool-a", "spec.poolRef"},
		{"incorrect poolRef casing", "--batchsandbox", "batchsandbox.yaml", "poolRef:", "PoolRef:", "spec.poolRef"},
		{"missing sandbox namespace", "--batchsandbox", "batchsandbox.yaml", "  namespace: sandboxes\n", "", "metadata.namespace"},
		{"wrong list kind", "--pools", "pools.yaml", "kind: List", "kind: PoolList", `kind must be "List"`},
		{"wrong pool kind", "--pools", "pools.yaml", "kind: Pool", "kind: BatchSandbox", `items[0] (Pool "pool-b"): kind must be "Pool"`},
		{"wrong pool version", "--pools", "pools.yaml", "/v1alpha1", "/v1", `items[0] (Pool "pool-b"): apiVersion`},
		{"duplicate pool name", "--pools", "pools.yaml", "name: pool-a", "name: pool-b", `items[2] (Pool "pool-b"): duplicate metadata.name`},
		{"missing pool namespace", "--pools", "pools.yaml", "      namespace: sandboxes\n", "", `items[0] (Pool "pool-b"): metadata.namespace`},
		{"different pool namespace", "--pools", "pools.yaml", "namespace: sandboxes", "namespace: other", `items[0] (Pool "pool-b"): metadata.namespace`},
		{"missing poolMax", "--pools", "pools.yaml", "        poolMax: 8\n", "", `items[0] (Pool "pool-b"): spec.capacitySpec.poolMax is required`},
		{"missing allocated", "--pools", "pools.yaml", "      allocated: 2\n", "", `items[0] (Pool "pool-b"): status.allocated is required`},
		{"missing total", "--pools", "pools.yaml", "      total: 8\n", "", `items[0] (Pool "pool-b"): status.total is required`},
		{"quoted allocated", "--pools", "pools.yaml", "allocated: 2", `allocated: "0"`, `items[0] (Pool "pool-b"): status.allocated must be`},
		{"float total", "--pools", "pools.yaml", "total: 8", "total: 0.0", `items[0] (Pool "pool-b"): status.total must be`},
		{"null total", "--pools", "pools.yaml", "total: 8", "total: null", `items[0] (Pool "pool-b"): status.total must be`},
		{"wrong ConfigMap type", "--after", "profile-after.yaml", "kind: ConfigMap", "kind: Secret", `kind must be "ConfigMap"`},
		{"wrong ConfigMap name", "--before", "profile-before.yaml", "name: pool-assign-profiles", "name: wrong", "metadata.name"},
		{"invalid profiles JSON", "--before", "profile-before.yaml", `"name": "default"`, `"name":`, "data.profiles"},
		{"missing profiles key", "--before", "profile-before.yaml", "profiles: |", "other: |", "data.profiles is required"},
		{"profiles is not a string", "--before", "profile-before.yaml", "profiles: |", "profiles:", "data.profiles"},
		{"missing default", "--before", "profile-before.yaml", `"name": "default"`, `"name": "other"`, `data.profiles: missing explicit "default" profile`},
		{"duplicate default", "--after", "profile-after.yaml", `"name": "default"`, `"name":"default"}, {"name":"default"`, `data.profiles: duplicate "default" profile`},
		{"plugin construction fails even with no eligible pool", "--after", "profile-after.yaml", "LeastAllocated", "unknown", `failed to create scorers: scorer "resbalance": unknown strategy`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := reviseFixture(t, tt.fixture, tt.old, tt.replacement)
			overrides := map[string]string{tt.flag: path}
			if tt.flag == "--after" {
				overrides["--batchsandbox"] = "testdata/batchsandbox-too-large.yaml"
			}
			assertInputError(t, overrides, tt.flag, path, tt.want)
		})
	}
	t.Run("unreadable file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "missing.yaml")
		assertInputError(t, map[string]string{"--pools": path}, "--pools", path, "List of Pools")
	})
}

func assertInputError(t *testing.T, overrides map[string]string, flag, path, want string) {
	t.Helper()
	var stdout, stderr bytes.Buffer
	code := run(fixtureArgs(overrides), &stdout, &stderr)
	if code != 1 || stdout.Len() != 0 ||
		!strings.Contains(stderr.String(), fmt.Sprintf("%s %q", flag, path)) || !strings.Contains(stderr.String(), want) {
		t.Fatalf("run = %d; stdout = %q; stderr = %q; want error for %s %q containing %q", code, stdout.String(), stderr.String(), flag, path, want)
	}
}

func readFixture(t *testing.T, name string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return strings.ReplaceAll(string(data), "\r\n", "\n")
}

func reviseFixture(t *testing.T, name, old, replacement string) string {
	t.Helper()
	data := readFixture(t, name)
	if !strings.Contains(data, old) {
		t.Fatalf("fixture %s does not contain %q", name, old)
	}
	return writeSnapshot(t, strings.Replace(data, old, replacement, 1))
}

func writeSnapshot(t *testing.T, data string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "snapshot.yaml")
	if err := os.WriteFile(path, []byte(data), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}
