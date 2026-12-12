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
	"context"
	"flag"
	"fmt"
	"html"
	"io"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/util/json"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	poolassign "github.com/alibaba/OpenSandbox/sandbox-k8s/internal/controller/poolassign"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

func run(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("pool-assign-review", flag.ContinueOnError)
	flags.SetOutput(stderr)
	batchPath := flags.String("batchsandbox", "", "BatchSandbox YAML snapshot")
	poolsPath := flags.String("pools", "", "v1/List YAML snapshot of Pools")
	beforePath := flags.String("before", "", "ConfigMap YAML with the current profile")
	afterPath := flags.String("after", "", "ConfigMap YAML with the proposed profile")
	if err := flags.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 1
	}
	if flags.NArg() != 0 {
		fmt.Fprintf(stderr, "unexpected argument %q\n", flags.Arg(0))
		return 1
	}
	for _, name := range []string{"batchsandbox", "pools", "before", "after"} {
		if flags.Lookup(name).Value.String() == "" {
			fmt.Fprintf(stderr, "--%s is required\n", name)
			return 1
		}
	}
	if err := review(context.Background(), stdout, *batchPath, *poolsPath, *beforePath, *afterPath); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func review(ctx context.Context, stdout io.Writer, batchPath, poolsPath, beforePath, afterPath string) error {
	sbx, err := loadBatchSandbox(batchPath)
	if err != nil {
		return fmt.Errorf("--batchsandbox %q (BatchSandbox): %w", batchPath, err)
	}
	pools, err := loadPools(poolsPath, sbx.Namespace)
	if err != nil {
		return fmt.Errorf("--pools %q (List of Pools): %w", poolsPath, err)
	}
	before, err := evaluateProfile(ctx, beforePath, sbx, pools)
	if err != nil {
		return fmt.Errorf("--before %q (ConfigMap pool-assign-profiles): %w", beforePath, err)
	}
	after, err := evaluateProfile(ctx, afterPath, sbx, pools)
	if err != nil {
		return fmt.Errorf("--after %q (ConfigMap pool-assign-profiles): %w", afterPath, err)
	}
	return renderReport(stdout, sbx, pools, before, after)
}

func readObject(path, version, kind string) (map[string]any, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()

	decoder := yaml.NewDecoder(file)
	var document yaml.Node
	if err := decoder.Decode(&document); err != nil {
		return nil, fmt.Errorf("read YAML: %w", err)
	}
	if err := preserveTimestampText(&document); err != nil {
		return nil, fmt.Errorf("read YAML: %w", err)
	}
	var object map[string]any
	if err := document.Decode(&object); err != nil {
		return nil, fmt.Errorf("read YAML: %w", err)
	}
	var extra yaml.Node
	switch err := decoder.Decode(&extra); err {
	case nil:
		return nil, fmt.Errorf("expected a single YAML document")
	case io.EOF:
	default:
		return nil, fmt.Errorf("read YAML: %w", err)
	}
	return object, checkType(object, version, kind)
}

func preserveTimestampText(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode && node.Tag == "!!timestamp" {
		// Decode against the original tag to validate it before keeping its text, as Kubernetes does.
		var value string
		if err := node.Decode(&value); err != nil {
			return err
		}
		node.Tag = "!!str"
		node.Value = value
	}
	for _, child := range node.Content {
		if err := preserveTimestampText(child); err != nil {
			return err
		}
	}
	return nil
}

func checkType(object map[string]any, version, kind string) error {
	for _, field := range []struct{ name, want string }{{"apiVersion", version}, {"kind", kind}} {
		if object[field.name] != field.want {
			return fmt.Errorf("%s must be %q, got %v", field.name, field.want, object[field.name])
		}
	}
	return nil
}

func decodeObject(object map[string]any, target any) error {
	data, err := json.Marshal(object)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, target)
}

func loadBatchSandbox(path string) (*sandboxv1alpha1.BatchSandbox, error) {
	object, err := readObject(path, sandboxv1alpha1.GroupVersion.String(), "BatchSandbox")
	if err != nil {
		return nil, err
	}
	var sbx sandboxv1alpha1.BatchSandbox
	if err := decodeObject(object, &sbx); err != nil {
		return nil, err
	}
	if strings.TrimSpace(sbx.Name) == "" {
		return nil, fmt.Errorf("metadata.name is required")
	}
	if strings.TrimSpace(sbx.Namespace) == "" {
		return nil, fmt.Errorf("metadata.namespace is required")
	}
	if sbx.Spec.PoolRef != "*" {
		return nil, fmt.Errorf("spec.poolRef must be %q, got %q", "*", sbx.Spec.PoolRef)
	}
	if value, found, _ := unstructured.NestedFieldNoCopy(object, "spec", "replicas"); found && value != nil && !isCount(value) {
		return nil, fmt.Errorf("spec.replicas must be a non-negative 32-bit integer")
	}
	return &sbx, nil
}

func loadPools(path, namespace string) ([]*sandboxv1alpha1.Pool, error) {
	object, err := readObject(path, "v1", "List")
	if err != nil {
		return nil, err
	}
	items, ok := object["items"].([]any)
	if !ok {
		return nil, fmt.Errorf("items must be a list")
	}
	seen := make(map[string]bool, len(items))
	pools := make([]*sandboxv1alpha1.Pool, 0, len(items))
	for i, item := range items {
		poolObject, ok := item.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("items[%d] must be a Pool object", i)
		}
		name, _, _ := unstructured.NestedString(poolObject, "metadata", "name")
		pool, err := parsePool(poolObject, namespace)
		if err != nil {
			return nil, fmt.Errorf("items[%d] (Pool %q): %w", i, name, err)
		}
		if seen[pool.Name] {
			return nil, fmt.Errorf("items[%d] (Pool %q): duplicate metadata.name", i, pool.Name)
		}
		seen[pool.Name] = true
		pools = append(pools, pool)
	}
	return pools, nil
}

