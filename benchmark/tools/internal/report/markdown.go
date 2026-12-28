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

package report

import (
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
)

// RenderSummaryMarkdown produces the human-readable summary.md accompanying report.json.
func RenderSummaryMarkdown(r *Report) string {
	var b strings.Builder
	fmt.Fprintf(&b, "# OpenSandbox Benchmark Summary (%s)\n\n", r.Provenance.ProfileName)
	fmt.Fprintf(&b, "- **Run ID**: `%s`\n", r.Provenance.RunID)
	fmt.Fprintf(&b, "- **Runtime**: `%s`\n", r.Provenance.Runtime)
	fmt.Fprintf(&b, "- **OpenSandbox**: `%s` (`%s`)\n", r.Provenance.OpenSandboxTag, r.Provenance.OpenSandboxCommit)
	fmt.Fprintf(&b, "- **fast-sandbox**: `%s` (`%s`)\n", r.Provenance.FastSandboxTag, r.Provenance.FastSandboxCommit)
	fmt.Fprintf(&b, "- **Timestamp (UTC)**: `%s`\n", r.Provenance.Timestamp.Format("2006-01-02T15:04:05Z"))
	if r.TelemetryStatus != "" {
		fmt.Fprintf(&b, "- **Telemetry Status**: `%s`\n", r.TelemetryStatus)
		for _, m := range r.TelemetryMissing {
			fmt.Fprintf(&b, "  - Missing: %s\n", m)
		}
	}
	b.WriteString("\n")

	suiteNames := make([]string, 0, len(r.Suites))
	for name := range r.Suites {
		suiteNames = append(suiteNames, name)
	}
	sort.Strings(suiteNames)

	b.WriteString("## Suite Results\n\n")
	if len(suiteNames) == 0 {
		b.WriteString("_No suites recorded._\n\n")
	} else {
		b.WriteString("| Suite | Status | Ops (OK/Total) | Throughput (RPS) | `t_api_ack` P50/P95/P99 (ms) | `t_first_ping` P50/P95/P99 (ms) | `t_first_exec` P50/P95/P99 (ms) |\n")
		b.WriteString("|---|---|---|---|---|---|---|\n")
		for _, name := range suiteNames {
			s := r.Suites[name]
			fmt.Fprintf(&b, "| `%s` | %s | %d / %d | %.2f | %s | %s | %s |\n",
				s.Name, s.Status, s.SucceededOps, s.TotalOps, s.ThroughputRPS,
				formatLatencyTriple(s.Latencies, "t_api_ack"),
				formatLatencyTriple(s.Latencies, "t_first_ping"),
				formatLatencyTriple(s.Latencies, "t_first_exec"))
		}
		b.WriteString("\n")
	}

	renderOverlayBDMarkdown(&b, suiteNames, r.Suites)
	renderDensityRampMarkdown(&b, suiteNames, r.Suites)
	renderEgressScaleMarkdown(&b, suiteNames, r.Suites)
	renderRootfsOnlyRestoreMarkdown(&b, suiteNames, r.Suites)
	renderSoftMemoryReclaimMarkdown(&b, suiteNames, r.Suites)
	renderMixedWorkloadMarkdown(&b, suiteNames, r.Suites)
	renderVolumeSuitesMarkdown(&b, suiteNames, r.Suites)
	renderErrorBreakdownMarkdown(&b, suiteNames, r.Suites)

	for _, name := range suiteNames {
		s := r.Suites[name]
		if len(s.StageAttribution) == 0 {
			continue
		}
		fmt.Fprintf(&b, "### P99 Bottleneck Attribution (`%s`)\n\n", name)
		b.WriteString("| Span | P50 Self (ms) | P99 Self (ms) | Critical Share (%) | Note |\n")
		b.WriteString("|---|---|---|---|---|\n")
		for _, st := range s.StageAttribution {
			fmt.Fprintf(&b, "| `%s` | %.2f | %.2f | %.1f%% | %s |\n",
				st.SpanName, st.P50SelfMs, st.P99SelfMs, st.CriticalShare, st.Note)
		}
		b.WriteString("\n")
	}

	if r.LoadProfiles != nil {
		renderLoadProfilesMarkdown(&b, r.LoadProfiles)
	}

	if r.LeakAudit != nil {
		status := "PASS"
		if !r.LeakAudit.Passed {
			if r.LeakAudit.Incomplete {
				status = "FAIL (INCOMPLETE)"
			} else {
				status = "FAIL"
			}
		}
		fmt.Fprintf(&b, "## Leak & Stability Audit: %s\n\n", status)
		if r.LeakAudit.ExpectedSandboxOOMKills > 0 {
			fmt.Fprintf(&b, "- Host OOM kills: `%d` (expected isolated sandbox cgroup OOMs: `%d`), Pod cgroup OOM kills: `%d`\n",
				r.LeakAudit.HostOOMKills, r.LeakAudit.ExpectedSandboxOOMKills, r.LeakAudit.PodCgroupOOMKills)
		} else {
			fmt.Fprintf(&b, "- Host OOM kills: `%d`, Pod cgroup OOM kills: `%d`\n", r.LeakAudit.HostOOMKills, r.LeakAudit.PodCgroupOOMKills)
		}
		fmt.Fprintf(&b, "- Residual CRs (Sandbox / Snapshot): `%d / %d`\n", r.LeakAudit.ResidualSandboxCRs, r.LeakAudit.ResidualSnapshotCRs)
		if r.LeakAudit.CRConvergenceSeconds > 0 {
			fmt.Fprintf(&b, "- CR cleanup convergence: `%.2fs`\n", r.LeakAudit.CRConvergenceSeconds)
		}
		fmt.Fprintf(&b, "- Stuck deleting slots: `%d`, Orphaned ublk devices: `%d`, Leaked Firecracker PIDs: `%d`\n",
			r.LeakAudit.StuckDeletingSlots, r.LeakAudit.OrphanedUblkDevices, r.LeakAudit.LeakedFirecrackerPIDs)
		if r.LeakAudit.BaselineCleanSlots > 0 || len(r.LeakAudit.AdmissionSlotsByState) > 0 {
			fmt.Fprintf(&b, "- Admission slots conservation: baseline clean=`%d`, after clean=`%d`, lost=`%d`, non-clean residual=`%d`\n",
				r.LeakAudit.BaselineCleanSlots, r.LeakAudit.CleanSlotsAfter, r.LeakAudit.LostCleanSlots, r.LeakAudit.NonCleanResidualSlots)
		}
		if r.LeakAudit.StateRootFreeHeadroomG > 0 {
			fmt.Fprintf(&b, "- StateRoot free headroom: `%.2f GiB`\n", r.LeakAudit.StateRootFreeHeadroomG)
		}
		if len(r.LeakAudit.Checks) > 0 {
			checkNames := make([]string, 0, len(r.LeakAudit.Checks))
			for k := range r.LeakAudit.Checks {
				checkNames = append(checkNames, k)
			}
			sort.Strings(checkNames)
			parts := make([]string, 0, len(checkNames))
			for _, k := range checkNames {
				parts = append(parts, fmt.Sprintf("%s=%s", k, r.LeakAudit.Checks[k]))
			}
			fmt.Fprintf(&b, "- Checks: `%s`\n", strings.Join(parts, ", "))
		}
		for _, w := range r.LeakAudit.Warnings {
			fmt.Fprintf(&b, "- Warning: %s\n", w)
		}
		for _, f := range r.LeakAudit.Failures {
			fmt.Fprintf(&b, "- Failure: %s\n", f)
		}
	}

	return b.String()
}

func formatLatencyTriple(latencies map[string]LatencyDist, key string) string {
	if d, ok := latencies[key]; ok && d.Count > 0 {
		return fmt.Sprintf("%.1f / %.1f / %.1f", d.P50Ms, d.P95Ms, d.P99Ms)
	}
	return "-"
}

