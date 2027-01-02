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

package suite

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

const (
	defaultVolumeStorageClass     = "fsb-blk"
	defaultVolumeSyncStorageClass = "fsb-blk-sync"
	defaultVolumeMountPath        = "/mnt/work"
	defaultVolumeStoreRoot        = "/var/lib/fast-sandbox-volumes/store"
)

func boolPtr(v bool) *bool    { return &v }
func strPtr(v string) *string { return &v }

func shortVolumeTag(prefix string) string {
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s-%d", prefix, time.Now().Unix()%1000000)
	}
	return fmt.Sprintf("%s-%s", prefix, hex.EncodeToString(b[:]))
}

func makePVCVolume(name, mountPath, claim, storageClass, size string, createIfNotExists, deleteOnTerm, readOnlyMany bool) opensandbox.Volume {
	if name == "" {
		name = "work"
	}
	if mountPath == "" {
		mountPath = defaultVolumeMountPath
	}
	pvc := &opensandbox.PVC{
		ClaimName:                  claim,
		CreateIfNotExists:          boolPtr(createIfNotExists),
		DeleteOnSandboxTermination: boolPtr(deleteOnTerm),
	}
	if createIfNotExists {
		if size == "" {
			size = "1Gi"
		}
		pvc.Storage = strPtr(size)
		if storageClass != "" {
			pvc.StorageClass = strPtr(storageClass)
		}
	}
	if readOnlyMany {
		pvc.AccessModes = []string{"ReadOnlyMany"}
	}
	return opensandbox.Volume{
		Name:      name,
		MountPath: mountPath,
		ReadOnly:  readOnlyMany,
		PVC:       pvc,
	}
}

func computeLatSummary(samples []float64) *report.LatencyDist {
	if len(samples) == 0 {
		return nil
	}
	st := report.ComputeLatencyDist(samples)
	return &st
}

func cleanupClaimsBestEffort(volOps VolumeOps, storeRoot string, claims []string) {
	if volOps == nil || len(claims) == 0 {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	seen := make(map[string]struct{}, len(claims))
	for _, c := range claims {
		if c == "" {
			continue
		}
		if _, dup := seen[c]; dup {
			continue
		}
		seen[c] = struct{}{}
		_ = volOps.RemoveClaimDir(ctx, storeRoot, c)
	}
}

// parseJuiceFSMetrics parses a subset of standard JuiceFS Prometheus metrics when
// an optional node metricsPort (e.g. 9567) is configured and reachable.
func parseJuiceFSMetrics(raw string) map[string]float64 {
	out := make(map[string]float64)
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		val, err := strconv.ParseFloat(fields[len(fields)-1], 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
			continue
		}
		metricPart := fields[0]
		name := metricPart
		labels := ""
		if idx := strings.IndexByte(metricPart, '{'); idx >= 0 {
			name = metricPart[:idx]
			labels = metricPart[idx:]
		}
		switch name {
		case "juicefs_fuse_ops_durations_histogram_seconds_count":
			out["fuse_ops"] += val
		case "juicefs_meta_ops_durations_histogram_seconds_count":
			out["meta_ops"] += val
		case "juicefs_object_request_durations_histogram_seconds_count":
			if strings.Contains(labels, `method="PUT"`) {
				out["obj_put_count"] += val
			} else if strings.Contains(labels, `method="GET"`) {
				out["obj_get_count"] += val
			} else if strings.Contains(labels, `method="DELETE"`) {
				out["obj_del_count"] += val
			}
		case "juicefs_object_request_data_bytes_total":
			if strings.Contains(labels, `method="PUT"`) {
				out["obj_put_bytes"] += val
			} else if strings.Contains(labels, `method="GET"`) {
				out["obj_get_bytes"] += val
			}
		case "juicefs_object_request_errors_total":
			out["obj_errors"] += val
		case "juicefs_blockcache_hits":
			out["cache_hits"] += val
		case "juicefs_blockcache_miss":
			out["cache_miss"] += val
		case "juicefs_blockcache_hit_bytes":
			out["cache_hit_bytes"] += val
		case "juicefs_blockcache_miss_bytes":
			out["cache_miss_bytes"] += val
		case "process_resident_memory_bytes":
			out["rss_mib"] = val / (1024 * 1024)
		case "process_open_fds":
			out["open_fds"] = val
		case "juicefs_fuse_open_handlers":
			out["fuse_open_handlers"] = val
		}
	}
	return out
}

func computeVolumeMetricsDelta(before, after map[string]string) map[string]any {
	if len(before) == 0 || len(after) == 0 {
		return nil
	}
	counterKeys := []string{
		"fuse_ops", "meta_ops", "obj_put_count", "obj_get_count", "obj_del_count",
		"obj_put_bytes", "obj_get_bytes", "obj_errors",
		"cache_hits", "cache_miss", "cache_hit_bytes", "cache_miss_bytes",
	}
	totals := make(map[string]float64, len(counterKeys))
	gauges := make(map[string]map[string]float64, len(after))
	matchedNodes := 0
	var incompleteNodes []string
	for node := range before {
		if _, ok := after[node]; !ok {
			incompleteNodes = append(incompleteNodes, node)
		}
	}
	for node, rawAfter := range after {
		pa := parseJuiceFSMetrics(rawAfter)
		gauges[node] = map[string]float64{
			"rss_mib":            math.Round(pa["rss_mib"]*10) / 10,
			"open_fds":           pa["open_fds"],
			"fuse_open_handlers": pa["fuse_open_handlers"],
		}
		rawBefore, ok := before[node]
		if !ok {
			incompleteNodes = append(incompleteNodes, node)
			continue
		}
		pb := parseJuiceFSMetrics(rawBefore)
		matchedNodes++
		for _, k := range counterKeys {
			if d := pa[k] - pb[k]; d >= 0 {
				totals[k] += d
			}
		}
	}
	if matchedNodes == 0 {
		return nil
	}
	out := make(map[string]any, len(counterKeys)+5)
	for _, k := range counterKeys {
		out[k] = totals[k]
	}
	if hitB, missB := totals["cache_hit_bytes"], totals["cache_miss_bytes"]; hitB+missB > 0 {
		out["byte_cache_hit_ratio"] = math.Round((hitB/(hitB+missB))*100000) / 100000
	}
	if hitC, missC := totals["cache_hits"], totals["cache_miss"]; hitC+missC > 0 {
		out["block_cache_hit_ratio"] = math.Round((hitC/(hitC+missC))*10000) / 10000
	}
	out["node_gauges"] = gauges
	if len(incompleteNodes) > 0 {
		sort.Strings(incompleteNodes)
		out["incomplete_nodes"] = incompleteNodes
	}
	return out
}