func parsePool(object map[string]any, namespace string) (*sandboxv1alpha1.Pool, error) {
	if err := checkType(object, sandboxv1alpha1.GroupVersion.String(), "Pool"); err != nil {
		return nil, err
	}
	for _, path := range [][]string{{"spec", "capacitySpec", "poolMax"}, {"status", "allocated"}, {"status", "total"}} {
		value, found, err := unstructured.NestedFieldNoCopy(object, path...)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", strings.Join(path, "."), err)
		}
		if !found {
			return nil, fmt.Errorf("%s is required", strings.Join(path, "."))
		}
		if !isCount(value) {
			return nil, fmt.Errorf("%s must be a non-negative 32-bit integer", strings.Join(path, "."))
		}
	}
	var pool sandboxv1alpha1.Pool
	if err := decodeObject(object, &pool); err != nil {
		return nil, err
	}
	if strings.TrimSpace(pool.Name) == "" {
		return nil, fmt.Errorf("metadata.name is required")
	}
	if pool.Namespace != namespace {
		return nil, fmt.Errorf("metadata.namespace must be %q, got %q", namespace, pool.Namespace)
	}
	return &pool, nil
}

func isCount(value any) bool {
	// Check the YAML value before JSON encoding can turn a whole float into an integer.
	n, ok := value.(int)
	return ok && n >= 0 && n <= math.MaxInt32
}

func evaluateProfile(ctx context.Context, path string, sbx *sandboxv1alpha1.BatchSandbox, pools []*sandboxv1alpha1.Pool) (poolassign.Evaluation, error) {
	object, err := readObject(path, "v1", "ConfigMap")
	if err != nil {
		return poolassign.Evaluation{}, err
	}
	if _, found, err := unstructured.NestedString(object, "data", "profiles"); err != nil {
		return poolassign.Evaluation{}, fmt.Errorf("data.profiles must be a string: %w", err)
	} else if !found {
		return poolassign.Evaluation{}, fmt.Errorf("data.profiles is required")
	}
	var cm corev1.ConfigMap
	if err := decodeObject(object, &cm); err != nil {
		return poolassign.Evaluation{}, err
	}
	profile, err := poolassign.LoadReviewProfile(&cm)
	if err != nil {
		return poolassign.Evaluation{}, err
	}
	return poolassign.EvaluatePoolAssignment(ctx, profile, sbx, pools)
}

func renderReport(w io.Writer, sbx *sandboxv1alpha1.BatchSandbox, pools []*sandboxv1alpha1.Pool, before, after poolassign.Evaluation) error {
	var report strings.Builder
	report.WriteString("## BatchSandbox pool assignment review\n\n")
	fmt.Fprintf(&report, "**BatchSandbox** %s/%s\n\n", markdownText(sbx.Namespace), markdownText(sbx.Name))
	report.WriteString("OpenSandbox application-level pool selection for the supplied snapshots.\n\n")
	fmt.Fprintf(&report, "- **Before** %s\n- **After** %s\n", decision(before), decision(after))
	if before.PoolName != after.PoolName {
		fmt.Fprintf(&report, "\n**Selection changed** · %s → %s\n", winner(before), winner(after))
	} else {
		report.WriteString("\n**Selection stayed the same**\n")
	}
	if len(pools) > 0 {
		names := make([]string, 0, len(pools))
		for _, pool := range pools {
			names = append(names, pool.Name)
		}
		sort.Strings(names)
		beforeCells, afterCells := poolCells(before), poolCells(after)
		report.WriteString("\n| Pool | Before | After |\n| --- | --- | --- |\n")
		for _, name := range names {
			fmt.Fprintf(&report, "| %s | %s | %s |\n", markdownText(name), beforeCells[name], afterCells[name])
		}
	}
	if _, err := io.WriteString(w, report.String()); err != nil {
		return fmt.Errorf("write Markdown report: %w", err)
	}
	return nil
}

func winner(result poolassign.Evaluation) string {
	if result.PoolName == "" {
		return "No eligible Pool"
	}
	return markdownText(result.PoolName)
}

func decision(result poolassign.Evaluation) string {
	name := winner(result)
	if result.PoolName == "" {
		return name
	}
	score := result.Scores[result.PoolName]
	for pool, candidateScore := range result.Scores {
		if pool != result.PoolName && candidateScore == score {
			return fmt.Sprintf("%s (lexicographically first Pool name at tied score %s)", name, formatScore(score))
		}
	}
	return fmt.Sprintf("%s (highest weighted score %s)", name, formatScore(score))
}

func poolCells(result poolassign.Evaluation) map[string]string {
	cells := make(map[string]string, len(result.Scores)+len(result.Rejections))
	for name, score := range result.Scores {
		cells[name] = formatScore(score)
	}
	for _, rejection := range result.Rejections {
		cells[rejection.PoolName] = "Rejected (" + markdownText(strings.Join(rejection.Reasons, "; ")) + ")"
	}
	return cells
}

func formatScore(score float64) string {
	return strconv.FormatFloat(score, 'f', -1, 64)
}

var markdownEscaper = strings.NewReplacer(
	"\\", "&#92;", "|", "&#124;", "`", "&#96;", "*", "&#42;", "_", "&#95;",
	"[", "&#91;", "]", "&#93;", "~", "&#126;", "\r", " ", "\n", " ",
)

func markdownText(text string) string {
	return markdownEscaper.Replace(html.EscapeString(text))
}