func renderOverlayBDMarkdown(b *strings.Builder, suiteNames []string, suites map[string]SuiteResult) {
	hasOBD := false
	for _, name := range suiteNames {
		if suites[name].OverlayBDMetrics != nil {
			hasOBD = true
			break
		}
	}
	if !hasOBD {
		return
	}
	const mib = 1024.0 * 1024.0
	b.WriteString("### OverlayBD & Storage Metrics\n\n")
	b.WriteString("| Suite | Pool Hit Rate | Pool Idle (Min/End) | Daemon Restarts | StateRoot Du/Sbx (MiB) | StateRoot Free (GiB) | Block Cache (MiB) | Blob Cache (MiB / Files) |\n")
	b.WriteString("|---|---|---|---|---|---|---|---|\n")
	for _, name := range suiteNames {
		obd := suites[name].OverlayBDMetrics
		if obd == nil {
			continue
		}
		duPerSbx := "-"
		if obd.StateRootDuBytesPerSbx > 0 {
			duPerSbx = fmt.Sprintf("%.1f", float64(obd.StateRootDuBytesPerSbx)/mib)
		}
		fmt.Fprintf(b, "| `%s` | %.1f%% (%d/%d) | %d / %d | %d | %s | %.2f | %.1f | %.1f / %d |\n",
			name,
			obd.UblkdPoolHitRate*100.0, obd.UblkdPoolHitsDelta, obd.UblkdPoolHitsDelta+obd.UblkdPoolMissesDelta,
			obd.UblkdPoolIdleMin, obd.UblkdPoolIdleEnd,
			obd.UblkdDaemonRestarts,
			duPerSbx,
			obd.StateRootFreeHeadroomGi,
			float64(obd.OverlayBDBlockCacheBytes)/mib,
			float64(obd.FSBBlobCacheBytes)/mib, obd.FSBBlobCacheFileCount)
	}
	b.WriteString("\n")
}

func renderLoadProfilesMarkdown(b *strings.Builder, lp *LoadProfiles) {
	components := []struct {
		name string
		data *ComponentLoadSummary
	}{
		{"host", lp.Host},
		{"fastlet", lp.Fastlet},
		{"egress", lp.Egress},
		{"fastlet_proxy", lp.FastletProxy},
		{"firecracker_runtime", lp.FirecrackerRuntime},
		{"opensandbox_server", lp.OpenSandboxServer},
		{"ingress_gateway", lp.IngressGateway},
	}

	hasComp := false
	for _, c := range components {
		if c.data != nil {
			hasComp = true
			break
		}
	}

	if !hasComp && len(lp.DensityFrontier) == 0 {
		return
	}

	b.WriteString("## Load Profiles\n\n")
	if hasComp {
		b.WriteString("| Component | CPU Cores (Avg / P95 / Max) | RSS MiB (Avg / P95 / Max) | Per-Sandbox RSS (MiB) |\n")
		b.WriteString("|---|---|---|---|\n")
		for _, c := range components {
			if c.data == nil {
				continue
			}
			cpu := "-"
			if c.data.CPUCores != nil {
				cpu = fmt.Sprintf("%.2f / %.2f / %.2f", c.data.CPUCores.Avg, c.data.CPUCores.P95, c.data.CPUCores.Max)
			}
			rss := "-"
			if c.data.RSSMiB != nil {
				rss = fmt.Sprintf("%.1f / %.1f / %.1f", c.data.RSSMiB.Avg, c.data.RSSMiB.P95, c.data.RSSMiB.Max)
			}
			perSbx := "-"
			if c.data.PerSandboxResidentMiB > 0 {
				perSbx = fmt.Sprintf("%.2f", c.data.PerSandboxResidentMiB)
			}
			fmt.Fprintf(b, "| `%s` | %s | %s | %s |\n", c.name, cpu, rss, perSbx)
		}
		b.WriteString("\n")
	}

	if len(lp.DensityFrontier) > 0 {
		b.WriteString("### Density Frontier\n\n")
		b.WriteString("| Oversell | Active Sandboxes | Resident ΔMemAvail (MiB/Sbx) | FC PSS/RSS (MiB/Sbx) | CPU PSI (some avg60) | Mem PSI (full avg60) | MemAvail Min (MiB) | Denials | OOM | P99 Exec (ms) | Recovery (s) |\n")
		b.WriteString("|---|---|---|---|---|---|---|---|---|---|---|\n")
		for _, row := range lp.DensityFrontier {
			fcMem := "-"
			if row.FCPssMiBPerSandbox > 0 || row.FCRssMiBPerSandbox > 0 {
				fcMem = fmt.Sprintf("%.1f / %.1f", row.FCPssMiBPerSandbox, row.FCRssMiBPerSandbox)
			}
			fmt.Fprintf(b, "| %.2fx | %d | %.1f | %s | %.2f | %.2f | %.0f | %d | %d | %.1f | %.1f |\n",
				row.OversellRatio, row.ActiveSandboxes, row.ResidentMiBPerSandbox, fcMem,
				row.CPUPressureSomeAvg60, row.MemPressureFullAvg60, row.MemAvailableMinMiB,
				row.AdmissionDenials, row.OOMKills, row.P99ExecLatencyMs, row.RecoveryTimeSeconds)
		}
		b.WriteString("\n")
	}
}

type densityRampStepView struct {
	TargetCount    int     `json:"target_count"`
	LiveSandboxes  int     `json:"live_sandboxes"`
	BatchSucceeded int     `json:"batch_succeeded"`
	BatchFailed    int     `json:"batch_failed"`
	PingHealthy    int     `json:"ping_healthy"`
	PingSampled    int     `json:"ping_sampled"`
	PingP99Ms      float64 `json:"ping_p99_ms"`
	DensityRampMemoryDeltas
	FCPssMiBPerSbx float64 `json:"fc_pss_mib_per_sbx"`
	FCRssMiBPerSbx float64 `json:"fc_rss_mib_per_sbx"`
	FastletRSSMiB  float64 `json:"fastlet_rss_mib"`
	EgressRSSMiB   float64 `json:"egress_rss_mib"`
	UblkdRSSMiB    float64 `json:"ublkd_rss_mib"`
	HostCPUUtilPct float64 `json:"host_cpu_util_pct"`
	HostLoad1m     float64 `json:"host_load_1m"`
}

func (st densityRampStepView) formatMemoryDelta(delta *float64) string {
	if delta != nil {
		return fmt.Sprintf("%.2f", *delta)
	}
	if st.MemoryDeltaCoveredSandboxes != nil {
		return fmt.Sprintf("N/A (%d/%d)", *st.MemoryDeltaCoveredSandboxes, st.LiveSandboxes)
	}
	return "N/A"
}

func renderDensityRampMarkdown(b *strings.Builder, suiteNames []string, suites map[string]SuiteResult) {
	for _, name := range suiteNames {
		s := suites[name]
		if s.Extra == nil {
			continue
		}
		rawSteps, ok := s.Extra["steps"]
		if !ok || rawSteps == nil {
			continue
		}
		encoded, err := json.Marshal(rawSteps)
		if err != nil {
			continue
		}
		var steps []densityRampStepView
		if err := json.Unmarshal(encoded, &steps); err != nil || len(steps) == 0 {
			continue
		}
		fmt.Fprintf(b, "### Density Ramp Step Telemetry (`%s`)\n\n", name)
		if scope, ok := s.Extra["placement_scope"].(string); ok && scope != "" {
			if scope == "pool_level" {
				fmt.Fprintf(b, "- Placement scope: `%s` (multi-node/multi-fastlet pool capacity; not a single-fastlet ceiling)\n\n", scope)
			} else {
				fmt.Fprintf(b, "- Placement scope: `%s`\n\n", scope)
			}
		}
		b.WriteString("| Target | Live | Ping (OK/Sampled, P99 ms) | ΔMemAvail/Sbx (MiB) | FC PSS/RSS (MiB/Sbx) | ΔSlab/Sbx (MiB) | ΔSUnreclaim/Sbx (MiB) | Daemons RSS fastlet/egress/ublkd (MiB) | Host CPU% / Load1m |\n")
		b.WriteString("|---|---|---|---|---|---|---|---|---|\n")
		for _, st := range steps {
			fmt.Fprintf(b, "| %d | %d | %d/%d (%.1f) | %s | %.2f / %.2f | %s | %s | %.1f / %.1f / %.1f | %.1f%% / %.2f |\n",
				st.TargetCount, st.LiveSandboxes,
				st.PingHealthy, st.PingSampled, st.PingP99Ms,
				st.formatMemoryDelta(st.DeltaMemAvailableMiBPerSbx),
				st.FCPssMiBPerSbx, st.FCRssMiBPerSbx,
				st.formatMemoryDelta(st.DeltaSlabMiBPerSbx),
				st.formatMemoryDelta(st.DeltaSUnreclaimMiBPerSbx),
				st.FastletRSSMiB, st.EgressRSSMiB, st.UblkdRSSMiB,
				st.HostCPUUtilPct, st.HostLoad1m)
		}
		b.WriteString("\n")
	}
	for _, name := range suiteNames {
		s := suites[name]
		if s.Extra == nil {
			continue
		}
		if scope, ok := s.Extra["measurement_scope"].(string); ok && scope != "" {
			fmt.Fprintf(b, "### Dataplane Microbench Scope (`%s`)\n\n- Measurement scope: `%s` (in-sandbox absolute compute, cold/hot OverlayBD storage, and network baseline; not a host bare-metal relative overhead ratio).\n\n", name, scope)
		}
	}
}

type egressScaleLoadView struct {
	EgressCPUCores            float64 `json:"egress_cpu_cores"`
	EgressCPUThrottledPeriods int64   `json:"egress_cpu_throttled_periods"`
	EgressCgroupMemMiB        float64 `json:"egress_cgroup_mem_mib"`
	EgressGoRSSMiB            float64 `json:"egress_go_rss_mib"`
	EgressMitmRSSMiB          float64 `json:"egress_mitm_rss_mib"`
	EgressOpenFDs             int64   `json:"egress_open_fds"`
	EgressNftFastLines        int64   `json:"egress_nft_fast_sandbox_lines"`
	FastletCPUCores           float64 `json:"fastlet_cpu_cores"`
	FastletRSSMiB             float64 `json:"fastlet_rss_mib"`
	FastletGoroutines         float64 `json:"fastlet_goroutines"`
}

type egressScaleMarginalView struct {
	ProbesSucceeded  int                  `json:"probes_succeeded"`
	ProbesAttempted  int                  `json:"probes_attempted"`
	APIAck           *LatencyDist         `json:"api_ack"`
	FirstPing        *LatencyDist         `json:"first_ping"`
	EgressOnRegTotal *LatencyDist         `json:"egress_on_registered_total"`
	EgressDenyFirst  *LatencyDist         `json:"egress_deny_first"`
	Load             *egressScaleLoadView `json:"load"`
}

type egressScaleWaveView struct {
	Succeeded            int                  `json:"succeeded"`
	TargetCount          int                  `json:"target_count"`
	WaveWallMs           float64              `json:"wave_wall_ms"`
	APIAck               *LatencyDist         `json:"api_ack"`
	DataplaneVerified    int                  `json:"dataplane_verified"`
	DataplaneProbed      int                  `json:"dataplane_probed"`
	EffectiveWindowMaxMs *float64             `json:"effective_window_max_ms"`
	PostAckDeltaMaxMs    *float64             `json:"post_ack_delta_max_ms"`
	Load                 *egressScaleLoadView `json:"load"`
}

type egressScaleCombinedView struct {
	TargetCount          int                  `json:"target_count"`
	PolicySucceeded      int                  `json:"policy_succeeded"`
	VaultSucceeded       int                  `json:"vault_succeeded"`
	WaveWallMs           float64              `json:"wave_wall_ms"`
	PolicyAPIAck         *LatencyDist         `json:"policy_api_ack"`
	VaultAPIAck          *LatencyDist         `json:"vault_api_ack"`
	EffectiveWindowMaxMs *float64             `json:"effective_window_max_ms"`
	PostAckDeltaMaxMs    *float64             `json:"post_ack_delta_max_ms"`
	Load                 *egressScaleLoadView `json:"load"`
}

type egressScaleTierView struct {
	TargetCount        int                      `json:"target_count"`
	LiveSandboxes      int                      `json:"live_sandboxes"`
	SingleFastletPin   bool                     `json:"single_fastlet_pinned"`
	MarginalPlusOne    *egressScaleMarginalView `json:"marginal_plus_one"`
	PolicyAllowWave    *egressScaleWaveView     `json:"policy_allow_wave"`
	VaultCreateWave    *egressScaleWaveView     `json:"vault_create_wave"`
	VaultPatchWave     *egressScaleWaveView     `json:"vault_patch_wave"`
	CombinedUpdateWave *egressScaleCombinedView `json:"combined_update_wave"`
	PolicyRevokeWave   *egressScaleWaveView     `json:"policy_revoke_wave"`
}

func formatDistP50P99(d *LatencyDist) string {
	if d == nil || d.Count == 0 {
		return "-"
	}
	return fmt.Sprintf("%.1f / %.1f", d.P50Ms, d.P99Ms)
}

func formatOptMs(v *float64) string {
	if v == nil {
		return "-"
	}
	return fmt.Sprintf("%.1f", *v)
}

func renderEgressScaleMarkdown(b *strings.Builder, suiteNames []string, suites map[string]SuiteResult) {
	for _, name := range suiteNames {
		if name != "egress-scale" {
			continue
		}
		s := suites[name]
		if s.Extra == nil {
			continue
		}
		rawTiers, ok := s.Extra["tiers"]
		if !ok || rawTiers == nil {
			continue
		}
		encoded, err := json.Marshal(rawTiers)
		if err != nil {
			continue
		}
		var tiers []egressScaleTierView
		if err := json.Unmarshal(encoded, &tiers); err != nil || len(tiers) == 0 {
			continue
		}

		fmt.Fprintf(b, "### Egress Scale Benchmark (`%s`)\n\n", name)
		if pod, ok := s.Extra["target_fastlet_pod"].(string); ok && pod != "" {
			node, _ := s.Extra["target_node"].(string)
			fmt.Fprintf(b, "- Target single Fastlet/Egress pod: `%s` (node `%s`)\n\n", pod, node)
		}

		b.WriteString("#### Marginal `+1` Sandbox Create on `N` Live Sandboxes\n\n")
		b.WriteString("| Live N | Probes OK | `+1` API ACK P50/P99 (ms) | `+1` First Ping P50/P99 (ms) | Egress OnReg P50/P99 (ms) | Egress CPU (cores) / Mem (MiB) | Egress Go / Mitm RSS (MiB) | Egress NFT Lines | Fastlet CPU (cores) / RSS (MiB) / Goroutines |\n")
		b.WriteString("|---|---|---|---|---|---|---|---|---|\n")
		for _, t := range tiers {
			m := t.MarginalPlusOne
			if m == nil {
				continue
			}
			egCPU, egMem, egGo, egMitm, egNft, flCPU, flRSS, flGo := "-", "-", "-", "-", "-", "-", "-", "-"
			if m.Load != nil {
				egCPU = fmt.Sprintf("%.2f", m.Load.EgressCPUCores)
				egMem = fmt.Sprintf("%.1f", m.Load.EgressCgroupMemMiB)
				egGo = fmt.Sprintf("%.1f", m.Load.EgressGoRSSMiB)
				egMitm = fmt.Sprintf("%.1f", m.Load.EgressMitmRSSMiB)
				egNft = fmt.Sprintf("%d", m.Load.EgressNftFastLines)
				flCPU = fmt.Sprintf("%.2f", m.Load.FastletCPUCores)
				flRSS = fmt.Sprintf("%.1f", m.Load.FastletRSSMiB)
				flGo = fmt.Sprintf("%.0f", m.Load.FastletGoroutines)
			}
			fmt.Fprintf(b, "| %d | %d/%d | %s | %s | %s | %s / %s | %s / %s | %s | %s / %s / %s |\n",
				t.LiveSandboxes, m.ProbesSucceeded, m.ProbesAttempted,
				formatDistP50P99(m.APIAck), formatDistP50P99(m.FirstPing), formatDistP50P99(m.EgressOnRegTotal),
				egCPU, egMem, egGo, egMitm, egNft, flCPU, flRSS, flGo)
		}
		b.WriteString("\n")

		b.WriteString("#### Concurrent `NetworkPolicy` & `CredentialVault` Update Waves\n\n")
		b.WriteString("| Live N | Wave | OK / Total | Wave Wall (ms) | Per-Req ACK P50/P99 (ms) | Dataplane Eff Max (ms) | Post-ACK Δ Max (ms) | Egress CPU (cores) / Throttle | Egress Mem (MiB) |\n")
		b.WriteString("|---|---|---|---|---|---|---|---|---|\n")
		writeWaveRow := func(live int, label string, w *egressScaleWaveView) {
			if w == nil {
				return
			}
			egCPU, egThr, egMem := "-", "-", "-"
			if w.Load != nil {
				egCPU = fmt.Sprintf("%.2f", w.Load.EgressCPUCores)
				egThr = fmt.Sprintf("%d", w.Load.EgressCPUThrottledPeriods)
				egMem = fmt.Sprintf("%.1f", w.Load.EgressCgroupMemMiB)
			}
			fmt.Fprintf(b, "| %d | `%s` | %d/%d | %.1f | %s | %s | %s | %s / %s | %s |\n",
				live, label, w.Succeeded, w.TargetCount, w.WaveWallMs,
				formatDistP50P99(w.APIAck), formatOptMs(w.EffectiveWindowMaxMs), formatOptMs(w.PostAckDeltaMaxMs),
				egCPU, egThr, egMem)
		}
		for _, t := range tiers {
			writeWaveRow(t.LiveSandboxes, "policy-allow", t.PolicyAllowWave)
			writeWaveRow(t.LiveSandboxes, "vault-create", t.VaultCreateWave)
			writeWaveRow(t.LiveSandboxes, "vault-patch", t.VaultPatchWave)
			if c := t.CombinedUpdateWave; c != nil {
				egCPU, egThr, egMem := "-", "-", "-"
				if c.Load != nil {
					egCPU = fmt.Sprintf("%.2f", c.Load.EgressCPUCores)
					egThr = fmt.Sprintf("%d", c.Load.EgressCPUThrottledPeriods)
					egMem = fmt.Sprintf("%.1f", c.Load.EgressCgroupMemMiB)
				}
				fmt.Fprintf(b, "| %d | `combined-2N` | P:%d V:%d / %d | %.1f | P:%s V:%s | %s | %s | %s / %s | %s |\n",
					t.LiveSandboxes, c.PolicySucceeded, c.VaultSucceeded, c.TargetCount, c.WaveWallMs,
					formatDistP50P99(c.PolicyAPIAck), formatDistP50P99(c.VaultAPIAck),
					formatOptMs(c.EffectiveWindowMaxMs), formatOptMs(c.PostAckDeltaMaxMs),
					egCPU, egThr, egMem)
			}
			writeWaveRow(t.LiveSandboxes, "policy-revoke", t.PolicyRevokeWave)
		}
		b.WriteString("\n")
	}
}

type rootfsDirtyTierView struct {
	DirtyUpperMiB       int     `json:"dirty_upper_mib"`
	SnapshotID          string  `json:"snapshot_id"`
	SourceNode          string  `json:"source_node"`
	SnapshotCreateMs    float64 `json:"snapshot_create_ms"`
	SourcePauseStallMs  float64 `json:"source_pause_stall_ms"`
	PostCaptureSourceOK *bool   `json:"post_capture_source_ok"`
	WarmFirstPingMs     float64 `json:"warm_first_ping_ms"`
	WarmBootGapMs       float64 `json:"warm_boot_gap_ms"`
	WarmMarkerVerified  bool    `json:"warm_marker_verified"`
	ColdCacheEvicted    *bool   `json:"cold_cache_evicted"`
	ColdFirstPingMs     float64 `json:"cold_first_ping_ms"`
	ColdBootGapMs       float64 `json:"cold_boot_gap_ms"`
	ColdMarkerVerified  bool    `json:"cold_marker_verified"`
}

type rootfsFanoutView struct {
	Concurrency  int         `json:"concurrency"`
	Succeeded    int         `json:"succeeded"`
	Total        int         `json:"total"`
	FirstPing    LatencyDist `json:"t_first_ping"`
	GuestBootGap LatencyDist `json:"guest_boot_gap"`
}

type rootfsCrossNodeView struct {
	BeforeNode     string  `json:"before_node"`
	AfterNode      string  `json:"after_node"`
	CrossNodeOK    bool    `json:"cross_node_ok"`
	FirstPingMs    float64 `json:"first_ping_ms"`
	BootGapMs      float64 `json:"boot_gap_ms"`
	MarkerVerified bool    `json:"marker_verified"`
	Error          string  `json:"error"`
}

type rootfsOverrideView struct {
	VCPUs              int      `json:"vcpus"`
	MemoryMiB          int      `json:"memory_mib"`
	ObservedVCPUs      int      `json:"observed_vcpus"`
	ObservedMemoryMiB  float64  `json:"observed_memory_mib"`
	Entrypoint         []string `json:"entrypoint"`
	EntrypointVerified *bool    `json:"entrypoint_verified"`
	FirstPingMs        float64  `json:"first_ping_ms"`
	BootGapMs          float64  `json:"boot_gap_ms"`
	MarkerVerified     bool     `json:"marker_verified"`
	OverrideVerified   bool     `json:"override_verified"`
	OK                 bool     `json:"ok"`
	Error              string   `json:"error"`
}

func decodeExtraSlice[T any](extra map[string]any, key string) []T {
	raw, ok := extra[key]
	if !ok || raw == nil {
		return nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out []T
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nil
	}
	return out
}

func decodeExtraObject[T any](extra map[string]any, key string) *T {
	raw, ok := extra[key]
	if !ok || raw == nil {
		return nil
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var out T
	if err := json.Unmarshal(encoded, &out); err != nil {
		return nil
	}
	return &out
}

func renderRootfsOnlyRestoreMarkdown(b *strings.Builder, suiteNames []string, suites map[string]SuiteResult) {
	for _, name := range suiteNames {
		s := suites[name]
		if s.Extra == nil {
			continue
		}
		tiers := decodeExtraSlice[rootfsDirtyTierView](s.Extra, "dirty_upper_tiers")
		fanout := decodeExtraSlice[rootfsFanoutView](s.Extra, "fanout")
		crossNode := decodeExtraObject[rootfsCrossNodeView](s.Extra, "cross_node")
		overrides := decodeExtraSlice[rootfsOverrideView](s.Extra, "resource_overrides")
		if len(tiers) == 0 && len(fanout) == 0 && crossNode == nil && len(overrides) == 0 {
			continue
		}

		fmt.Fprintf(b, "### RootfsOnly Snapshot & Cold-Boot Restore (`%s`)\n\n", name)

		if len(tiers) > 0 {
			b.WriteString("| Dirty Upper (MiB) | Snapshot Create (ms) | Source Stall (ms) | Post-Capture OK | Warm First Ping / Boot Gap (ms) | Cold First Ping / Boot Gap (ms) | Cold Cache Evicted | Markers (Warm/Cold) |\n")
			b.WriteString("|---:|---:|---:|---|---:|---:|---|---|\n")
			for _, t := range tiers {
				postOK := "-"
				if t.PostCaptureSourceOK != nil {
					postOK = fmt.Sprintf("%t", *t.PostCaptureSourceOK)
				}
				evicted := "-"
				if t.ColdCacheEvicted != nil {
					evicted = fmt.Sprintf("%t", *t.ColdCacheEvicted)
				}
				fmt.Fprintf(b, "| %d | %.1f | %.1f | %s | %.1f / %.1f | %.1f / %.1f | %s | %t / %t |\n",
					t.DirtyUpperMiB, t.SnapshotCreateMs, t.SourcePauseStallMs, postOK,
					t.WarmFirstPingMs, t.WarmBootGapMs,
					t.ColdFirstPingMs, t.ColdBootGapMs,
					evicted, t.WarmMarkerVerified, t.ColdMarkerVerified)
			}
			b.WriteString("\n")
		}

		if len(fanout) > 0 {
			b.WriteString("#### Concurrent Fan-Out\n\n")
			b.WriteString("| Concurrency | OK / Total | `t_first_ping` P50/P95/P99 (ms) | `guest_boot_gap` P50/P95/P99 (ms) |\n")
			b.WriteString("|---:|---:|---|---|\n")
			for _, f := range fanout {
				pingStr := "-"
				if f.FirstPing.Count > 0 {
					pingStr = fmt.Sprintf("%.1f / %.1f / %.1f", f.FirstPing.P50Ms, f.FirstPing.P95Ms, f.FirstPing.P99Ms)
				}
				gapStr := "-"
				if f.GuestBootGap.Count > 0 {
					gapStr = fmt.Sprintf("%.1f / %.1f / %.1f", f.GuestBootGap.P50Ms, f.GuestBootGap.P95Ms, f.GuestBootGap.P99Ms)
				}
				fmt.Fprintf(b, "| %d | %d / %d | %s | %s |\n", f.Concurrency, f.Succeeded, f.Total, pingStr, gapStr)
			}
			b.WriteString("\n")
		}

		if crossNode != nil {
			b.WriteString("#### Cross-Node Cold Boot\n\n")
			status := "FAIL"
			if crossNode.CrossNodeOK {
				status = "PASS"
			}
			fmt.Fprintf(b, "- Status: **%s** (`%s` -> `%s`), First Ping: `%.1f ms` (Boot Gap: `%.1f ms`), Marker Verified: `%t`\n",
				status, crossNode.BeforeNode, crossNode.AfterNode, crossNode.FirstPingMs, crossNode.BootGapMs, crossNode.MarkerVerified)
			if crossNode.Error != "" {
				fmt.Fprintf(b, "- Error: %s\n", sanitizeMarkdownCell(crossNode.Error, 200))
			}
			b.WriteString("\n")
		}

		if len(overrides) > 0 {
			b.WriteString("#### Resource & Entrypoint Overrides\n\n")
			b.WriteString("| Target (vCPU / MiB) | Observed (vCPU / MiB) | Entrypoint | First Ping / Boot Gap (ms) | Override Verified | Status |\n")
			b.WriteString("|---|---|---|---:|---|---|\n")
			for _, ov := range overrides {
				ep := "-"
				if len(ov.Entrypoint) > 0 {
					ep = fmt.Sprintf("`%s`", sanitizeMarkdownCell(strings.Join(ov.Entrypoint, " "), 200))
					if ov.EntrypointVerified != nil {
						ep += fmt.Sprintf(" (ok=%t)", *ov.EntrypointVerified)
					}
				}
				st := "PASS"
				if !ov.OK {
					st = "FAIL"
					if ov.Error != "" {
						st += ": " + sanitizeMarkdownCell(ov.Error, 200)
					}
				}
				fmt.Fprintf(b, "| %d / %d | %d / %.1f | %s | %.1f / %.1f | %t | %s |\n",
					ov.VCPUs, ov.MemoryMiB, ov.ObservedVCPUs, ov.ObservedMemoryMiB,
					ep, ov.FirstPingMs, ov.BootGapMs, ov.OverrideVerified, st)
			}
			b.WriteString("\n")
		}
	}
}

// sanitizeMarkdownCell flattens multiline/whitespace runs, escapes pipes, replaces
// backticks, and caps length so raw error strings or entrypoint args cannot corrupt
// Markdown tables or bullet lines.
func sanitizeMarkdownCell(s string, maxLen int) string {
	collapsed := strings.Join(strings.Fields(s), " ")
	collapsed = strings.ReplaceAll(collapsed, "|", `\|`)
	collapsed = strings.ReplaceAll(collapsed, "`", "'")
	if maxLen > 0 && len(collapsed) > maxLen {
		return collapsed[:maxLen] + "..."
	}
	return collapsed
}

func renderErrorBreakdownMarkdown(b *strings.Builder, suiteNames []string, suites map[string]SuiteResult) {
	hasErrors := false
	for _, name := range suiteNames {
		s := suites[name]
		if len(s.ErrorsByOperation) > 0 || len(s.ErrorSamples) > 0 {
			hasErrors = true
			break
		}
	}
	if !hasErrors {
		return
	}

	b.WriteString("### Error Breakdown\n\n")
	b.WriteString("| Suite | Operation | Error Code | Count |\n")
	b.WriteString("|---|---|---|---|\n")
	for _, name := range suiteNames {
		s := suites[name]
		ops := make([]string, 0, len(s.ErrorsByOperation))
		for op := range s.ErrorsByOperation {
			ops = append(ops, op)
		}
		sort.Strings(ops)
		for _, op := range ops {
			codes := make([]string, 0, len(s.ErrorsByOperation[op]))
			for code := range s.ErrorsByOperation[op] {
				codes = append(codes, code)
			}
			sort.Strings(codes)
			for _, code := range codes {
				fmt.Fprintf(b, "| `%s` | `%s` | `%s` | %d |\n", name, op, code, s.ErrorsByOperation[op][code])
			}
		}
	}
	b.WriteString("\n")

	for _, name := range suiteNames {
		s := suites[name]
		if len(s.ErrorSamples) == 0 {
			continue
		}
		fmt.Fprintf(b, "#### Error Samples (`%s`)\n\n", name)
		for _, es := range s.ErrorSamples {
			if es.StderrHead != "" {
				fmt.Fprintf(b, "- `%s` (`%s`, sandbox=`%s`): %s\n", es.Operation, es.Code, es.SandboxID, es.StderrHead)
			} else {
				fmt.Fprintf(b, "- `%s` (`%s`, sandbox=`%s`)\n", es.Operation, es.Code, es.SandboxID)
			}
		}
		b.WriteString("\n")
	}
}

type softReclaimCohortView struct {
	Mode                 string       `json:"mode"`
	NodeName             string       `json:"node_name"`
	KernelVersion        string       `json:"kernel_version"`
	BudgetMiB            int          `json:"budget_mib"`
	FleetPrepared        int          `json:"fleet_prepared"`
	FleetTarget          int          `json:"fleet_target"`
	PeakMemMiB           float64      `json:"peak_mem_mib"`
	PeakUtilPct          float64      `json:"peak_util_pct"`
	SettledMemMiB        float64      `json:"settled_mem_mib"`
	SettledUtilPct       float64      `json:"settled_util_pct"`
	PeakBalloonMiB       float64      `json:"peak_balloon_mib"`
	ReclaimedBalloonMiB  float64      `json:"reclaimed_balloon_mib"`
	ReclaimedCgroupMiB   float64      `json:"reclaimed_cgroup_mib"`
	AdmissionSucceeded   int          `json:"admission_succeeded"`
	AdmissionAttempted   int          `json:"admission_attempted"`
	Admission429         int          `json:"admission_429"`
	WakeFirstPing        *LatencyDist `json:"wake_first_ping"`
	WakeFirstExec        *LatencyDist `json:"wake_first_exec"`
	DeflateConvergenceMs *float64     `json:"deflate_convergence_ms"`
	PauseSucceeded       bool         `json:"pause_succeeded"`
	PauseTotalMs         float64      `json:"pause_total_ms"`
	FullSnapSucceeded    bool         `json:"full_snapshot_succeeded"`
	FullSnapAPIAckMs     float64      `json:"full_snapshot_api_ack_ms"`
	GuestOOMDelta        int64        `json:"guest_oom_delta"`
	HostOOMDelta         int64        `json:"host_oom_delta"`
	Warnings             []string     `json:"warnings"`
	FailureReasons       []string     `json:"failure_reasons"`
}

func renderSoftMemoryReclaimMarkdown(b *strings.Builder, suiteNames []string, suites map[string]SuiteResult) {
	for _, name := range suiteNames {
		s := suites[name]
		rawCohorts, ok := s.Extra["cohorts"]
		if !ok || rawCohorts == nil {
			continue
		}
		encoded, err := json.Marshal(rawCohorts)
		if err != nil {
			continue
		}
		var cohorts []softReclaimCohortView
		if err := json.Unmarshal(encoded, &cohorts); err != nil || len(cohorts) == 0 {
			continue
		}
		fmt.Fprintf(b, "### Soft Memory Reclamation (`%s`)\n\n", name)
		if img, _ := s.Extra["fastlet_image"].(string); img != "" {
			if basis, _ := s.Extra["memory_basis"].(string); basis != "" {
				fmt.Fprintf(b, "- **Fastlet Image**: `%s` (memory basis: `%s`)\n\n", img, basis)
			} else {
				fmt.Fprintf(b, "- **Fastlet Image**: `%s`\n\n", img)
			}
		}
		b.WriteString("| Mode | Node (Kernel) | Budget (MiB) | Fleet | Peak → Settled Mem (MiB / %) | Peak Balloon (MiB) | Balloon / Cgroup (MiB) | Admission (OK / 429) | Wake Ping P50/P99 (ms) | Wake Exec P50/P99 (ms) | Deflate (ms) | Pause / FullSnap (ms) | OOM (G/H) |\n")
		b.WriteString("|---|---|---|---|---|---|---|---|---|---|---|---|---|\n")
		for _, c := range cohorts {
			pStr, fsStr := "fail", "fail"
			if c.PauseSucceeded {
				pStr = fmt.Sprintf("%.0f", c.PauseTotalMs)
			}
			if c.FullSnapSucceeded {
				fsStr = fmt.Sprintf("%.0f", c.FullSnapAPIAckMs)
			}
			fmt.Fprintf(b, "| `%s` | `%s` (`%s`) | %d | %d/%d | %.0f (%.1f%%) → %.0f (%.1f%%) | %.0f | %.1f / %.1f | %d/%d (%d×429) | %s | %s | %s | %s / %s | %d/%d |\n",
				c.Mode, c.NodeName, c.KernelVersion, c.BudgetMiB, c.FleetPrepared, c.FleetTarget,
				c.PeakMemMiB, c.PeakUtilPct, c.SettledMemMiB, c.SettledUtilPct,
				c.PeakBalloonMiB, c.ReclaimedBalloonMiB, c.ReclaimedCgroupMiB,
				c.AdmissionSucceeded, c.AdmissionAttempted, c.Admission429,
				formatDistP50P99(c.WakeFirstPing), formatDistP50P99(c.WakeFirstExec), formatOptMs(c.DeflateConvergenceMs),
				pStr, fsStr, c.GuestOOMDelta, c.HostOOMDelta)
		}
		b.WriteString("\n")
		if rawAB, ok := s.Extra["ab_comparison"]; ok && rawAB != nil {
			if abBytes, err := json.Marshal(rawAB); err == nil {
				var ab struct {
					SettledMemSavedMiB     float64 `json:"settled_mem_saved_mib"`
					SettledMemReductionPct float64 `json:"settled_mem_reduction_pct"`
					Admission429Delta      int     `json:"admission_429_delta"`
					WakePingP99DeltaMs     float64 `json:"wake_ping_p99_delta_ms"`
					WakeExecP99DeltaMs     float64 `json:"wake_exec_p99_delta_ms"`
					PauseTotalDeltaMs      float64 `json:"pause_total_delta_ms"`
					FullSnapAckDeltaMs     float64 `json:"full_snapshot_ack_delta_ms"`
				}
				if json.Unmarshal(abBytes, &ab) == nil {
					fmt.Fprintf(b, "- **A/B (`reclaim` vs. `baseline`)**: saved `%.1f MiB` (`%.1f%%`), 429 delta `%+d`, wake P99 delta `ping %+.1f ms / exec %+.1f ms`, pause `%+.1f ms`, full-snapshot ACK `%+.1f ms`\n\n",
						ab.SettledMemSavedMiB, ab.SettledMemReductionPct, ab.Admission429Delta,
						ab.WakePingP99DeltaMs, ab.WakeExecP99DeltaMs, ab.PauseTotalDeltaMs, ab.FullSnapAckDeltaMs)
				}
			}
		}
		for _, c := range cohorts {
			for _, w := range c.Warnings {
				fmt.Fprintf(b, "- Warning (`%s`): %s\n", c.Mode, w)
			}
			for _, f := range c.FailureReasons {
				fmt.Fprintf(b, "- Failure (`%s`): %s\n", c.Mode, f)
			}
		}
		if restoreErr, _ := s.Extra["restore_error"].(string); restoreErr != "" {
			fmt.Fprintf(b, "- Failure (`restore`): %s\n", restoreErr)
		}
		b.WriteString("\n")
	}
}

type mixedWorkloadTierView struct {
	TargetTotal               int                  `json:"target_total"`
	TargetActive              int                  `json:"target_active"`
	TargetBurst               int                  `json:"target_burst"`
	TargetIdle                int                  `json:"target_idle"`
	ReadyActive               int                  `json:"ready_active"`
	ReadyIdle                 int                  `json:"ready_idle"`
	ActiveWorkersAliveEnd     int                  `json:"active_workers_alive_end"`
	DurationSeconds           float64              `json:"duration_seconds"`
	WavesCompleted            int                  `json:"waves_completed"`
	BurstCreateAttempted      int                  `json:"burst_create_attempted"`
	BurstCreateSucceeded      int                  `json:"burst_create_succeeded"`
	BurstCreateFailed         int                  `json:"burst_create_failed"`
	BurstAdmission429         int                  `json:"burst_admission_429"`
	BurstWaveCreateMeanRPS    float64              `json:"burst_wave_create_mean_rps"`
	BurstWaveCreatePeakRPS    float64              `json:"burst_wave_create_peak_rps"`
	BurstCreateAPIAck         *LatencyDist         `json:"burst_create_api_ack"`
	BurstCreateFirstPing      *LatencyDist         `json:"burst_create_first_ping"`
	BurstEndpointResolveDelta *LatencyDist         `json:"burst_endpoint_resolve_delta"`
	BurstExecAttempted        int                  `json:"burst_exec_attempted"`
	BurstExecSucceeded        int                  `json:"burst_exec_succeeded"`
	BurstExecFailed           int                  `json:"burst_exec_failed"`
	BurstExecLatency          *LatencyDist         `json:"burst_exec_latency"`
	BurstWaveTeardown         *LatencyDist         `json:"burst_wave_teardown_ms"`
	SteadyActiveExec          *LatencyDist         `json:"steady_active_exec"`
	MixedActiveExec           *LatencyDist         `json:"mixed_active_exec"`
	ActiveExecP99Ratio        float64              `json:"active_exec_p99_ratio"`
	SteadyActivePing          *LatencyDist         `json:"steady_active_ping"`
	MixedActivePing           *LatencyDist         `json:"mixed_active_ping"`
	SteadyIdlePing            *LatencyDist         `json:"steady_idle_ping"`
	MixedIdlePing             *LatencyDist         `json:"mixed_idle_ping"`
	IdlePingP99Ratio          float64              `json:"idle_ping_p99_ratio"`
	ResidentProbeTotal        int                  `json:"resident_probe_total"`
	ResidentProbeFailed       int                  `json:"resident_probe_failed"`
	SteadyHostCPUPct          float64              `json:"steady_host_cpu_pct"`
	SteadyMemUsedDeltaMiB     float64              `json:"steady_mem_used_delta_mib"`
	MixedHostCPUMeanPct       float64              `json:"mixed_host_cpu_mean_pct"`
	MixedHostCPUPeakPct       float64              `json:"mixed_host_cpu_peak_pct"`
	MixedHostLoad1mPeak       float64              `json:"mixed_host_load1m_peak"`
	CPUPressureSomeAvg10Peak  float64              `json:"cpu_psi_some_avg10_peak"`
	MemPressureFullAvg10Peak  float64              `json:"mem_psi_full_avg10_peak"`
	MemAvailableMinMiB        float64              `json:"mem_available_min_mib"`
	PeakMemUsedDeltaMiB       float64              `json:"peak_mem_used_delta_mib"`
	PeakFCPssTotalMiB         float64              `json:"peak_fc_pss_total_mib"`
	PeakFCPssPerSbxMiB        float64              `json:"peak_fc_pss_per_sbx_mib"`
	FastletDaemonCPUCores     float64              `json:"fastlet_daemon_cpu_cores"`
	PodLoad                   *egressScaleLoadView `json:"pod_load"`
	UblkdRSSPeakMiB           float64              `json:"ublkd_rss_peak_mib"`
	ProxyRSSPeakMiB           float64              `json:"proxy_rss_peak_mib"`
	OutboundEchoRequests      int64                `json:"outbound_echo_requests"`
	HostOOMKills              int64                `json:"host_oom_kills"`
	PodCgroupOOMKills         int64                `json:"pod_cgroup_oom_kills"`
	CgroupMemoryLimitMiB      float64              `json:"cgroup_memory_limit_mib"`
	CgroupMemoryPeakMiB       float64              `json:"cgroup_memory_peak_mib"`
	SandboxCgroupOOMKills     int64                `json:"sandbox_cgroup_oom_kills"`
	SiblingDaemonOOMKills     int64                `json:"sibling_daemon_oom_kills"`
	EscapedHostOOMKills       int64                `json:"escaped_host_oom_kills"`
	DaemonRestarts            int32                `json:"daemon_restarts"`
	AllDaemonsHealthy         bool                 `json:"all_daemons_healthy"`
	OOMWavesObserved          int                  `json:"oom_waves_observed"`
	ActiveOOMVictims          int                  `json:"active_oom_victims"`
	IdleOOMVictims            int                  `json:"idle_oom_victims"`
	AdmissionBlockedObserved  bool                 `json:"admission_blocked_observed"`
	OOMGuardProbeAttempted    int                  `json:"oom_guard_probe_attempted"`
	OOMGuardProbeRejected429  int                  `json:"oom_guard_probe_rejected_429"`
	AdmissionRecoveryMs       *LatencyDist         `json:"admission_recovery_ms"`
	PostOOMProbesAttempted    int                  `json:"post_oom_probes_attempted"`
	PostOOMProbesSucceeded    int                  `json:"post_oom_probes_succeeded"`
	PostOOMCreateFirstPing    *LatencyDist         `json:"post_oom_create_first_ping"`
	PostOOMExecLatency        *LatencyDist         `json:"post_oom_exec_latency"`
	DrainRecoverySeconds      float64              `json:"drain_recovery_seconds"`
	StoppedEarly              bool                 `json:"stopped_early"`
}

type mixedOOMIsolationView struct {
	Enabled                     bool    `json:"enabled"`
	TempPoolName                string  `json:"temp_pool_name"`
	OvercommitMemoryRatio       float64 `json:"overcommit_memory_ratio"`
	CgroupBudgetMiB             int     `json:"cgroup_budget_mib"`
	MaxSlots                    int     `json:"max_slots"`
	SandboxMemoryMiB            int     `json:"sandbox_memory_mib"`
	TotalSandboxCgroupOOMEvents int64   `json:"total_sandbox_cgroup_oom_events"`
	TotalSandboxCgroupOOMs      int64   `json:"total_sandbox_cgroup_oom_kills"`
	TotalSiblingDaemonOOMs      int64   `json:"total_sibling_daemon_oom_kills"`
	TotalPodOuterLocalOOMs      int64   `json:"total_pod_outer_local_oom_kills"`
	TotalHostVmstatOOMDelta     int64   `json:"total_host_vmstat_oom_delta"`
	TotalEscapedHostOOMs        int64   `json:"total_escaped_host_oom_kills"`
	TotalBurstExecFailed        int     `json:"total_burst_exec_failed"`
	TotalActiveOOMVictims       int     `json:"total_active_oom_victims"`
	TotalIdleOOMVictims         int     `json:"total_idle_oom_victims"`
	TotalDaemonRestarts         int32   `json:"total_daemon_restarts"`
	AllDaemonsHealthy           bool    `json:"all_daemons_healthy"`
	AdmissionBlockedObserved    bool    `json:"admission_blocked_observed"`
	OOMGuardProbeAttempted      int     `json:"oom_guard_probe_attempted"`
	OOMGuardProbeRejected429    int     `json:"oom_guard_probe_rejected_429"`
	PostOOMProbesAttempted      int     `json:"post_oom_probes_attempted"`
	PostOOMProbesSucceeded      int     `json:"post_oom_probes_succeeded"`
}

func extraRatioPercent(extra map[string]any, key string) (int, bool) {
	if extra == nil {
		return 0, false
	}
	switch v := extra[key].(type) {
	case float64:
		if v >= 0 {
			return int(v*100.0 + 0.5), true
		}
	case json.Number:
		if f, err := v.Float64(); err == nil && f >= 0 {
			return int(f*100.0 + 0.5), true
		}
	}
	return 0, false
}

func renderMixedWorkloadMarkdown(b *strings.Builder, suiteNames []string, suites map[string]SuiteResult) {
	for _, name := range suiteNames {
		s := suites[name]
		if name != "mixed-workload" && name != "mixed-oom-isolation" {
			continue
		}
		tiers := decodeExtraSlice[mixedWorkloadTierView](s.Extra, "tiers")
		if len(tiers) == 0 {
			continue
		}
		actPct, hasAct := extraRatioPercent(s.Extra, "active_ratio")
		burstPct, hasBurst := extraRatioPercent(s.Extra, "burst_ratio")
		idlePct, hasIdle := extraRatioPercent(s.Extra, "idle_ratio")
		if !hasAct && !hasBurst {
			actPct, burstPct, idlePct = 50, 30, 20
		} else if !hasIdle {
			idlePct = max(0, 100-actPct-burstPct)
		}
		heading := "Realistic Mixed Workload"
		if name == "mixed-oom-isolation" {
			heading = "Mixed-Workload Sandbox OOM Isolation & Blast-Radius"
		}
		fmt.Fprintf(b, "### %s (`%s` — %d%% Active + %d%% Burst + %d%% Idle)\n\n", heading, name, actPct, burstPct, idlePct)
		targetNode, _ := s.Extra["target_node"].(string)
		targetPod, _ := s.Extra["target_fastlet_pod"].(string)
		if targetNode != "" || targetPod != "" {
			fmt.Fprintf(b, "- **Single-Node Target**: node `%s`, Fastlet pod `%s`\n\n", targetNode, targetPod)
		}

		b.WriteString("#### Burst Lifecycle & Heavy Execution\n\n")
		fmt.Fprintf(b, "| Tier N (%d/%d/%d) | Window (s) | Waves | Burst Create OK/Att (429) | Wave Create RPS (Mean/Peak) | Create API P50/P99 (ms) | Ready-to-Ping P50/P99 (ms) | Endpoint Δ P50/P99 (ms) | Burst Task OK / P50/P99 (ms) | Wave Teardown P50/P99 (ms) |\n", actPct, burstPct, idlePct)
		b.WriteString("|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
		for _, t := range tiers {
			fmt.Fprintf(b, "| %d (%d/%d/%d) | %.0f | %d | %d/%d (%d) | %.1f / %.1f | %s | %s | %s | %d/%d (%s) | %s |\n",
				t.TargetTotal, t.TargetActive, t.TargetBurst, t.TargetIdle,
				t.DurationSeconds, t.WavesCompleted,
				t.BurstCreateSucceeded, t.BurstCreateAttempted, t.BurstAdmission429,
				t.BurstWaveCreateMeanRPS, t.BurstWaveCreatePeakRPS,
				formatDistP50P99(t.BurstCreateAPIAck),
				formatDistP50P99(t.BurstCreateFirstPing),
				formatDistP50P99(t.BurstEndpointResolveDelta),
				t.BurstExecSucceeded, t.BurstExecAttempted, formatDistP50P99(t.BurstExecLatency),
				formatDistP50P99(t.BurstWaveTeardown))
		}
		b.WriteString("\n")

		b.WriteString("#### Resident Active & Idle Tail-Latency Isolation\n\n")
		b.WriteString("| Tier N | Ready (Act/Idle) | Active Workers Alive | 70% Steady Active Exec P50/P99 (ms) | 100% Mixed Active Exec P50/P99 (ms) | Exec P99 Ratio | Mixed Active Ping P50/P99 (ms) | 70% Steady Idle Ping P50/P99 (ms) | 100% Mixed Idle Ping P50/P99 (ms) | Probe Fail |\n")
		b.WriteString("|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
		for _, t := range tiers {
			ratioStr := "-"
			if t.ActiveExecP99Ratio > 0 {
				ratioStr = fmt.Sprintf("%.2fx", t.ActiveExecP99Ratio)
			}
			fmt.Fprintf(b, "| %d | %d / %d | %d / %d | %s | %s | %s | %s | %s | %s | %d / %d |\n",
				t.TargetTotal, t.ReadyActive, t.ReadyIdle,
				t.ActiveWorkersAliveEnd, t.ReadyActive,
				formatDistP50P99(t.SteadyActiveExec),
				formatDistP50P99(t.MixedActiveExec),
				ratioStr,
				formatDistP50P99(t.MixedActivePing),
				formatDistP50P99(t.SteadyIdlePing),
				formatDistP50P99(t.MixedIdlePing),
				t.ResidentProbeFailed, t.ResidentProbeTotal)
		}
		b.WriteString("\n")

		b.WriteString("#### Single-Node Host & Component Resource Envelope\n\n")
		b.WriteString("| Tier N | 70% Steady CPU / ΔMem | Mixed CPU (Mean/Peak) | Peak Load1m | Peak PSI (CPU/Mem) | Peak ΔMem / Min Avail (GiB) | Peak FC PSS (Total / Avg MiB) | Fastlet CPU / RSS | Egress CPU / RSS / Echo | Ublkd / Proxy RSS (MiB) | OOM (H/C) | Drain (s) |\n")
		b.WriteString("|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
		for _, t := range tiers {
			flStr, egStr := "-", "-"
			if t.PodLoad != nil {
				flCPU := t.FastletDaemonCPUCores
				if flCPU <= 0 {
					flCPU = t.PodLoad.FastletCPUCores
				}
				flStr = fmt.Sprintf("%.2fc / %.0fM", flCPU, t.PodLoad.FastletRSSMiB)
				egStr = fmt.Sprintf("%.2fc / %.0fM / %d", t.PodLoad.EgressCPUCores, t.PodLoad.EgressGoRSSMiB+t.PodLoad.EgressMitmRSSMiB, t.OutboundEchoRequests)
			}
			drainStr := "-"
			if t.DrainRecoverySeconds > 0 {
				drainStr = fmt.Sprintf("%.1f", t.DrainRecoverySeconds)
			}
			fmt.Fprintf(b, "| %d | %.1f%% / %.1fG | %.1f%% / %.1f%% | %.1f | %.1f%% / %.2f%% | %.1f / %.1f | %.0f / %.1f | %s | %s | %.0f / %.0f | %d / %d | %s |\n",
				t.TargetTotal,
				t.SteadyHostCPUPct, t.SteadyMemUsedDeltaMiB/1024.0,
				t.MixedHostCPUMeanPct, t.MixedHostCPUPeakPct,
				t.MixedHostLoad1mPeak,
				t.CPUPressureSomeAvg10Peak, t.MemPressureFullAvg10Peak,
				t.PeakMemUsedDeltaMiB/1024.0, t.MemAvailableMinMiB/1024.0,
				t.PeakFCPssTotalMiB, t.PeakFCPssPerSbxMiB,
				flStr, egStr,
				t.UblkdRSSPeakMiB, t.ProxyRSSPeakMiB,
				t.HostOOMKills, t.PodCgroupOOMKills,
				drainStr)
		}
		b.WriteString("\n")

		if oomView := decodeExtraObject[mixedOOMIsolationView](s.Extra, "oom_isolation"); oomView != nil && (oomView.Enabled || oomView.CgroupBudgetMiB > 0) {
			b.WriteString("#### Sandbox OOM Isolation, Daemon Blast-Radius & Self-Healing\n\n")
			fmt.Fprintf(b, "- **Cgroup Budget & Overcommit**: pool `%s`, `memory.max = %.1f GiB` (`%d MiB`, `%d` slots × `%d MiB` sandbox @ `%.1fx` memory overcommit)\n",
				oomView.TempPoolName, float64(oomView.CgroupBudgetMiB)/1024.0, oomView.CgroupBudgetMiB, oomView.MaxSlots, oomView.SandboxMemoryMiB, oomView.OvercommitMemoryRatio)
			fmt.Fprintf(b, "- **Blast-Radius Verdict**: sandbox cgroup OOM kills = `%d` (`oom` source events = `%d`), sibling daemon (`fastlet`/`egress`/`fastlet-proxy`) OOM kills = `%d`, outer pod OOM kills = `%d`, escaped non-sandbox host OOM kills = `%d`, daemon restarts = `%d`, all daemons & host healthy = `%v`\n\n",
				oomView.TotalSandboxCgroupOOMs, oomView.TotalSandboxCgroupOOMEvents, oomView.TotalSiblingDaemonOOMs, oomView.TotalPodOuterLocalOOMs, oomView.TotalEscapedHostOOMs, oomView.TotalDaemonRestarts, oomView.AllDaemonsHealthy)

			b.WriteString("| Tier N | Cgroup Peak / Limit (GiB) | OOM Waves | Sandbox Cgroup OOMs | Victims (Burst / Active / Idle) | Daemon & Host Escape (Sib / Host / Restarts) | ResourceAware Blocked / 429 Probe | Admission Recovery P50/P99 (ms) | Post-OOM Self-Heal OK (Ping / Exec+Egress P50/P99 ms) |\n")
			b.WriteString("|---:|---:|---:|---:|---:|---:|---:|---:|---:|\n")
			for _, t := range tiers {
				guardStr := fmt.Sprintf("%v (%d/%d)", t.AdmissionBlockedObserved, t.OOMGuardProbeRejected429, t.OOMGuardProbeAttempted)
				healStr := "-"
				if t.PostOOMProbesAttempted > 0 {
					healStr = fmt.Sprintf("%d/%d (%s / %s)",
						t.PostOOMProbesSucceeded, t.PostOOMProbesAttempted,
						formatDistP50P99(t.PostOOMCreateFirstPing), formatDistP50P99(t.PostOOMExecLatency))
				}
				fmt.Fprintf(b, "| %d | %.1f / %.1f | %d | %d | %d / %d / %d | %d / %d / %d | %s | %s | %s |\n",
					t.TargetTotal,
					t.CgroupMemoryPeakMiB/1024.0, t.CgroupMemoryLimitMiB/1024.0,
					t.OOMWavesObserved,
					t.SandboxCgroupOOMKills,
					t.BurstExecFailed, t.ActiveOOMVictims, t.IdleOOMVictims,
					t.SiblingDaemonOOMKills, t.EscapedHostOOMKills, t.DaemonRestarts,
					guardStr,
					formatDistP50P99(t.AdmissionRecoveryMs),
					healStr)
			}
			b.WriteString("\n")
		}
		if rawReasons, ok := s.Extra["failure_reasons"]; ok && rawReasons != nil {
			if rb, err := json.Marshal(rawReasons); err == nil {
				var reasons []string
				if json.Unmarshal(rb, &reasons) == nil {
					for _, reason := range reasons {
						fmt.Fprintf(b, "- Failure: %s\n", reason)
					}
					if len(reasons) > 0 {
						b.WriteString("\n")
					}
				}
			}
		}
	}
}

func renderVolumeSuitesMarkdown(b *strings.Builder, suiteNames []string, suites map[string]SuiteResult) {
	for _, name := range suiteNames {
		s := suites[name]
		if s.Extra == nil {
			continue
		}
		switch name {
		case "volume-benchmark":
			scenarios, _ := s.Extra["scenarios"].(map[string]any)
			if len(scenarios) == 0 {
				continue
			}
			b.WriteString("### VirtIO-BLK Volume Benchmark (`volume-benchmark`)\n\n")
			keys := make([]string, 0, len(scenarios))
			for k := range scenarios {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			b.WriteString("| Scenario | Status | Key Metrics |\n")
			b.WriteString("|---|---|---|\n")
			for _, k := range keys {
				scMap, _ := scenarios[k].(map[string]any)
				st, _ := scMap["status"].(string)
				if st == "" {
					st = "unknown"
				}
				summary := sanitizeMarkdownCell(formatVolumeScenarioSummary(k, scMap), 200)
				fmt.Fprintf(b, "| `%s` | %s | %s |\n", k, sanitizeMarkdownCell(st, 40), summary)
			}
			b.WriteString("\n")
		case "volume-fault":
			scenarios, _ := s.Extra["scenarios"].(map[string]any)
			if len(scenarios) == 0 {
				continue
			}
			b.WriteString("### VirtIO-BLK Volume Fault Recovery (`volume-fault`)\n\n")
			keys := make([]string, 0, len(scenarios))
			for k := range scenarios {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			b.WriteString("| Drill | Status | Duration (s) | Detail |\n")
			b.WriteString("|---|---|---:|---|\n")
			for _, k := range keys {
				scMap, _ := scenarios[k].(map[string]any)
				st, _ := scMap["status"].(string)
				dur, _ := scMap["duration_s"].(float64)
				detail, _ := scMap["error"].(string)
				if detail == "" {
					detail = "all invariants verified"
				} else {
					detail = sanitizeMarkdownCell(detail, 200)
				}
				fmt.Fprintf(b, "| `%s` | %s | %.2f | %s |\n", k, sanitizeMarkdownCell(st, 40), dur, detail)
			}
			b.WriteString("\n")
		}
	}
}

func formatVolumeScenarioSummary(scenario string, sc map[string]any) string {
	if sc == nil {
		return "-"
	}
	if errMsg, _ := sc["error"].(string); errMsg != "" {
		return sanitizeMarkdownCell(errMsg, 200)
	}
	switch scenario {
	case "lifecycle":
		if cases, ok := sc["cases"].(map[string]any); ok {
			var parts []string
			for _, k := range []string{"no_volume", "cold_new_default", "cold_new_sync", "warm_reattach", "cross_node_cold_reattach"} {
				if cm, ok := cases[k].(map[string]any); ok {
					if d := decodeExtraObject[LatencyDist](cm, "ready_ms"); d != nil {
						parts = append(parts, fmt.Sprintf("%s=%.1fms P50", k, d.P50Ms))
					}
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, ", ")
			}
		}
	case "burst-rwo", "rox-fanout":
		if tiers, ok := sc["tiers"].(map[string]any); ok {
			var tKeys []string
			for k := range tiers {
				tKeys = append(tKeys, k)
			}
			sort.Slice(tKeys, func(i, j int) bool {
				ai, ei := strconv.Atoi(tKeys[i])
				aj, ej := strconv.Atoi(tKeys[j])
				if ei == nil && ej == nil {
					return ai < aj
				}
				return tKeys[i] < tKeys[j]
			})
			var parts []string
			for _, k := range tKeys {
				if tm, ok := tiers[k].(map[string]any); ok {
					if d := decodeExtraObject[LatencyDist](tm, "ready_ms"); d != nil {
						parts = append(parts, fmt.Sprintf("c=%s: %.1fms P50", k, d.P50Ms))
					}
				}
			}
			if len(parts) > 0 {
				return strings.Join(parts, ", ")
			}
		}
	case "density-ramp":
		if drain, ok := sc["drain_wall_s"].(float64); ok {
			return fmt.Sprintf("drain=%.2fs", drain)
		}
	case "mixed-soak":
		if total, ok := sc["total_soak_operations"].(float64); ok {
			return fmt.Sprintf("%.0f soak ops", total)
		}
		if total, ok := sc["total_soak_operations"].(int64); ok {
			return fmt.Sprintf("%d soak ops", total)
		}
	case "dataplane-io":
		if scs, ok := sc["storage_classes"].(map[string]any); ok {
			var parts []string
			for scName, raw := range scs {
				if m, ok := raw.(map[string]any); ok {
					if sq, ok := m["sqlite_wal"].(map[string]any); ok {
						if tps, ok := sq["tps"].(float64); ok {
							parts = append(parts, fmt.Sprintf("%s sqlite=%.1f TPS", scName, tps))
						}
					}
				}
			}
			sort.Strings(parts)
			if len(parts) > 0 {
				return strings.Join(parts, ", ")
			}
		}
	}
	return "completed"
}
