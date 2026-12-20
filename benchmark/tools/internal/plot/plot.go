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

package plot

import (
	"encoding/json"
	"fmt"
	"html"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

const htmlApacheLicenseHeader = `<!--
Copyright 2026 The OpenSandbox Authors

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
-->
`

// MATLAB `lines` scientific color palette.
const (
	matlabBlue   = "#0072BD"
	matlabOrange = "#D95319"
	matlabAmber  = "#EDB120"
	matlabPurple = "#7E2F8E"
	matlabGreen  = "#77AC30"
	matlabCyan   = "#4DBEEE"
	matlabRed    = "#A2142F"
	matlabGray   = "#C8C8C8"
)

// Options configures HTML report generation for opensandbox-bench plot.
type Options struct {
	Title          string
	HostMemoryPath string
	HostMemory     *HostMemoryProfile
}

// HostMemoryProfile matches the host-memory-profile.json schema emitted alongside density-ramp runs.
type HostMemoryProfile struct {
	TargetNode            string               `json:"target_node"`
	FastletPod            string               `json:"fastlet_pod,omitempty"`
	RuntimePod            string               `json:"runtime_pod,omitempty"`
	SampleIntervalSeconds float64              `json:"sample_interval_seconds,omitempty"`
	TotalSamples          int                  `json:"total_samples,omitempty"`
	Baseline              *HostMemoryBaseline  `json:"baseline_0_sandboxes,omitempty"`
	StepSnapshots         []HostMemorySnapshot `json:"step_snapshots,omitempty"`
	PeakSnapshot          *HostMemorySnapshot  `json:"peak_snapshot,omitempty"`
	PostDrainSnapshot     *HostMemorySnapshot  `json:"post_drain_0_sandboxes,omitempty"`
}

type HostMemoryBaseline struct {
	MemTotalMiB          float64 `json:"mem_total_mib"`
	MemAvailableMiB      float64 `json:"mem_available_mib"`
	SlabMiB              float64 `json:"slab_mib"`
	FastletRSSMiB        float64 `json:"fastlet_rss_mib"`
	EgressRSSMiB         float64 `json:"egress_rss_mib"`
	OverlayBDUblkdRSSMiB float64 `json:"overlaybd_ublkd_rss_mib"`
	FastletProxyRSSMiB   float64 `json:"fastlet_proxy_rss_mib"`
}

type HostMemorySnapshot struct {
	Label                              string   `json:"label"`
	FirecrackerCount                   int      `json:"firecracker_count"`
	MemAvailableMiB                    float64  `json:"mem_available_mib"`
	HostMemAvailableDeltaMiB           float64  `json:"host_mem_available_delta_mib"`
	HostMemAvailableDeltaMiBPerSandbox *float64 `json:"host_mem_available_delta_mib_per_sandbox"`
	SlabDeltaMiB                       float64  `json:"slab_delta_mib"`
	FirecrackerRSSMiBPerSandbox        float64  `json:"firecracker_rss_mib_per_sandbox"`
	FirecrackerPSSMiBPerSandbox        float64  `json:"firecracker_pss_mib_per_sandbox"`
	FirecrackerPrivateDirtyMiBPerSbx   float64  `json:"firecracker_private_dirty_mib_per_sandbox"`
	FastletRSSMiB                      float64  `json:"fastlet_rss_mib"`
	EgressRSSMiB                       float64  `json:"egress_rss_mib"`
	OverlayBDUblkdRSSMiB               float64  `json:"overlaybd_ublkd_rss_mib"`
	FastletProxyRSSMiB                 float64  `json:"fastlet_proxy_rss_mib"`
}

// LoadHostMemoryProfile reads a host-memory-profile.json file from disk.
func LoadHostMemoryProfile(path string) (*HostMemoryProfile, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read host memory profile %q: %w", path, err)
	}
	var p HostMemoryProfile
	if err := json.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("unmarshal host memory profile %q: %w", path, err)
	}
	return &p, nil
}

// WriteHTML renders the report and writes a self-contained single-file HTML document to outputPath.
func WriteHTML(rep *report.Report, outputPath string, opts Options) error {
	content, err := RenderHTML(rep, opts)
	if err != nil {
		return err
	}
	if dir := filepath.Dir(outputPath); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("create output directory %q: %w", dir, err)
		}
	}
	if err := os.WriteFile(outputPath, []byte(content), 0o644); err != nil {
		return fmt.Errorf("write html report %q: %w", outputPath, err)
	}
	return nil
}

func defaultReportTitle(rep *report.Report) string {
	if rep == nil {
		return "OpenSandbox Benchmark Technical Report"
	}
	tag := strings.TrimSpace(rep.Provenance.OpenSandboxTag)
	rt := strings.TrimSpace(rep.Provenance.Runtime)
	if tag != "" {
		return fmt.Sprintf("OpenSandbox %s Benchmark Report", tag)
	}
	if rt != "" {
		return fmt.Sprintf("OpenSandbox Benchmark Report — %s", rt)
	}
	return "OpenSandbox Benchmark Technical Report"
}

// RenderHTML builds a standalone, zero-external-CDN interactive HTML benchmark report
// styled with MATLAB scientific plots and academic technical report typography.
func RenderHTML(rep *report.Report, opts Options) (string, error) {
	if rep == nil {
		return "", fmt.Errorf("report must not be nil")
	}
	hostMem := opts.HostMemory
	if hostMem == nil && strings.TrimSpace(opts.HostMemoryPath) != "" {
		loaded, err := LoadHostMemoryProfile(opts.HostMemoryPath)
		if err != nil {
			return "", err
		}
		hostMem = loaded
	}

	title := strings.TrimSpace(opts.Title)
	if title == "" {
		title = defaultReportTitle(rep)
	}

	secNum := 0
	nextSec := func() int {
		secNum++
		return secNum
	}
	figNum := 0
	nextFig := func() int {
		figNum++
		return figNum
	}

	var body strings.Builder

	// Section 1: Executive Summary
	body.WriteString(renderSummarySection(nextSec(), rep, hostMem))

	// Section 2: Experimental Setup
	if envSec := renderEnvironmentSpecsSection(nextSec(), rep); envSec != "" {
		body.WriteString(envSec)
	} else {
		secNum--
	}

	// Section 3: Lifecycle Performance (Concurrency Knee + Latency Quantiles)
	var burstLevels []burstLevelData
	if sb, ok := rep.Suites["schedule-burst"]; ok {
		burstLevels = extractBurstLevels(sb.Extra)
	}
	cdfSuiteName, ackDist, pingDist, hasCDF := selectCDFLatencies(rep)
	if len(burstLevels) > 0 || hasCDF {
		body.WriteString(renderLifecycleSection(nextSec(), nextFig, burstLevels, cdfSuiteName, ackDist, pingDist, hasCDF))
	}

	// Section 4: High-Density & Memory Scaling
	densitySuite, hasDensity := rep.Suites["density-ramp"]
	var densitySteps []densityStepData
	if hasDensity {
		densitySteps = extractDensitySteps(densitySuite.Extra)
	}
	if len(densitySteps) > 0 || (hostMem != nil && len(hostMem.StepSnapshots) > 0) {
		body.WriteString(renderDensityMemorySection(nextSec(), nextFig(), densitySteps, hostMem))
	}

	// Section 5: Data-Plane & Isolation
	mb, hasMB := rep.Suites["dataplane-microbench"]
	nn, hasNN := rep.Suites["noisy-neighbor"]
	if hasMB || hasNN {
		body.WriteString(renderDataplaneAndIsolationSection(nextSec(), nextFig, mb, hasMB, nn, hasNN))
	}

	// Optional Section: RootfsOnly Snapshot & Cold-Boot Restore
	if rr, ok := rep.Suites["rootfs-only-restore"]; ok {
		if sec := renderRootfsOnlyRestoreSection(nextSec(), nextFig, rr); sec != "" {
			body.WriteString(sec)
		} else {
			secNum--
		}
	}

	// Final Section: Suite Summary & Stability / Leak Audit
	body.WriteString(renderSuiteOverviewAndAuditSection(nextSec(), rep))

	var doc strings.Builder
	doc.WriteString("<!DOCTYPE html>\n")
	doc.WriteString(htmlApacheLicenseHeader)
	doc.WriteString("<html lang=\"en\">\n<head>\n")
	doc.WriteString("<meta charset=\"utf-8\">\n")
	doc.WriteString("<meta name=\"viewport\" content=\"width=device-width, initial-scale=1\">\n")
	doc.WriteString(fmt.Sprintf("<title>%s</title>\n", html.EscapeString(title)))
	doc.WriteString("<style>\n")
	doc.WriteString(reportCSS)
	doc.WriteString("\n</style>\n</head>\n<body>\n")
	doc.WriteString("<main class=\"container\">\n")
	doc.WriteString(renderHeader(title, rep))
	doc.WriteString(body.String())
	doc.WriteString(renderFooter(rep))
	doc.WriteString("</main>\n")
	doc.WriteString("<div id=\"tooltip\" class=\"tooltip\" role=\"status\" aria-live=\"polite\"></div>\n")
	doc.WriteString("<script>\n")
	doc.WriteString(reportJS)
	doc.WriteString("\n</script>\n</body>\n</html>\n")
	return doc.String(), nil
}

type burstLevelData struct {
	Concurrency int                           `json:"concurrency"`
	Attempts    int                           `json:"attempts"`
	Succeeded   int                           `json:"succeeded"`
	Failed      int                           `json:"failed"`
	RPS         float64                       `json:"scheduling_throughput_rps"`
	Latencies   map[string]report.LatencyDist `json:"latencies"`
}

func (b burstLevelData) successPct() float64 {
	if b.Attempts <= 0 {
		return 0
	}
	return float64(b.Succeeded) * 100.0 / float64(b.Attempts)
}

func (b burstLevelData) failurePct() float64 {
	if b.Attempts <= 0 {
		return 0
	}
	return float64(b.Failed) * 100.0 / float64(b.Attempts)
}

func (b burstLevelData) ackP99Ms() float64 {
	if d, ok := b.Latencies["t_api_ack"]; ok {
		return d.P99Ms
	}
	return 0
}

// FindZeroErrorKnee returns the index of the highest concurrency level in the
// contiguous zero-error prefix starting from the lowest concurrency level.
// It stops immediately upon encountering the first level with Failed > 0 so an
// overloaded higher level is never misclassified as a zero-error knee.
func FindZeroErrorKnee(levels []burstLevelData) int {
	if len(levels) == 0 {
		return -1
	}
	order := make([]int, len(levels))
	for i := range levels {
		order[i] = i
	}
	sort.Slice(order, func(i, j int) bool {
		return levels[order[i]].Concurrency < levels[order[j]].Concurrency
	})
	knee := -1
	for _, idx := range order {
		lvl := levels[idx]
		if lvl.Attempts <= 0 || lvl.Failed > 0 {
			break
		}
		knee = idx
	}
	return knee
}

func extractBurstLevels(extra map[string]any) []burstLevelData {
	if extra == nil {
		return nil
	}
	raw, ok := extra["levels"]
	if !ok || raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var levels []burstLevelData
	if err := json.Unmarshal(b, &levels); err != nil {
		return nil
	}
	sort.Slice(levels, func(i, j int) bool { return levels[i].Concurrency < levels[j].Concurrency })
	return levels
}

type densityStepData struct {
	TargetCount   int     `json:"target_count"`
	LiveSandboxes int     `json:"live_sandboxes"`
	PingP99Ms     float64 `json:"ping_p99_ms"`
	PingHealthy   int     `json:"ping_healthy"`
	PingSampled   int     `json:"ping_sampled"`
	report.DensityRampMemoryDeltas
	FCPssMiBPerSbx float64 `json:"fc_pss_mib_per_sbx"`
	FCRssMiBPerSbx float64 `json:"fc_rss_mib_per_sbx"`
}

func (st densityStepData) hostMemoryLabel(unit string) string {
	if st.DeltaMemAvailableMiBPerSbx != nil {
		return fmt.Sprintf("%.2f%s", *st.DeltaMemAvailableMiBPerSbx, unit)
	}
	if st.MemoryDeltaCoveredSandboxes != nil {
		return fmt.Sprintf("N/A (%d/%d)", *st.MemoryDeltaCoveredSandboxes, st.LiveSandboxes)
	}
	return "N/A"
}

func (st densityStepData) withHostMemorySnapshot(snap *HostMemorySnapshot) densityStepData {
	st.MemoryDeltaCoveredSandboxes = nil
	st.DeltaMemAvailableMiBPerSbx = snap.HostMemAvailableDeltaMiBPerSandbox
	st.FCPssMiBPerSbx = snap.FirecrackerPSSMiBPerSandbox
	return st
}

func (snap *HostMemorySnapshot) densityStep() densityStepData {
	return densityStepData{LiveSandboxes: snap.FirecrackerCount}.withHostMemorySnapshot(snap)
}

func densityMemorySteps(steps []densityStepData, hostMem *HostMemoryProfile) []densityStepData {
	if hostMem == nil || len(hostMem.StepSnapshots) == 0 {
		return steps
	}
	if len(steps) == 0 {
		out := make([]densityStepData, 0, len(hostMem.StepSnapshots))
		for i := range hostMem.StepSnapshots {
			out = append(out, hostMem.StepSnapshots[i].densityStep())
		}
		return out
	}
	out := make([]densityStepData, 0, len(steps))
	for _, st := range steps {
		out = append(out, st.withHostMemorySnapshot(nearestMemorySnapshot(hostMem.StepSnapshots, st.LiveSandboxes)))
	}
	return out
}

func peakDensityStep(steps []densityStepData) *densityStepData {
	var peak *densityStepData
	for i := range steps {
		if peak == nil || steps[i].LiveSandboxes >= peak.LiveSandboxes {
			peak = &steps[i]
		}
	}
	return peak
}

func extractDensitySteps(extra map[string]any) []densityStepData {
	if extra == nil {
		return nil
	}
	raw, ok := extra["steps"]
	if !ok || raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var steps []densityStepData
	if err := json.Unmarshal(b, &steps); err != nil {
		return nil
	}
	return steps
}

func selectCDFLatencies(rep *report.Report) (string, *report.LatencyDist, *report.LatencyDist, bool) {
	preferred := []string{"schedule-burst", "steady-churn", "density-ramp", "pause-resume", "wake-storm"}
	seen := make(map[string]bool, len(preferred))
	check := func(name string) (string, *report.LatencyDist, *report.LatencyDist, bool) {
		sr, ok := rep.Suites[name]
		if !ok || len(sr.Latencies) == 0 {
			return "", nil, nil, false
		}
		var ackPtr, pingPtr *report.LatencyDist
		if d, ok := sr.Latencies["t_api_ack"]; ok && d.Count > 0 {
			cp := d
			ackPtr = &cp
		}
		if d, ok := sr.Latencies["t_first_ping"]; ok && d.Count > 0 {
			cp := d
			pingPtr = &cp
		}
		if ackPtr != nil || pingPtr != nil {
			return name, ackPtr, pingPtr, true
		}
		return "", nil, nil, false
	}
	for _, name := range preferred {
		seen[name] = true
		if s, a, p, ok := check(name); ok {
			return s, a, p, true
		}
	}
	names := make([]string, 0, len(rep.Suites))
	for k := range rep.Suites {
		if !seen[k] {
			names = append(names, k)
		}
	}
	sort.Strings(names)
	for _, name := range names {
		if s, a, p, ok := check(name); ok {
			return s, a, p, true
		}
	}
	return "", nil, nil, false
}

func pluralize(n int, singular, plural string) string {
	if n == 1 {
		return fmt.Sprintf("1 %s", singular)
	}
	return fmt.Sprintf("%d %s", n, plural)
}

func leakAuditFailureSummary(la *report.LeakAudit) string {
	if la == nil {
		return ""
	}
	if la.Passed {
		if la.ExpectedSandboxOOMKills > 0 {
			return fmt.Sprintf("OOM %d (expected %d) · Residual CR %d", la.HostOOMKills+la.PodCgroupOOMKills, la.ExpectedSandboxOOMKills, la.ResidualSandboxCRs)
		}
		return fmt.Sprintf("OOM %d · Residual CR %d", la.HostOOMKills+la.PodCgroupOOMKills, la.ResidualSandboxCRs)
	}
	if len(la.Failures) > 0 {
		shown := la.Failures
		suffix := ""
		if len(shown) > 2 {
			suffix = fmt.Sprintf(" (+%d more)", len(shown)-2)
			shown = shown[:2]
		}
		return strings.Join(shown, "; ") + suffix
	}
	var failed []string
	unintendedHostOOM := max(0, la.HostOOMKills-la.ExpectedSandboxOOMKills)
	if unintendedHostOOM+la.PodCgroupOOMKills > 0 {
		failed = append(failed, fmt.Sprintf("oom=%d", unintendedHostOOM+la.PodCgroupOOMKills))
	}
	if la.ResidualSandboxCRs > 0 {
		failed = append(failed, fmt.Sprintf("residual_cr=%d", la.ResidualSandboxCRs))
	}
	if la.OrphanedUblkDevices > 0 {
		failed = append(failed, fmt.Sprintf("orphaned_ublk_devices=%d", la.OrphanedUblkDevices))
	}
	if la.LeakedFirecrackerPIDs > 0 {
		failed = append(failed, fmt.Sprintf("leaked_fc_pids=%d", la.LeakedFirecrackerPIDs))
	}
	if la.LostCleanSlots > 0 {
		failed = append(failed, fmt.Sprintf("lost_clean_slots=%d", la.LostCleanSlots))
	}
	if la.Incomplete {
		failed = append(failed, "telemetry incomplete")
	}
	if len(failed) > 0 {
		return strings.Join(failed, " · ")
	}
	return "audit gate failed"
}

// --- MATLAB SVG Primitives ---

type legendItem struct {
	Kind      string // "bar", "line"
	Label     string
	Color     string
	DashArray string
	Marker    string // "circle", "square", "triangle", "diamond", ""
	Hollow    bool
}

func renderMATLABBox(svg *strings.Builder, x, y, w, h float64) {
	svg.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="0" fill="none" stroke="#000000" stroke-width="1"/>`, x, y, w, h))
}

func renderMATLABYGridAndTicks(svg *strings.Builder, padL, padT, plotW, plotH float64, ticks int, maxVal float64, fmtLabel func(float64) string) {
	const tickLen = 4.0
	for i := 0; i <= ticks; i++ {
		frac := float64(i) / float64(ticks)
		y := padT + plotH*(1-frac)
		if i > 0 && i < ticks {
			svg.WriteString(fmt.Sprintf(`<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" class="grid-line"/>`, padL, y, padL+plotW, y))
		}
		// Inward ticks on left and right axes.
		svg.WriteString(fmt.Sprintf(`<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" class="axis-tick"/>`, padL, y, padL+tickLen, y))
		svg.WriteString(fmt.Sprintf(`<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" class="axis-tick"/>`, padL+plotW-tickLen, y, padL+plotW, y))
		svg.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="end" class="axis-label">%s</text>`, padL-6, y+3.5, html.EscapeString(fmtLabel(maxVal*frac))))
	}
}

func renderMATLABXTick(svg *strings.Builder, x, padT, plotH float64, label string) {
	const tickLen = 4.0
	// Inward ticks on bottom and top axes.
	svg.WriteString(fmt.Sprintf(`<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" class="axis-tick"/>`, x, padT+plotH, x, padT+plotH-tickLen))
	svg.WriteString(fmt.Sprintf(`<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" class="axis-tick"/>`, x, padT, x, padT+tickLen))
	if label != "" {
		svg.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="middle" class="axis-label">%s</text>`, x, padT+plotH+15, html.EscapeString(label)))
	}
}

func renderSVGMarker(shape string, cx, cy, r float64, stroke, fill string, strokeWidth float64, tip string) string {
	extra := ""
	if tip != "" {
		extra = fmt.Sprintf(` class="hoverable" tabindex="0" data-tip="%s"`, html.EscapeString(tip))
	}
	switch shape {
	case "square":
		side := r * 1.85
		return fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="0" fill="%s" stroke="%s" stroke-width="%.1f"%s/>`,
			cx-side/2, cy-side/2, side, side, fill, stroke, strokeWidth, extra)
	case "triangle":
		pts := fmt.Sprintf("%.1f,%.1f %.1f,%.1f %.1f,%.1f",
			cx, cy-r*1.25, cx-r*1.1, cy+r*0.9, cx+r*1.1, cy+r*0.9)
		return fmt.Sprintf(`<polygon points="%s" fill="%s" stroke="%s" stroke-width="%.1f"%s/>`,
			pts, fill, stroke, strokeWidth, extra)
	case "diamond":
		d := r * 1.25
		pts := fmt.Sprintf("%.1f,%.1f %.1f,%.1f %.1f,%.1f %.1f,%.1f",
			cx, cy-d, cx+d, cy, cx, cy+d, cx-d, cy)
		return fmt.Sprintf(`<polygon points="%s" fill="%s" stroke="%s" stroke-width="%.1f"%s/>`,
			pts, fill, stroke, strokeWidth, extra)
	default: // circle
		return fmt.Sprintf(`<circle cx="%.1f" cy="%.1f" r="%.1f" fill="%s" stroke="%s" stroke-width="%.1f"%s/>`,
			cx, cy, r, fill, stroke, strokeWidth, extra)
	}
}

// renderMATLABLegendBox renders a sharp 1px black-bordered white-fill legend box
// aligned to rightEdge (or centered if rightEdge <= 0) at top y.
func renderMATLABLegendBox(rightEdge, y float64, items []legendItem) string {
	if len(items) == 0 {
		return ""
	}
	const (
		padX    = 7.0
		itemGap = 11.0
		boxH    = 20.0
		symW    = 18.0
	)
	widths := make([]float64, len(items))
	totalW := padX * 2
	for i, it := range items {
		// Approximate Helvetica 9.5px character advance (~5.4px average).
		w := symW + 4.0 + float64(len([]rune(it.Label)))*5.4
		widths[i] = w
		totalW += w
		if i > 0 {
			totalW += itemGap
		}
	}
	boxX := rightEdge - totalW
	if boxX < 4 {
		boxX = 4
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="0" fill="#ffffff" stroke="#000000" stroke-width="1"/>`, boxX, y, totalW, boxH))
	curX := boxX + padX
	midY := y + boxH/2.0
	for i, it := range items {
		if it.Kind == "bar" {
			b.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="12" height="9" rx="0" fill="%s" stroke="#111111" stroke-width="0.8"/>`, curX+2, midY-4.5, it.Color))
		} else {
			dash := ""
			if it.DashArray != "" {
				dash = fmt.Sprintf(` stroke-dasharray="%s"`, it.DashArray)
			}
			b.WriteString(fmt.Sprintf(`<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1.6"%s/>`, curX, midY, curX+symW, midY, it.Color, dash))
			if it.Marker != "" {
				fill := it.Color
				if it.Hollow {
					fill = "#ffffff"
				}
				b.WriteString(renderSVGMarker(it.Marker, curX+symW/2, midY, 2.8, it.Color, fill, 1.3, ""))
			}
		}
		b.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" class="legend-label">%s</text>`, curX+symW+4, midY+3.2, html.EscapeString(it.Label)))
		curX += widths[i] + itemGap
	}
	return b.String()
}

// --- Paper Header & Sections ---

func renderHeader(title string, rep *report.Report) string {
	var b strings.Builder
	b.WriteString("<header class=\"paper-header\">\n")
	b.WriteString("<div class=\"paper-kicker\">OpenSandbox Performance Technical Report</div>\n")
	b.WriteString(fmt.Sprintf("<h1>%s</h1>\n", html.EscapeString(title)))

	var meta []string
	if rep.Provenance.Runtime != "" {
		meta = append(meta, fmt.Sprintf("Runtime: <code>%s</code>", html.EscapeString(rep.Provenance.Runtime)))
	}
	if rep.Provenance.OpenSandboxTag != "" {
		tag := rep.Provenance.OpenSandboxTag
		if sha := shortSHA(rep.Provenance.OpenSandboxCommit); sha != "n/a" {
			tag += " (" + sha + ")"
		}
		meta = append(meta, fmt.Sprintf("Release: <code>%s</code>", html.EscapeString(tag)))
	}
	if rep.Environment.KubernetesVersion != "" {
		meta = append(meta, fmt.Sprintf("Kubernetes: <code>%s</code>", html.EscapeString(rep.Environment.KubernetesVersion)))
	}
	if rep.Environment.PoolMode != "" {
		meta = append(meta, fmt.Sprintf("Pool: <code>%s</code>", html.EscapeString(rep.Environment.PoolMode)))
	}
	if !rep.Provenance.Timestamp.IsZero() {
		meta = append(meta, fmt.Sprintf("Generated: <code>%s</code>", rep.Provenance.Timestamp.UTC().Format("2006-01-02 15:04 UTC")))
	}
	if len(meta) > 0 {
		b.WriteString("<div class=\"meta-row\">" + strings.Join(meta, "<span class=\"meta-sep\">·</span>") + "</div>\n")
	}
	b.WriteString("</header>\n")
	return b.String()
}

func renderSummarySection(secNum int, rep *report.Report, hostMem *HostMemoryProfile) string {
	type summaryRow struct {
		Metric  string
		Value   string
		Details string
	}
	var rows []summaryRow

	if len(rep.Suites) > 0 {
		passed := 0
		var failedNames []string
		names := make([]string, 0, len(rep.Suites))
		for k := range rep.Suites {
			names = append(names, k)
		}
		sort.Strings(names)
		for _, k := range names {
			if rep.Suites[k].Status == "passed" {
				passed++
			} else {
				failedNames = append(failedNames, k)
			}
		}
		sub := "All executed suites passed"
		if len(failedNames) > 0 {
			if len(failedNames) <= 2 {
				sub = "Failed: " + strings.Join(failedNames, ", ")
			} else {
				sub = fmt.Sprintf("Failed: %s (+%d)", strings.Join(failedNames[:2], ", "), len(failedNames)-2)
			}
		}
		rows = append(rows, summaryRow{
			Metric:  "Suites Passed",
			Value:   fmt.Sprintf("%d / %d", passed, len(rep.Suites)),
			Details: sub,
		})
	}

	if sb, ok := rep.Suites["schedule-burst"]; ok {
		levels := extractBurstLevels(sb.Extra)
		if kneeIdx := FindZeroErrorKnee(levels); kneeIdx >= 0 {
			k := levels[kneeIdx]
			rows = append(rows, summaryRow{
				Metric:  "Zero-Error Concurrency Knee",
				Value:   fmt.Sprintf("c=%d (%.1f RPS)", k.Concurrency, k.RPS),
				Details: fmt.Sprintf("t_api_ack P99 %.1f ms; 100%% success in contiguous prefix", k.ackP99Ms()),
			})
		}
		if d, ok := sb.Latencies["t_first_ping"]; ok && d.Count > 0 {
			rows = append(rows, summaryRow{
				Metric:  "First Ping Latency (P50 / P99)",
				Value:   fmt.Sprintf("%.1f / %.1f ms", d.P50Ms, d.P99Ms),
				Details: fmt.Sprintf("schedule-burst overall (n=%d)", d.Count),
			})
		}
	}

	if hostMem != nil && hostMem.PeakSnapshot != nil {
		peak := hostMem.PeakSnapshot.densityStep()
		rows = append(rows, summaryRow{
			Metric:  "Per-Sandbox Memory Footprint",
			Value:   peak.hostMemoryLabel(" MiB/sbx"),
			Details: fmt.Sprintf("Firecracker PSS %.2f MiB/sbx at peak %d live VMs", peak.FCPssMiBPerSbx, peak.LiveSandboxes),
		})
	} else if dr, ok := rep.Suites["density-ramp"]; ok {
		if peak := peakDensityStep(extractDensitySteps(dr.Extra)); peak != nil {
			rows = append(rows, summaryRow{
				Metric:  "Per-Sandbox Memory Footprint",
				Value:   peak.hostMemoryLabel(" MiB/sbx"),
				Details: fmt.Sprintf("Firecracker PSS %.2f MiB/sbx at peak %d live VMs", peak.FCPssMiBPerSbx, peak.LiveSandboxes),
			})
		} else if peak, ok := dr.Extra["peak_active_sandboxes"]; ok {
			rows = append(rows, summaryRow{
				Metric:  "Peak Live Density",
				Value:   fmt.Sprintf("%v sandboxes", peak),
				Details: fmt.Sprintf("density-ramp (%s)", dr.Status),
			})
		}
	}

	if nn, ok := rep.Suites["noisy-neighbor"]; ok {
		if ratio := asFloat(nn.Extra["p99_degradation_ratio"]); ratio > 0 {
			aggCount := int(asFloat(nn.Extra["aggressor_count"]))
			rows = append(rows, summaryRow{
				Metric:  "Noisy-Neighbor P99 Degradation",
				Value:   fmt.Sprintf("%.2fx", ratio),
				Details: fmt.Sprintf("P50 %.2fx; %s", asFloat(nn.Extra["p50_degradation_ratio"]), pluralize(aggCount, "aggressor", "aggressors")),
			})
		}
	}

	if rep.LeakAudit != nil {
		st := "PASS"
		if !rep.LeakAudit.Passed {
			st = "FAIL"
		}
		rows = append(rows, summaryRow{
			Metric:  "Stability & Leak Audit Gate",
			Value:   st,
			Details: leakAuditFailureSummary(rep.LeakAudit),
		})
	}

	var tb strings.Builder
	tb.WriteString(fmt.Sprintf("<section class=\"paper-section\" id=\"section-summary\">\n<h2>%d. Summary</h2>\n", secNum))
	tb.WriteString("<p class=\"section-intro\">Key control-plane, density, isolation, and stability indicators aggregated from <code>report.json</code> (schema v" + fmt.Sprintf("%d", rep.SchemaVersion) + ").</p>\n")
	tb.WriteString("<table class=\"booktabs\">\n<thead><tr><th>Indicator</th><th class=\"num\">Measured Value</th><th>Context</th></tr></thead>\n<tbody>\n")
	for _, r := range rows {
		tb.WriteString(fmt.Sprintf("<tr><td>%s</td><td class=\"num\"><strong>%s</strong></td><td>%s</td></tr>\n",
			html.EscapeString(r.Metric), html.EscapeString(r.Value), html.EscapeString(r.Details)))
	}
	tb.WriteString("</tbody>\n</table>\n</section>\n")
	return tb.String()
}

func renderEnvironmentSpecsCard(rep *report.Report) string {
	return renderEnvironmentSpecsSection(0, rep)
}

func renderEnvironmentSpecsSection(secNum int, rep *report.Report) string {
	if rep == nil {
		return ""
	}
	env := rep.Environment
	prov := rep.Provenance

	type kv struct{ k, v string }
	var hostRows []kv
	if len(env.Nodes) > 0 {
		n0 := env.Nodes[0]
		nodeSummary := fmt.Sprintf("%d node(s)", len(env.Nodes))
		if n0.CPUCapacity != "" || n0.MemoryCapacity != "" {
			specParts := make([]string, 0, 2)
			if n0.CPUCapacity != "" {
				specParts = append(specParts, n0.CPUCapacity+" vCPU")
			}
			if n0.MemoryCapacity != "" {
				specParts = append(specParts, formatMemoryCapacity(n0.MemoryCapacity))
			}
			nodeSummary += " (" + strings.Join(specParts, " / ") + " each)"
		}
		hostRows = append(hostRows, kv{"Nodes", nodeSummary})
		if n0.OSImage != "" {
			hostRows = append(hostRows, kv{"Operating System", n0.OSImage})
		}
		if n0.KernelVersion != "" {
			hostRows = append(hostRows, kv{"Kernel", n0.KernelVersion})
		}
		if n0.ContainerRuntime != "" {
			hostRows = append(hostRows, kv{"Container Runtime", n0.ContainerRuntime})
		}
	}
	if env.KubernetesVersion != "" {
		k8s := env.KubernetesVersion
		if env.ClusterArch != "" {
			k8s += " (" + env.ClusterArch + ")"
		}
		hostRows = append(hostRows, kv{"Kubernetes", k8s})
	}

	var compRows []kv
	if prov.Runtime != "" {
		rt := prov.Runtime
		if env.PoolMode != "" {
			rt += " · " + env.PoolMode
		}
		compRows = append(compRows, kv{"Runtime & Pool", rt})
	}
	if prov.OpenSandboxTag != "" || prov.OpenSandboxCommit != "" {
		osb := strings.TrimSpace(prov.OpenSandboxTag)
		if sha := shortSHA(prov.OpenSandboxCommit); sha != "n/a" {
			if osb != "" {
				osb += " (" + sha + ")"
			} else {
				osb = sha
			}
		}
		compRows = append(compRows, kv{"OpenSandbox", osb})
	}
	if prov.FastSandboxTag != "" || prov.FastSandboxCommit != "" {
		fsb := strings.TrimSpace(prov.FastSandboxTag)
		if sha := shortSHA(prov.FastSandboxCommit); sha != "n/a" {
			if fsb != "" {
				fsb += " (" + sha + ")"
			} else {
				fsb = sha
			}
		}
		compRows = append(compRows, kv{"fast-sandbox", fsb})
	}
	if len(env.OverlayBD) > 0 {
		keys := make([]string, 0, len(env.OverlayBD))
		for k := range env.OverlayBD {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%v", k, env.OverlayBD[k]))
		}
		compRows = append(compRows, kv{"OverlayBD", strings.Join(parts, ", ")})
	}
	if len(env.ImageDigests) > 0 {
		keys := make([]string, 0, len(env.ImageDigests))
		for k := range env.ImageDigests {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			val := env.ImageDigests[k]
			if len(val) > 48 {
				val = val[:45] + "..."
			}
			parts = append(parts, fmt.Sprintf("%s: %s", k, val))
		}
		compRows = append(compRows, kv{"Components", strings.Join(parts, " · ")})
	}

	if len(hostRows) == 0 && len(compRows) == 0 {
		return ""
	}

	var b strings.Builder
	heading := "Experimental Setup"
	if secNum > 0 {
		heading = fmt.Sprintf("%d. Experimental Setup", secNum)
	}
	b.WriteString(fmt.Sprintf("<section class=\"paper-section\" id=\"section-env-specs\">\n<h2>%s</h2>\n", heading))
	b.WriteString("<div class=\"two-col\">\n")
	if len(hostRows) > 0 {
		b.WriteString("<div><h3>Host &amp; Cluster</h3><table class=\"booktabs compact\"><thead><tr><th>Parameter</th><th>Specification</th></tr></thead><tbody>\n")
		for _, r := range hostRows {
			b.WriteString(fmt.Sprintf("<tr><td>%s</td><td class=\"mono-cell\">%s</td></tr>\n", html.EscapeString(r.k), html.EscapeString(r.v)))
		}
		b.WriteString("</tbody></table></div>\n")
	}
	if len(compRows) > 0 {
		b.WriteString("<div><h3>Control Plane &amp; Runtime</h3><table class=\"booktabs compact\"><thead><tr><th>Parameter</th><th>Specification</th></tr></thead><tbody>\n")
		for _, r := range compRows {
			b.WriteString(fmt.Sprintf("<tr><td>%s</td><td class=\"mono-cell\">%s</td></tr>\n", html.EscapeString(r.k), html.EscapeString(r.v)))
		}
		b.WriteString("</tbody></table></div>\n")
	}
	b.WriteString("</div>\n</section>\n")
	return b.String()
}

func mapLog2X(c int, minLog, maxLog, leftX, rightX float64) float64 {
	if maxLog <= minLog {
		return (leftX + rightX) / 2.0
	}
	v := math.Log2(float64(maxInt(1, c)))
	return leftX + ((v-minLog)/(maxLog-minLog))*(rightX-leftX)
}

func renderLifecycleSection(secNum int, nextFig func() int, levels []burstLevelData, cdfSuiteName string, allAck, allPing *report.LatencyDist, hasCDF bool) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("<section class=\"paper-section\" id=\"section-lifecycle\">\n<h2>%d. Lifecycle Performance</h2>\n", secNum))
	subIdx := 0
	if len(levels) > 0 {
		subIdx++
		b.WriteString(renderConcurrencyKneeSubsection(secNum, subIdx, nextFig(), levels))
	}
	if hasCDF {
		subIdx++
		b.WriteString(renderLatencyQuantileSubsection(secNum, subIdx, nextFig(), cdfSuiteName, allAck, allPing, levels))
	}
	b.WriteString("</section>\n")
	return b.String()
}

func renderConcurrencyKneeSubsection(secNum, subNum, figNum int, levels []burstLevelData) string {
	const (
		w      = 450.0
		h      = 286.0
		padL   = 54.0
		padR   = 16.0
		padT   = 36.0
		padB   = 42.0
		plotW  = w - padL - padR
		plotH  = h - padT - padB
		innerL = padL + 26.0
		innerR = w - padR - 24.0
	)

	maxRPS := 1.0
	maxP99 := 1.0
	minLog := math.Log2(float64(maxInt(1, levels[0].Concurrency)))
	maxLog := minLog
	for _, lvl := range levels {
		if lvl.RPS > maxRPS {
			maxRPS = lvl.RPS
		}
		if p := lvl.ackP99Ms(); p > maxP99 {
			maxP99 = p
		}
		lg := math.Log2(float64(maxInt(1, lvl.Concurrency)))
		if lg < minLog {
			minLog = lg
		}
		if lg > maxLog {
			maxLog = lg
		}
	}
	maxRPS = niceCeiling(maxRPS * 1.16)
	maxP99 = niceCeiling(maxP99 * 1.16)
	kneeIdx := FindZeroErrorKnee(levels)

	minGap := innerR - innerL
	for i := 1; i < len(levels); i++ {
		x0 := mapLog2X(levels[i-1].Concurrency, minLog, maxLog, innerL, innerR)
		x1 := mapLog2X(levels[i].Concurrency, minLog, maxLog, innerL, innerR)
		if g := x1 - x0; g > 0 && g < minGap {
			minGap = g
		}
	}
	barW := math.Min(28.0, math.Max(12.0, minGap*0.56))

	// Panel (a): Throughput (RPS) + Zero-Error Knee
	var leftSVG strings.Builder
	leftSVG.WriteString(fmt.Sprintf(`<svg viewBox="0 0 %.0f %.0f" class="chart-svg" role="img" aria-label="Throughput by Concurrency (Log2 Scale)">`, w, h))
	leftSVG.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="0" fill="#ffffff"/>`, padL, padT, plotW, plotH))
	renderMATLABYGridAndTicks(&leftSVG, padL, padT, plotW, plotH, 4, maxRPS, func(v float64) string {
		return fmt.Sprintf("%.1f", v)
	})
	if kneeIdx >= 0 {
		kx := mapLog2X(levels[kneeIdx].Concurrency, minLog, maxLog, innerL, innerR)
		leftSVG.WriteString(fmt.Sprintf(`<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1.5" stroke-dasharray="8,3,2,3"/>`, kx, padT, kx, padT+plotH, matlabGreen))
	}
	for _, lvl := range levels {
		cx := mapLog2X(lvl.Concurrency, minLog, maxLog, innerL, innerR)
		barH := (lvl.RPS / maxRPS) * plotH
		by := padT + plotH - barH
		fill := matlabBlue
		if lvl.Failed > 0 {
			fill = matlabGray
		}
		tip := fmt.Sprintf("c=%d | Throughput: %.2f RPS | Success: %.1f%% (%d/%d)",
			lvl.Concurrency, lvl.RPS, lvl.successPct(), lvl.Succeeded, lvl.Attempts)
		leftSVG.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="0" fill="%s" stroke="#111111" stroke-width="0.8" class="hoverable" tabindex="0" data-tip="%s"/>`,
			cx-barW/2, by, barW, math.Max(1.5, barH), fill, html.EscapeString(tip)))
		succColor := "#111111"
		if lvl.Failed > 0 {
			succColor = matlabRed
		}
		leftSVG.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="middle" class="data-label" fill="%s">%.0f%%</text>`,
			cx, math.Max(padT+10, by-4), succColor, lvl.successPct()))
		renderMATLABXTick(&leftSVG, cx, padT, plotH, fmt.Sprintf("c=%d", lvl.Concurrency))
	}
	renderMATLABBox(&leftSVG, padL, padT, plotW, plotH)
	leftSVG.WriteString(renderMATLABLegendBox(w-padR, 7, []legendItem{
		{Kind: "bar", Label: "0% err", Color: matlabBlue},
		{Kind: "bar", Label: "With err", Color: matlabGray},
		{Kind: "line", Label: "Knee", Color: matlabGreen, DashArray: "8,3,2,3"},
	}))
	leftSVG.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="middle" class="axis-title">Concurrency (log2 scale)</text>`, padL+plotW/2, h-7))
	leftSVG.WriteString(fmt.Sprintf(`<text x="14" y="%.1f" text-anchor="middle" transform="rotate(-90 14 %.1f)" class="axis-title">Throughput (RPS)</text>`, padT+plotH/2, padT+plotH/2))
	leftSVG.WriteString(`</svg>`)

	// Panel (b): t_api_ack P99 Latency (ms)
	var rightSVG strings.Builder
	rightSVG.WriteString(fmt.Sprintf(`<svg viewBox="0 0 %.0f %.0f" class="chart-svg" role="img" aria-label="t_api_ack P99 by Concurrency (Log2 Scale)">`, w, h))
	rightSVG.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="0" fill="#ffffff"/>`, padL, padT, plotW, plotH))
	renderMATLABYGridAndTicks(&rightSVG, padL, padT, plotW, plotH, 4, maxP99, func(v float64) string {
		return fmt.Sprintf("%.0f", v)
	})
	if kneeIdx >= 0 {
		kx := mapLog2X(levels[kneeIdx].Concurrency, minLog, maxLog, innerL, innerR)
		rightSVG.WriteString(fmt.Sprintf(`<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" stroke="%s" stroke-width="1.5" stroke-dasharray="8,3,2,3"/>`, kx, padT, kx, padT+plotH, matlabGreen))
	}
	var p99Pts []string
	for _, lvl := range levels {
		cx := mapLog2X(lvl.Concurrency, minLog, maxLog, innerL, innerR)
		p99Y := padT + plotH*(1-(lvl.ackP99Ms()/maxP99))
		p99Pts = append(p99Pts, fmt.Sprintf("%.1f,%.1f", cx, p99Y))
		renderMATLABXTick(&rightSVG, cx, padT, plotH, fmt.Sprintf("c=%d", lvl.Concurrency))
	}
	if len(p99Pts) > 0 {
		rightSVG.WriteString(fmt.Sprintf(`<polyline points="%s" fill="none" stroke="%s" stroke-width="1.8"/>`, strings.Join(p99Pts, " "), matlabOrange))
		for _, lvl := range levels {
			cx := mapLog2X(lvl.Concurrency, minLog, maxLog, innerL, innerR)
			p99Y := padT + plotH*(1-(lvl.ackP99Ms()/maxP99))
			tip := fmt.Sprintf("c=%d | t_api_ack P99: %.1f ms | Success: %.1f%% (%d/%d)", lvl.Concurrency, lvl.ackP99Ms(), lvl.successPct(), lvl.Succeeded, lvl.Attempts)
			if lvl.Failed > 0 {
				rightSVG.WriteString(renderSVGMarker("diamond", cx, p99Y, 4.0, matlabRed, "#ffffff", 1.8, tip))
				lblY := math.Max(padT+11, p99Y-8)
				rightSVG.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="middle" class="data-label" fill="%s">%.0f%% err</text>`, cx, lblY, matlabRed, lvl.failurePct()))
			} else {
				rightSVG.WriteString(renderSVGMarker("square", cx, p99Y, 3.6, matlabOrange, matlabOrange, 1.2, tip))
			}
		}
	}
	renderMATLABBox(&rightSVG, padL, padT, plotW, plotH)
	rightSVG.WriteString(renderMATLABLegendBox(w-padR, 7, []legendItem{
		{Kind: "line", Label: "P99 (0% err)", Color: matlabOrange, Marker: "square"},
		{Kind: "line", Label: "With err", Color: matlabRed, Marker: "diamond", Hollow: true},
		{Kind: "line", Label: "Knee", Color: matlabGreen, DashArray: "8,3,2,3"},
	}))
	rightSVG.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="middle" class="axis-title">Concurrency (log2 scale)</text>`, padL+plotW/2, h-7))
	rightSVG.WriteString(fmt.Sprintf(`<text x="14" y="%.1f" text-anchor="middle" transform="rotate(-90 14 %.1f)" class="axis-title">t_api_ack P99 (ms)</text>`, padT+plotH/2, padT+plotH/2))
	rightSVG.WriteString(`</svg>`)

	kneeNote := "No contiguous zero-error prefix detected."
	if kneeIdx >= 0 {
		k := levels[kneeIdx]
		kneeNote = fmt.Sprintf("Contiguous zero-error knee at c=%d (%.1f RPS, t_api_ack P99 %.1f ms).", k.Concurrency, k.RPS, k.ackP99Ms())
	}

	return fmt.Sprintf(`
<div class="subsection" id="section-concurrency-knee">
  <h3>%d.%d Concurrency Sweep &amp; Zero-Error Knee (<code>schedule-burst</code>)</h3>
  <figure class="figure">
    <div class="two-col">
      <div class="panel"><div class="panel-title">(a) Scheduling Throughput &amp; Success Rate</div>%s</div>
      <div class="panel"><div class="panel-title">(b) Control-Plane ACK P99 Latency</div>%s</div>
    </div>
    <figcaption><strong>Fig. %d.</strong> Scheduling throughput (a) and <code>t_api_ack</code> P99 latency (b) across concurrency levels on a log<sub>2</sub> scale. %s</figcaption>
  </figure>
</div>
`, secNum, subNum, leftSVG.String(), rightSVG.String(), figNum, html.EscapeString(kneeNote))
}

type quantileView struct {
	Key        string
	Label      string
	Subtitle   string
	Ack        *report.LatencyDist
	Ping       *report.LatencyDist
	SampleSize int
}

func renderLatencyQuantileSubsection(secNum, subNum, figNum int, suiteName string, allAck, allPing *report.LatencyDist, burstLevels []burstLevelData) string {
	var views []quantileView
	defaultKey := "all"

	if suiteName == "schedule-burst" && len(burstLevels) > 0 {
		kneeIdx := FindZeroErrorKnee(burstLevels)
		hasC1 := false
		for _, lvl := range burstLevels {
			var aPtr, pPtr *report.LatencyDist
			if d, ok := lvl.Latencies["t_api_ack"]; ok && d.Count > 0 {
				cp := d
				aPtr = &cp
			}
			if d, ok := lvl.Latencies["t_first_ping"]; ok && d.Count > 0 {
				cp := d
				pPtr = &cp
			}
			if aPtr == nil && pPtr == nil {
				continue
			}
			n := 0
			if aPtr != nil {
				n = aPtr.Count
			} else if pPtr != nil {
				n = pPtr.Count
			}
			key := fmt.Sprintf("c%d", lvl.Concurrency)
			if lvl.Concurrency == 1 {
				hasC1 = true
				defaultKey = key
			}
			views = append(views, quantileView{
				Key:        key,
				Label:      fmt.Sprintf("c=%d", lvl.Concurrency),
				Subtitle:   fmt.Sprintf("schedule-burst · concurrency c=%d (N=%d)", lvl.Concurrency, n),
				Ack:        aPtr,
				Ping:       pPtr,
				SampleSize: n,
			})
		}
		if !hasC1 && kneeIdx >= 0 && kneeIdx < len(burstLevels) {
			defaultKey = fmt.Sprintf("c%d", burstLevels[kneeIdx].Concurrency)
		}
		allN := 0
		if allAck != nil {
			allN = allAck.Count
		} else if allPing != nil {
			allN = allPing.Count
		}
		views = append(views, quantileView{
			Key:        "all",
			Label:      "All",
			Subtitle:   fmt.Sprintf("schedule-burst · all concurrency levels combined (N=%d)", allN),
			Ack:        allAck,
			Ping:       allPing,
			SampleSize: allN,
		})
	} else {
		n := 0
		if allAck != nil {
			n = allAck.Count
		} else if allPing != nil {
			n = allPing.Count
		}
		views = append(views, quantileView{
			Key:        "all",
			Label:      "All",
			Subtitle:   fmt.Sprintf("%s (N=%d)", suiteName, n),
			Ack:        allAck,
			Ping:       allPing,
			SampleSize: n,
		})
	}

	var switcher strings.Builder
	if len(views) > 1 {
		switcher.WriteString(`<div class="switcher" role="tablist" aria-label="Concurrency level selector">`)
		for _, v := range views {
			activeCls := ""
			ariaSel := "false"
			if v.Key == defaultKey {
				activeCls = " active"
				ariaSel = "true"
			}
			switcher.WriteString(fmt.Sprintf(`<button type="button" class="switch-btn%s" role="tab" aria-selected="%s" data-lat-target="%s">%s</button>`,
				activeCls, ariaSel, html.EscapeString(v.Key), html.EscapeString(v.Label)))
		}
		switcher.WriteString(`</div>`)
	}

	var viewBlocks strings.Builder
	for _, v := range views {
		style := ` style="display:none"`
		if v.Key == defaultKey {
			style = ""
		}
		viewBlocks.WriteString(fmt.Sprintf(`<div class="lat-view" data-lat-view="%s"%s>`, html.EscapeString(v.Key), style))
		viewBlocks.WriteString(fmt.Sprintf(`<p class="view-caption">%s</p>`, html.EscapeString(v.Subtitle)))
		viewBlocks.WriteString(`<figure class="figure"><div class="two-col">`)
		if v.Ack != nil {
			viewBlocks.WriteString(renderQuantileBarPanel("(a) t_api_ack", "t_api_ack", v.Ack, matlabBlue))
		}
		if delta := computeReadinessDelta(v.Ack, v.Ping); delta != nil {
			viewBlocks.WriteString(renderQuantileBarPanel("(b) readiness_delta (t_first_ping − t_api_ack)", "readiness_delta", delta, matlabGreen))
		} else if v.Ping != nil {
			viewBlocks.WriteString(renderQuantileBarPanel("(b) t_first_ping", "t_first_ping", v.Ping, matlabGreen))
		}
		viewBlocks.WriteString(`</div>`)
		viewBlocks.WriteString(fmt.Sprintf(`<figcaption><strong>Fig. %d.</strong> Stored latency quantiles (Min, P50, P90, P95, P99, Max) for control-plane acknowledgement (<code>t_api_ack</code>) and guest readiness delta (<code>t_first_ping − t_api_ack</code>), %s.</figcaption></figure>`, figNum, html.EscapeString(v.Subtitle)))
		viewBlocks.WriteString(renderQuantileTable(v.Ack, v.Ping))
		viewBlocks.WriteString(`</div>`)
	}

	return fmt.Sprintf(`
<div class="subsection" id="section-latency-cdf">
  <div class="subsection-head">
    <h3>%d.%d Latency Quantile Distribution</h3>
    %s
  </div>
  %s
</div>
`, secNum, subNum, switcher.String(), viewBlocks.String())
}

func computeReadinessDelta(ack, ping *report.LatencyDist) *report.LatencyDist {
	if ack == nil || ping == nil || ack.Count == 0 || ping.Count == 0 {
		return nil
	}
	nonNeg := func(v float64) float64 {
		if v < 0 {
			return 0
		}
		return v
	}
	return &report.LatencyDist{
		Count: ping.Count,
		MinMs: nonNeg(ping.MinMs - ack.MinMs),
		P50Ms: nonNeg(ping.P50Ms - ack.P50Ms),
		P90Ms: nonNeg(ping.P90Ms - ack.P90Ms),
		P95Ms: nonNeg(ping.P95Ms - ack.P95Ms),
		P99Ms: nonNeg(ping.P99Ms - ack.P99Ms),
		MaxMs: nonNeg(ping.MaxMs - ack.MaxMs),
	}
}

func renderQuantileBarPanel(panelTitle, metricLabel string, d *report.LatencyDist, color string) string {
	const (
		w     = 450.0
		h     = 264.0
		padL  = 54.0
		padR  = 16.0
		padT  = 16.0
		padB  = 42.0
		plotW = w - padL - padR
		plotH = h - padT - padB
	)
	type qpt struct {
		tag string
		ms  float64
	}
	pts := []qpt{
		{"Min", d.MinMs},
		{"P50", d.P50Ms},
		{"P90", d.P90Ms},
		{"P95", d.P95Ms},
		{"P99", d.P99Ms},
		{"Max", d.MaxMs},
	}
	maxVal := 1.0
	for _, p := range pts {
		if p.ms > maxVal {
			maxVal = p.ms
		}
	}
	maxMs := niceCeiling(maxVal * 1.15)
	stepW := plotW / float64(len(pts))
	barW := math.Min(32.0, stepW*0.54)

	var svg strings.Builder
	svg.WriteString(fmt.Sprintf(`<svg viewBox="0 0 %.0f %.0f" class="chart-svg" role="img" aria-label="%s Quantile Bar Chart">`, w, h, html.EscapeString(metricLabel)))
	svg.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="0" fill="#ffffff"/>`, padL, padT, plotW, plotH))
	renderMATLABYGridAndTicks(&svg, padL, padT, plotW, plotH, 4, maxMs, func(v float64) string {
		if maxMs < 20 {
			return fmt.Sprintf("%.1f", v)
		}
		return fmt.Sprintf("%.0f", v)
	})
	for i, p := range pts {
		cx := padL + stepW*(float64(i)+0.5)
		bh := (p.ms / maxMs) * plotH
		by := padT + plotH - bh
		tip := fmt.Sprintf("%s %s: %.2f ms (n=%d)", metricLabel, p.tag, p.ms, d.Count)
		svg.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="0" fill="%s" stroke="#111111" stroke-width="0.8" class="hoverable" tabindex="0" data-tip="%s"/>`,
			cx-barW/2, by, barW, math.Max(1.5, bh), color, html.EscapeString(tip)))
		valLbl := fmt.Sprintf("%.0f", p.ms)
		if p.ms < 100 {
			valLbl = fmt.Sprintf("%.1f", p.ms)
		}
		svg.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="middle" class="data-label" fill="#111111">%s</text>`, cx, math.Max(padT+11, by-4), valLbl))
		renderMATLABXTick(&svg, cx, padT, plotH, p.tag)
	}
	renderMATLABBox(&svg, padL, padT, plotW, plotH)
	svg.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="middle" class="axis-title">Stored Quantile</text>`, padL+plotW/2, h-7))
	svg.WriteString(fmt.Sprintf(`<text x="14" y="%.1f" text-anchor="middle" transform="rotate(-90 14 %.1f)" class="axis-title">Latency (ms)</text>`, padT+plotH/2, padT+plotH/2))
	svg.WriteString(`</svg>`)
	return fmt.Sprintf(`<div class="panel"><div class="panel-title">%s (ms, n=%d)</div>%s</div>`, html.EscapeString(panelTitle), d.Count, svg.String())
}

func renderQuantileTable(ack, ping *report.LatencyDist) string {
	var tbl strings.Builder
	tbl.WriteString(`<table class="booktabs"><thead><tr><th>Metric</th><th class="num">N</th><th class="num">Min (ms)</th><th class="num">P50 (ms)</th><th class="num">P90 (ms)</th><th class="num">P95 (ms)</th><th class="num">P99 (ms)</th><th class="num">Max (ms)</th></tr></thead><tbody>`)
	appendRow := func(label string, d *report.LatencyDist) {
		if d == nil || d.Count == 0 {
			return
		}
		tbl.WriteString(fmt.Sprintf(`<tr><td><code>%s</code></td><td class="num">%d</td><td class="num">%.1f</td><td class="num"><strong>%.1f</strong></td><td class="num">%.1f</td><td class="num">%.1f</td><td class="num"><strong>%.1f</strong></td><td class="num">%.1f</td></tr>`,
			html.EscapeString(label), d.Count, d.MinMs, d.P50Ms, d.P90Ms, d.P95Ms, d.P99Ms, d.MaxMs))
	}
	appendRow("t_api_ack", ack)
	appendRow("t_first_ping", ping)
	if delta := computeReadinessDelta(ack, ping); delta != nil {
		appendRow("readiness_delta", delta)
	}
	tbl.WriteString(`</tbody></table>`)
	return tbl.String()
}

func renderDensityMemorySection(secNum, figNum int, steps []densityStepData, hostMem *HostMemoryProfile) string {
	const (
		w      = 450.0
		h      = 286.0
		padL   = 54.0
		padR   = 16.0
		padT   = 36.0
		padB   = 42.0
		plotW  = w - padL - padR
		plotH  = h - padT - padB
		innerL = padL + 22.0
		innerR = w - padR - 20.0
	)

	pts := append([]densityStepData(nil), densityMemorySteps(steps, hostMem)...)
	sort.SliceStable(pts, func(i, j int) bool { return pts[i].LiveSandboxes < pts[j].LiveSandboxes })

	minX, maxX := pts[0].LiveSandboxes, pts[len(pts)-1].LiveSandboxes
	mapX := func(v int) float64 {
		if maxX <= minX {
			return (innerL + innerR) / 2.0
		}
		return innerL + (float64(v-minX)/float64(maxX-minX))*(innerR-innerL)
	}

	maxPing := 1.0
	maxMem := 1.0
	hasAnyPing := false
	hasAnyMem := false
	var missingStages []string
	for _, p := range pts {
		if p.PingP99Ms > 0 {
			hasAnyPing = true
			maxPing = math.Max(maxPing, p.PingP99Ms)
		}
		if p.DeltaMemAvailableMiBPerSbx != nil {
			hasAnyMem = true
			maxMem = math.Max(maxMem, *p.DeltaMemAvailableMiBPerSbx)
		} else {
			stage := fmt.Sprintf("target %d", p.TargetCount)
			if len(steps) == 0 {
				stage = fmt.Sprintf("%d live VMs", p.LiveSandboxes)
			}
			missingStages = append(missingStages, fmt.Sprintf("%s, %s", stage, p.hostMemoryLabel("")))
		}
		if p.FCPssMiBPerSbx > 0 {
			hasAnyMem = true
			maxMem = math.Max(maxMem, p.FCPssMiBPerSbx)
		}
	}
	maxPing = niceCeiling(maxPing * 1.15)
	maxMem = niceCeiling(maxMem * 1.15)

	// Decide which X-axis labels to show without overlap (>= 38px apart).
	labelAllowed := make([]bool, len(pts))
	lastLabelX := -1e9
	for i, p := range pts {
		cx := mapX(p.LiveSandboxes)
		if i == 0 || i == len(pts)-1 || cx-lastLabelX >= 38 {
			if i == len(pts)-1 && cx-lastLabelX < 38 && i > 0 {
				for j := i - 1; j >= 0; j-- {
					if labelAllowed[j] {
						labelAllowed[j] = false
						break
					}
				}
			}
			labelAllowed[i] = true
			lastLabelX = cx
		}
	}

	var panels strings.Builder
	panels.WriteString(`<div class="two-col">`)

	if hasAnyPing {
		minGap := innerR - innerL
		for i := 1; i < len(pts); i++ {
			if g := mapX(pts[i].LiveSandboxes) - mapX(pts[i-1].LiveSandboxes); g > 0 && g < minGap {
				minGap = g
			}
		}
		barW := math.Min(26.0, math.Max(10.0, minGap*0.56))

		var leftSVG strings.Builder
		leftSVG.WriteString(fmt.Sprintf(`<svg viewBox="0 0 %.0f %.0f" class="chart-svg" role="img" aria-label="Guest Ping P99 vs Live Sandboxes">`, w, h))
		leftSVG.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="0" fill="#ffffff"/>`, padL, padT, plotW, plotH))
		renderMATLABYGridAndTicks(&leftSVG, padL, padT, plotW, plotH, 4, maxPing, func(v float64) string {
			return fmt.Sprintf("%.1f", v)
		})
		for i, p := range pts {
			cx := mapX(p.LiveSandboxes)
			if p.PingP99Ms > 0 {
				bh := (p.PingP99Ms / maxPing) * plotH
				by := padT + plotH - bh
				tip := fmt.Sprintf("%d live sandboxes | /ping P99: %.2f ms", p.LiveSandboxes, p.PingP99Ms)
				leftSVG.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="0" fill="%s" stroke="#111111" stroke-width="0.8" class="hoverable" tabindex="0" data-tip="%s"/>`,
					cx-barW/2, by, barW, math.Max(1.5, bh), matlabBlue, html.EscapeString(tip)))
			}
			lbl := ""
			if labelAllowed[i] {
				lbl = fmt.Sprintf("%d", p.LiveSandboxes)
			}
			renderMATLABXTick(&leftSVG, cx, padT, plotH, lbl)
		}
		renderMATLABBox(&leftSVG, padL, padT, plotW, plotH)
		leftSVG.WriteString(renderMATLABLegendBox(w-padR, 7, []legendItem{
			{Kind: "bar", Label: "/ping P99 (ms)", Color: matlabBlue},
		}))
		leftSVG.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="middle" class="axis-title">Live Sandboxes (proportional)</text>`, padL+plotW/2, h-7))
		leftSVG.WriteString(fmt.Sprintf(`<text x="14" y="%.1f" text-anchor="middle" transform="rotate(-90 14 %.1f)" class="axis-title">/ping P99 (ms)</text>`, padT+plotH/2, padT+plotH/2))
		leftSVG.WriteString(`</svg>`)
		panels.WriteString(`<div class="panel"><div class="panel-title">(a) Guest <code>/ping</code> P99 Latency</div>` + leftSVG.String() + `</div>`)
	}

	if hasAnyMem {
		var rightSVG strings.Builder
		rightSVG.WriteString(fmt.Sprintf(`<svg viewBox="0 0 %.0f %.0f" class="chart-svg" role="img" aria-label="Per-Sandbox Memory vs Live Sandboxes">`, w, h))
		rightSVG.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="0" fill="#ffffff"/>`, padL, padT, plotW, plotH))
		renderMATLABYGridAndTicks(&rightSVG, padL, padT, plotW, plotH, 4, maxMem, func(v float64) string {
			return fmt.Sprintf("%.1f", v)
		})
		var hostMemPath strings.Builder
		var pssPts []string
		hostMemCommand := "M"
		for i, p := range pts {
			cx := mapX(p.LiveSandboxes)
			if mem := p.DeltaMemAvailableMiBPerSbx; mem != nil {
				fmt.Fprintf(&hostMemPath, "%s%.1f,%.1f ", hostMemCommand, cx, padT+plotH*(1-*mem/maxMem))
				hostMemCommand = "L"
			} else {
				hostMemCommand = "M"
			}
			if p.FCPssMiBPerSbx > 0 {
				pssPts = append(pssPts, fmt.Sprintf("%.1f,%.1f", cx, padT+plotH*(1-p.FCPssMiBPerSbx/maxMem)))
			}
			lbl := ""
			if labelAllowed[i] {
				lbl = fmt.Sprintf("%d", p.LiveSandboxes)
			}
			renderMATLABXTick(&rightSVG, cx, padT, plotH, lbl)
		}
		if hostMemPath.Len() > 0 {
			fmt.Fprintf(&rightSVG, `<path d="%s" fill="none" stroke="%s" stroke-width="1.8"/>`, hostMemPath.String(), matlabBlue)
		}
		if len(pssPts) > 0 {
			rightSVG.WriteString(fmt.Sprintf(`<polyline points="%s" fill="none" stroke="%s" stroke-width="1.8" stroke-dasharray="6,3"/>`, strings.Join(pssPts, " "), matlabOrange))
		}
		for _, p := range pts {
			cx := mapX(p.LiveSandboxes)
			if mem := p.DeltaMemAvailableMiBPerSbx; mem != nil {
				hy := padT + plotH*(1-*mem/maxMem)
				tip := fmt.Sprintf("%d VMs | Host ΔMemAvailable: %.2f MiB/sbx", p.LiveSandboxes, *mem)
				rightSVG.WriteString(renderSVGMarker("circle", cx, hy, 3.6, matlabBlue, "#ffffff", 1.6, tip))
			}
			if p.FCPssMiBPerSbx > 0 {
				py := padT + plotH*(1-p.FCPssMiBPerSbx/maxMem)
				tip := fmt.Sprintf("%d VMs | Firecracker PSS: %.2f MiB/sbx", p.LiveSandboxes, p.FCPssMiBPerSbx)
				rightSVG.WriteString(renderSVGMarker("square", cx, py, 3.5, matlabOrange, "#ffffff", 1.6, tip))
			}
		}
		renderMATLABBox(&rightSVG, padL, padT, plotW, plotH)
		rightSVG.WriteString(renderMATLABLegendBox(w-padR, 7, []legendItem{
			{Kind: "line", Label: "Host ΔMemAvail", Color: matlabBlue, Marker: "circle", Hollow: true},
			{Kind: "line", Label: "Firecracker PSS", Color: matlabOrange, DashArray: "6,3", Marker: "square", Hollow: true},
		}))
		rightSVG.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="middle" class="axis-title">Live Sandboxes (proportional)</text>`, padL+plotW/2, h-7))
		rightSVG.WriteString(fmt.Sprintf(`<text x="14" y="%.1f" text-anchor="middle" transform="rotate(-90 14 %.1f)" class="axis-title">Memory / Sandbox (MiB)</text>`, padT+plotH/2, padT+plotH/2))
		rightSVG.WriteString(`</svg>`)
		panels.WriteString(`<div class="panel"><div class="panel-title">(b) Per-Sandbox Memory Footprint</div>` + rightSVG.String() + `</div>`)
	}
	panels.WriteString(`</div>`)

	var extraTable strings.Builder
	if len(missingStages) > 0 {
		fmt.Fprintf(&extraTable, `<p>Host ΔMemAvailable was unavailable at %s.</p>`, strings.Join(missingStages, " · "))
	}
	if hostMem != nil && hostMem.PeakSnapshot != nil {
		pk := hostMem.PeakSnapshot
		peak := pk.densityStep()
		extraTable.WriteString("<table class=\"booktabs\"><thead><tr><th>Target Node</th><th class=\"num\">Peak VMs</th><th class=\"num\">Host ΔMemAvail (MiB/sbx)</th><th class=\"num\">Firecracker PSS (MiB/sbx)</th><th class=\"num\">Firecracker RSS (MiB/sbx)</th></tr></thead><tbody>")
		extraTable.WriteString(fmt.Sprintf("<tr><td class=\"mono-cell\">%s</td><td class=\"num\">%d</td><td class=\"num\">%s</td><td class=\"num\">%.2f</td><td class=\"num\">%.2f</td></tr>",
			html.EscapeString(hostMem.TargetNode), peak.LiveSandboxes, peak.hostMemoryLabel(""), peak.FCPssMiBPerSbx, pk.FirecrackerRSSMiBPerSandbox))
		extraTable.WriteString("</tbody></table>")
	}

	return fmt.Sprintf(`
<section class="paper-section" id="section-density-memory">
  <h2>%d. High-Density &amp; Memory Scaling</h2>
  <figure class="figure">
    %s
    <figcaption><strong>Fig. %d.</strong> Guest <code>/ping</code> P99 latency (a) and per-sandbox host memory vs Firecracker PSS (b) across live sandbox counts.</figcaption>
  </figure>
  %s
</section>
`, secNum, panels.String(), figNum, extraTable.String())
}

func nearestMemorySnapshot(snaps []HostMemorySnapshot, count int) *HostMemorySnapshot {
	if len(snaps) == 0 {
		return nil
	}
	best := &snaps[0]
	bestDiff := absInt(snaps[0].FirecrackerCount - count)
	for i := 1; i < len(snaps); i++ {
		d := absInt(snaps[i].FirecrackerCount - count)
		if d < bestDiff {
			bestDiff = d
			best = &snaps[i]
		}
	}
	return best
}

func renderDataplaneAndIsolationSection(secNum int, nextFig func() int, mb report.SuiteResult, hasMB bool, nn report.SuiteResult, hasNN bool) string {
	var b strings.Builder
	b.WriteString(fmt.Sprintf("<section class=\"paper-section\" id=\"section-dataplane-isolation\">\n<h2>%d. Data-Plane &amp; Isolation</h2>\n", secNum))
	subIdx := 0
	if hasMB {
		subIdx++
		b.WriteString(renderDataplaneMicrobenchSubsection(secNum, subIdx, nextFig(), mb))
	}
	if hasNN {
		subIdx++
		b.WriteString(renderNoisyNeighborSubsection(secNum, subIdx, nextFig(), nn))
	}
	b.WriteString("</section>\n")
	return b.String()
}

func renderDataplaneMicrobenchSubsection(secNum, subNum, figNum int, sr report.SuiteResult) string {
	cpuMap := asMap(sr.Extra["cpu"])
	singleCPU := asMap(cpuMap["single"])
	concCPU := asMap(cpuMap["concurrent"])
	storage := asMap(sr.Extra["storage"])
	netMap := asMap(sr.Extra["network"])

	var bars []barItem
	if singleEPS := asFloat(singleCPU["events_per_sec"]); singleEPS > 0 {
		bars = append(bars, barItem{Label: "CPU Single (" + asString(singleCPU["tool"]) + ")", Value: singleEPS, Unit: "events/s", Color: matlabBlue})
	}
	if concEPS := asFloat(concCPU["mean_events_per_sec"]); concEPS > 0 {
		bars = append(bars, barItem{Label: fmt.Sprintf("CPU %dx Conc Mean", int(asFloat(concCPU["sandbox_count"]))), Value: concEPS, Unit: "events/s", Color: matlabPurple})
	}

	var storageBars []barItem
	if v := asFloat(storage["seq_read_1m_cold_mibs"]); v > 0 {
		storageBars = append(storageBars, barItem{Label: "1M Seq Read (Cold)", Value: v, Unit: "MiB/s", Color: matlabBlue})
	}
	if v := asFloat(storage["seq_read_1m_hot_mibs"]); v > 0 {
		storageBars = append(storageBars, barItem{Label: "1M Seq Read (Hot)", Value: v, Unit: "MiB/s", Color: matlabGreen})
	}
	if v := asFloat(storage["seq_write_1m_mibs"]); v > 0 {
		storageBars = append(storageBars, barItem{Label: "1M Seq Write", Value: v, Unit: "MiB/s", Color: matlabOrange})
	}

	var body strings.Builder
	if len(bars) > 0 || len(storageBars) > 0 {
		body.WriteString("<figure class=\"figure\">\n<div class=\"two-col\">\n")
		if len(bars) > 0 {
			body.WriteString("<div class=\"panel\"><div class=\"panel-title\">(a) CPU Microbench (events/s)</div>" + renderHorizontalBarSVG("CPU Microbench", "Throughput (events/s)", bars) + "</div>\n")
		}
		if len(storageBars) > 0 {
			body.WriteString(fmt.Sprintf("<div class=\"panel\"><div class=\"panel-title\">(b) Storage Throughput (%s)</div>%s</div>\n", html.EscapeString(asString(storage["tool"])), renderHorizontalBarSVG("Storage Throughput", "Throughput (MiB/s)", storageBars)))
		}
		body.WriteString("</div>\n")
		body.WriteString(fmt.Sprintf("<figcaption><strong>Fig. %d.</strong> Guest-absolute data-plane compute throughput (a) and OverlayBD upper-layer sequential I/O throughput (b) (<code>measurement_scope: guest_absolute</code>).</figcaption>\n</figure>\n", figNum))
	}

	type kv struct{ k, v string }
	var stats []kv
	if v := asFloat(concCPU["scaling_efficiency_ratio"]); v > 0 {
		stats = append(stats, kv{"CPU Scaling Efficiency", fmt.Sprintf("%.3fx", v)})
	}
	if v := asFloat(storage["rand_read_4k_iops"]); v > 0 {
		stats = append(stats, kv{"4K Random Read", fmt.Sprintf("%.0f IOPS", v)})
	}
	if v := asFloat(storage["rand_write_4k_iops"]); v > 0 {
		stats = append(stats, kv{"4K Random Write", fmt.Sprintf("%.0f IOPS", v)})
	}
	if len(netMap) > 0 {
		tool := asString(netMap["tool"])
		reqs := int(asFloat(netMap["requests"]))
		succ := int(asFloat(netMap["succeeded"]))
		fail := int(asFloat(netMap["failed"]))
		if (reqs > 0 && succ == 0) || (fail > 0 && succ == 0) {
			total := reqs
			if total == 0 {
				total = fail
			}
			stats = append(stats, kv{fmt.Sprintf("Network (%s)", tool), fmt.Sprintf("FAIL: 0 / %d OK (Blocked / Failed)", total)})
		} else if tool != "" {
			if mbps := asFloat(netMap["throughput_mbps"]); mbps > 0 {
				stats = append(stats, kv{fmt.Sprintf("Network (%s)", tool), fmt.Sprintf("%.1f Mbps", mbps)})
			}
			if p99 := asFloat(netMap["rtt_p99_ms"]); p99 > 0 {
				stats = append(stats, kv{"Network RTT (P50 / P99)", fmt.Sprintf("%.2f / %.2f ms", asFloat(netMap["rtt_p50_ms"]), p99)})
			}
		}
	}
	if len(stats) > 0 {
		body.WriteString("<table class=\"booktabs\"><thead><tr><th>Data-Plane Metric</th><th class=\"num\">Measured Value</th></tr></thead><tbody>\n")
		for _, s := range stats {
			body.WriteString(fmt.Sprintf("<tr><td>%s</td><td class=\"num\">%s</td></tr>\n", html.EscapeString(s.k), html.EscapeString(s.v)))
		}
		body.WriteString("</tbody></table>\n")
	}

	return fmt.Sprintf(`
<div class="subsection" id="section-dataplane-microbench">
  <h3>%d.%d Data-Plane Microbench — CPU, Storage (OverlayBD ublk) &amp; Network</h3>
  %s
</div>
`, secNum, subNum, body.String())
}

func renderNoisyNeighborSubsection(secNum, subNum, figNum int, sr report.SuiteResult) string {
	baseP50 := asFloat(sr.Extra["baseline_p50_ms"])
	baseP95 := asFloat(sr.Extra["baseline_p95_ms"])
	baseP99 := asFloat(sr.Extra["baseline_p99_ms"])
	noisyP50 := asFloat(sr.Extra["noisy_p50_ms"])
	noisyP95 := asFloat(sr.Extra["noisy_p95_ms"])
	noisyP99 := asFloat(sr.Extra["noisy_p99_ms"])
	if d, ok := sr.Latencies["victim_baseline_exec"]; ok && baseP99 == 0 {
		baseP50, baseP95, baseP99 = d.P50Ms, d.P95Ms, d.P99Ms
	}
	if d, ok := sr.Latencies["victim_noisy_exec"]; ok && noisyP99 == 0 {
		noisyP50, noisyP95, noisyP99 = d.P50Ms, d.P95Ms, d.P99Ms
	}

	p50Ratio := asFloat(sr.Extra["p50_degradation_ratio"])
	p99Ratio := asFloat(sr.Extra["p99_degradation_ratio"])
	failDelta := asFloat(sr.Extra["failure_rate_delta"]) * 100.0
	aggressors := int(asFloat(sr.Extra["aggressor_count"]))
	victims := int(asFloat(sr.Extra["victim_count"]))

	groups := []groupedBar{
		{Group: "P50", Baseline: baseP50, Noisy: noisyP50},
		{Group: "P95", Baseline: baseP95, Noisy: noisyP95},
		{Group: "P99", Baseline: baseP99, Noisy: noisyP99},
	}

	tbl := fmt.Sprintf(`
<table class="booktabs">
  <thead><tr><th>P99 Degradation Ratio</th><th class="num">P50 Degradation Ratio</th><th class="num">Failure Rate Delta</th><th class="num">Fleet Split</th></tr></thead>
  <tbody><tr><td class="mono-cell"><strong>%.3fx</strong></td><td class="num">%.3fx</td><td class="num">%+.2f%%</td><td class="num">%s / %s</td></tr></tbody>
</table>`, p99Ratio, p50Ratio, failDelta, pluralize(aggressors, "aggressor", "aggressors"), pluralize(victims, "victim", "victims"))

	return fmt.Sprintf(`
<div class="subsection" id="section-noisy-neighbor">
  <h3>%d.%d Noisy-Neighbor Isolation — Victim Baseline vs Under Aggressor Load</h3>
  <figure class="figure">
    %s
    <figcaption><strong>Fig. %d.</strong> Multi-tenant victim execution latency (P50, P95, P99) under idle baseline vs active co-located aggressor stress (%s / %s).</figcaption>
  </figure>
  %s
</div>
`, secNum, subNum, renderGroupedBarSVG("Noisy-Neighbor Victim Latency Comparison", groups), figNum,
		html.EscapeString(pluralize(aggressors, "aggressor", "aggressors")),
		html.EscapeString(pluralize(victims, "victim", "victims")),
		tbl)
}

type rootfsDirtyTierPlot struct {
	DirtyUpperMiB       int     `json:"dirty_upper_mib"`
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

type rootfsFanoutPlot struct {
	Concurrency  int                `json:"concurrency"`
	Succeeded    int                `json:"succeeded"`
	Total        int                `json:"total"`
	FirstPing    report.LatencyDist `json:"t_first_ping"`
	GuestBootGap report.LatencyDist `json:"guest_boot_gap"`
}

type rootfsCrossNodePlot struct {
	BeforeNode     string  `json:"before_node"`
	AfterNode      string  `json:"after_node"`
	CrossNodeOK    bool    `json:"cross_node_ok"`
	FirstPingMs    float64 `json:"first_ping_ms"`
	BootGapMs      float64 `json:"boot_gap_ms"`
	MarkerVerified bool    `json:"marker_verified"`
	Error          string  `json:"error"`
}

type rootfsOverridePlot struct {
	VCPUs             int      `json:"vcpus"`
	MemoryMiB         int      `json:"memory_mib"`
	ObservedVCPUs     int      `json:"observed_vcpus"`
	ObservedMemoryMiB float64  `json:"observed_memory_mib"`
	Entrypoint        []string `json:"entrypoint"`
	FirstPingMs       float64  `json:"first_ping_ms"`
	BootGapMs         float64  `json:"boot_gap_ms"`
	OverrideVerified  bool     `json:"override_verified"`
	OK                bool     `json:"ok"`
	Error             string   `json:"error"`
}

func decodePlotExtra[T any](extra map[string]any, key string) (T, bool) {
	var zero T
	if extra == nil {
		return zero, false
	}
	raw, ok := extra[key]
	if !ok || raw == nil {
		return zero, false
	}
	encoded, err := json.Marshal(raw)
	if err != nil {
		return zero, false
	}
	var out T
	if err := json.Unmarshal(encoded, &out); err != nil {
		return zero, false
	}
	return out, true
}

func renderRootfsOnlyRestoreSection(secNum int, nextFig func() int, sr report.SuiteResult) string {
	tiers, _ := decodePlotExtra[[]rootfsDirtyTierPlot](sr.Extra, "dirty_upper_tiers")
	fanout, _ := decodePlotExtra[[]rootfsFanoutPlot](sr.Extra, "fanout")
	crossNode, hasCross := decodePlotExtra[rootfsCrossNodePlot](sr.Extra, "cross_node")
	overrides, _ := decodePlotExtra[[]rootfsOverridePlot](sr.Extra, "resource_overrides")
	if len(tiers) == 0 && len(fanout) == 0 && !hasCross && len(overrides) == 0 {
		return ""
	}

	var snapBars []barItem
	var restoreBars []barItem
	var maxStallMs float64
	anyCold := false
	allColdEvicted := true
	for _, t := range tiers {
		if t.SourcePauseStallMs > maxStallMs {
			maxStallMs = t.SourcePauseStallMs
		}
		if t.SnapshotCreateMs > 0 {
			snapBars = append(snapBars, barItem{
				Label: fmt.Sprintf("Snap %d MiB", t.DirtyUpperMiB),
				Value: t.SnapshotCreateMs,
				Unit:  "ms",
				Color: matlabBlue,
			})
		}
		if t.WarmFirstPingMs > 0 {
			restoreBars = append(restoreBars, barItem{
				Label: fmt.Sprintf("Warm %d MiB", t.DirtyUpperMiB),
				Value: t.WarmFirstPingMs,
				Unit:  "ms",
				Color: matlabGreen,
			})
		}
		if t.ColdFirstPingMs > 0 {
			anyCold = true
			label := fmt.Sprintf("Cold %d MiB", t.DirtyUpperMiB)
			color := matlabOrange
			if t.ColdCacheEvicted == nil || !*t.ColdCacheEvicted {
				allColdEvicted = false
				label = fmt.Sprintf("No-Evict %d MiB", t.DirtyUpperMiB)
				color = matlabGray
			}
			restoreBars = append(restoreBars, barItem{
				Label: label,
				Value: t.ColdFirstPingMs,
				Unit:  "ms",
				Color: color,
			})
		}
	}

	var body strings.Builder
	if len(snapBars) > 0 || len(restoreBars) > 0 {
		figNum := nextFig()
		body.WriteString("<figure class=\"figure\">\n<div class=\"two-col\">\n")
		if len(snapBars) > 0 {
			body.WriteString("<div class=\"panel\"><div class=\"panel-title\">(a) Snapshot Create Latency by Dirty Upper</div>" + renderHorizontalBarSVG("RootfsOnly Snapshot Create Latency", "Latency (ms)", snapBars) + "</div>\n")
		}
		if len(restoreBars) > 0 {
			restoreTitle := "(b) Cold-Boot First Ping (Warm vs Cold Cache)"
			if anyCold && !allColdEvicted {
				restoreTitle = "(b) Cold-Boot First Ping (Warm vs No-Evict Restore)"
			}
			body.WriteString("<div class=\"panel\"><div class=\"panel-title\">" + restoreTitle + "</div>" + renderHorizontalBarSVG("RootfsOnly Restore First Ping Latency", "Latency (ms)", restoreBars) + "</div>\n")
		}
		body.WriteString("</div>\n")
		body.WriteString(fmt.Sprintf("<figcaption><strong>Fig. %d.</strong> RootfsOnly snapshot capture latency across dirty-upper tiers (a) and cold-boot first-ping latency comparing warm vs evicted cold cache (b).</figcaption>\n</figure>\n", figNum))
	}

	type kv struct{ k, v string }
	var summaryStats []kv
	if d, ok := sr.Latencies["snapshot_create"]; ok && d.Count > 0 {
		summaryStats = append(summaryStats, kv{"Snapshot Create P50", fmt.Sprintf("%.1f ms", d.P50Ms)})
	}
	if maxStallMs > 0 || (len(tiers) > 0 && sr.Latencies["source_pause_stall"].Count > 0) {
		summaryStats = append(summaryStats, kv{"Max Source Pause Stall", fmt.Sprintf("%.1f ms", maxStallMs)})
	}
	if d, ok := sr.Latencies["warm_materialize_first_ping"]; ok && d.Count > 0 {
		summaryStats = append(summaryStats, kv{"Warm First Ping P50", fmt.Sprintf("%.1f ms", d.P50Ms)})
	}
	if d, ok := sr.Latencies["cold_materialize_first_ping"]; ok && d.Count > 0 {
		coldLabel := "Cold First Ping P50"
		if anyCold && !allColdEvicted {
			coldLabel = "Cold First Ping P50 (no evict)"
		}
		summaryStats = append(summaryStats, kv{coldLabel, fmt.Sprintf("%.1f ms", d.P50Ms)})
	}
	if hasCross {
		label := "FAIL"
		if crossNode.CrossNodeOK {
			label = fmt.Sprintf("PASS (%.1f ms)", crossNode.FirstPingMs)
		}
		summaryStats = append(summaryStats, kv{"Cross-Node Cold Boot", label})
	}
	if len(overrides) > 0 {
		okCnt := 0
		for _, ov := range overrides {
			if ov.OK && ov.OverrideVerified {
				okCnt++
			}
		}
		summaryStats = append(summaryStats, kv{"Resource Overrides", fmt.Sprintf("%d / %d Verified", okCnt, len(overrides))})
	}
	if len(summaryStats) > 0 {
		body.WriteString("<table class=\"booktabs\"><thead><tr><th>Snapshot &amp; Restore Metric</th><th class=\"num\">Measured Value</th></tr></thead><tbody>\n")
		for _, s := range summaryStats {
			body.WriteString(fmt.Sprintf("<tr><td>%s</td><td class=\"num\">%s</td></tr>\n", html.EscapeString(s.k), html.EscapeString(s.v)))
		}
		body.WriteString("</tbody></table>\n")
	}

	if len(fanout) > 0 {
		body.WriteString("<h3>Concurrent Fan-Out Restore</h3>\n")
		body.WriteString("<table class=\"booktabs\"><thead><tr><th>Concurrency</th><th class=\"num\">Succeeded / Total</th><th class=\"num\">First Ping (P50 / P95 / P99 ms)</th><th class=\"num\">Guest Boot Gap (P50 / P95 / P99 ms)</th></tr></thead><tbody>")
		for _, f := range fanout {
			pingStr := "-"
			if f.FirstPing.Count > 0 {
				pingStr = fmt.Sprintf("%.1f / %.1f / %.1f", f.FirstPing.P50Ms, f.FirstPing.P95Ms, f.FirstPing.P99Ms)
			}
			gapStr := "-"
			if f.GuestBootGap.Count > 0 {
				gapStr = fmt.Sprintf("%.1f / %.1f / %.1f", f.GuestBootGap.P50Ms, f.GuestBootGap.P95Ms, f.GuestBootGap.P99Ms)
			}
			body.WriteString(fmt.Sprintf("<tr><td class=\"mono-cell\">c=%d</td><td class=\"num\">%d / %d</td><td class=\"num\">%s</td><td class=\"num\">%s</td></tr>", f.Concurrency, f.Succeeded, f.Total, pingStr, gapStr))
		}
		body.WriteString("</tbody></table>\n")
	}

	if len(overrides) > 0 {
		body.WriteString("<h3>Resource Overrides</h3>\n")
		body.WriteString("<table class=\"booktabs\"><thead><tr><th>Target (vCPU / MiB)</th><th>Observed (vCPU / MiB)</th><th class=\"num\">First Ping / Boot Gap (ms)</th><th class=\"num\">Status</th></tr></thead><tbody>")
		for _, ov := range overrides {
			cls := "status-pass"
			st := "VERIFIED"
			if !ov.OK || !ov.OverrideVerified {
				cls = "status-fail"
				st = "FAILED"
			}
			body.WriteString(fmt.Sprintf("<tr><td class=\"mono-cell\">%d vCPU / %d MiB</td><td class=\"mono-cell\">%d vCPU / %.1f MiB</td><td class=\"num\">%.1f / %.1f</td><td class=\"num\"><span class=\"%s\">%s</span></td></tr>",
				ov.VCPUs, ov.MemoryMiB, ov.ObservedVCPUs, ov.ObservedMemoryMiB, ov.FirstPingMs, ov.BootGapMs, cls, st))
		}
		body.WriteString("</tbody></table>\n")
	}

	return fmt.Sprintf(`
<section class="paper-section" id="section-rootfs-only-restore">
  <h2>%d. RootfsOnly Snapshot &amp; Cold-Boot Restore (FSEP-0001)</h2>
  %s
</section>
`, secNum, body.String())
}

type barItem struct {
	Label string
	Value float64
	Unit  string
	Color string
}

func renderHorizontalBarSVG(ariaLabel, xAxisTitle string, items []barItem) string {
	const (
		w     = 450.0
		rowH  = 34.0
		padL  = 144.0
		padR  = 92.0
		padT  = 12.0
		padB  = 38.0
		plotW = w - padL - padR
	)
	barsH := float64(len(items)) * rowH
	h := padT + barsH + padB
	maxV := 1.0
	for _, it := range items {
		if it.Value > maxV {
			maxV = it.Value
		}
	}
	maxV = niceCeiling(maxV)

	var svg strings.Builder
	svg.WriteString(fmt.Sprintf(`<svg viewBox="0 0 %.0f %.0f" class="chart-svg" role="img" aria-label="%s">`, w, h, html.EscapeString(ariaLabel)))
	svg.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="0" fill="#ffffff"/>`, padL, padT, plotW, barsH))

	// Vertical dashed gridlines and inward X ticks (0%, 25%, 50%, 75%, 100%)
	for i := 0; i <= 4; i++ {
		frac := float64(i) / 4.0
		x := padL + plotW*frac
		if i > 0 && i < 4 {
			svg.WriteString(fmt.Sprintf(`<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" class="grid-line"/>`, x, padT, x, padT+barsH))
		}
		lbl := ""
		if i%2 == 0 {
			lbl = fmt.Sprintf("%.0f", maxV*frac)
		}
		renderMATLABXTick(&svg, x, padT, barsH, lbl)
	}

	const tickLen = 4.0
	for i, it := range items {
		y := padT + float64(i)*rowH
		midY := y + rowH/2.0
		bw := math.Max(2, (it.Value/maxV)*plotW)
		tip := fmt.Sprintf("%s: %.2f %s", it.Label, it.Value, it.Unit)
		svg.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="end" class="axis-label">%s</text>`, padL-6, midY+3.5, html.EscapeString(it.Label)))
		svg.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="18" rx="0" fill="%s" stroke="#111111" stroke-width="0.8" class="hoverable" tabindex="0" data-tip="%s"/>`, padL, midY-9, bw, it.Color, html.EscapeString(tip)))
		// Inward ticks on left and right axes at bar midpoint.
		svg.WriteString(fmt.Sprintf(`<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" class="axis-tick"/>`, padL, midY, padL+tickLen, midY))
		svg.WriteString(fmt.Sprintf(`<line x1="%.1f" y1="%.1f" x2="%.1f" y2="%.1f" class="axis-tick"/>`, padL+plotW-tickLen, midY, padL+plotW, midY))
		svg.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="end" class="axis-label">%.1f %s</text>`, w-4, midY+3.5, it.Value, html.EscapeString(it.Unit)))
	}
	renderMATLABBox(&svg, padL, padT, plotW, barsH)
	if xAxisTitle != "" {
		svg.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="middle" class="axis-title">%s</text>`, padL+plotW/2, h-6, html.EscapeString(xAxisTitle)))
	}
	svg.WriteString(`</svg>`)
	return svg.String()
}

type groupedBar struct {
	Group    string
	Baseline float64
	Noisy    float64
}

func renderGroupedBarSVG(ariaLabel string, groups []groupedBar) string {
	const (
		w     = 880.0
		h     = 282.0
		padL  = 60.0
		padR  = 24.0
		padT  = 36.0
		padB  = 42.0
		plotW = w - padL - padR
		plotH = h - padT - padB
	)
	maxV := 1.0
	for _, g := range groups {
		if g.Baseline > maxV {
			maxV = g.Baseline
		}
		if g.Noisy > maxV {
			maxV = g.Noisy
		}
	}
	maxV = niceCeiling(maxV * 1.15)

	var svg strings.Builder
	svg.WriteString(fmt.Sprintf(`<svg viewBox="0 0 %.0f %.0f" class="chart-svg" role="img" aria-label="%s">`, w, h, html.EscapeString(ariaLabel)))
	svg.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="0" fill="#ffffff"/>`, padL, padT, plotW, plotH))
	renderMATLABYGridAndTicks(&svg, padL, padT, plotW, plotH, 4, maxV, func(v float64) string {
		return fmt.Sprintf("%.0f", v)
	})

	gw := plotW / float64(len(groups))
	bw := math.Min(48.0, gw*0.24)
	for i, g := range groups {
		cx := padL + gw*(float64(i)+0.5)
		bh1 := (g.Baseline / maxV) * plotH
		bh2 := (g.Noisy / maxV) * plotH
		y1 := padT + plotH - bh1
		y2 := padT + plotH - bh2
		x1 := cx - bw - 4
		x2 := cx + 4
		svg.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="0" fill="%s" stroke="#111111" stroke-width="0.8" class="hoverable" tabindex="0" data-tip="%s Baseline: %.2f ms"/>`, x1, y1, bw, math.Max(1.5, bh1), matlabBlue, g.Group, g.Baseline))
		svg.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="middle" class="data-label" fill="#111111">%.1f</text>`, x1+bw/2, math.Max(padT+11, y1-4), g.Baseline))
		svg.WriteString(fmt.Sprintf(`<rect x="%.1f" y="%.1f" width="%.1f" height="%.1f" rx="0" fill="%s" stroke="#111111" stroke-width="0.8" class="hoverable" tabindex="0" data-tip="%s Noisy: %.2f ms"/>`, x2, y2, bw, math.Max(1.5, bh2), matlabOrange, g.Group, g.Noisy))
		svg.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="middle" class="data-label" fill="#111111">%.1f</text>`, x2+bw/2, math.Max(padT+11, y2-4), g.Noisy))
		renderMATLABXTick(&svg, cx, padT, plotH, g.Group)
	}
	renderMATLABBox(&svg, padL, padT, plotW, plotH)
	svg.WriteString(renderMATLABLegendBox(w-padR, 7, []legendItem{
		{Kind: "bar", Label: "Baseline (Idle Aggressors)", Color: matlabBlue},
		{Kind: "bar", Label: "Noisy (Active Aggressors)", Color: matlabOrange},
	}))
	svg.WriteString(fmt.Sprintf(`<text x="%.1f" y="%.1f" text-anchor="middle" class="axis-title">Latency Quantile</text>`, padL+plotW/2, h-7))
	svg.WriteString(fmt.Sprintf(`<text x="16" y="%.1f" text-anchor="middle" transform="rotate(-90 16 %.1f)" class="axis-title">Victim Exec Latency (ms)</text>`, padT+plotH/2, padT+plotH/2))
	svg.WriteString(`</svg>`)
	return svg.String()
}

func renderSuiteOverviewAndAuditSection(secNum int, rep *report.Report) string {
	names := make([]string, 0, len(rep.Suites))
	for k := range rep.Suites {
		names = append(names, k)
	}
	sort.Strings(names)

	var rows strings.Builder
	for _, name := range names {
		sr := rep.Suites[name]
		stCls := "status-pass"
		if sr.Status != "passed" {
			stCls = "status-fail"
		}
		ack := "-"
		if d, ok := sr.Latencies["t_api_ack"]; ok && d.Count > 0 {
			ack = fmt.Sprintf("%.1f / %.1f", d.P50Ms, d.P99Ms)
		}
		ping := "-"
		if d, ok := sr.Latencies["t_first_ping"]; ok && d.Count > 0 {
			ping = fmt.Sprintf("%.1f / %.1f", d.P50Ms, d.P99Ms)
		}
		rows.WriteString(fmt.Sprintf(
			`<tr><td><code>%s</code></td><td><span class="%s">%s</span></td><td class="num">%d / %d</td><td class="num">%.2f</td><td class="num">%s</td><td class="num">%s</td><td class="num">%.1f</td></tr>`,
			html.EscapeString(name), stCls, html.EscapeString(strings.ToUpper(sr.Status)), sr.SucceededOps, sr.TotalOps, sr.ThroughputRPS, ack, ping, sr.DurationSeconds,
		))
	}
	if len(names) == 0 {
		rows.WriteString(`<tr><td colspan="7" class="muted">No suites recorded in this report.</td></tr>`)
	}

	var auditBlock strings.Builder
	if la := rep.LeakAudit; la != nil {
		gateCls := "status-pass"
		gateTxt := "PASS"
		if !la.Passed {
			gateCls = "status-fail"
			gateTxt = "FAIL"
		}
		auditBlock.WriteString(fmt.Sprintf("<h3>%d.2 Stability &amp; Leak Audit</h3>\n", secNum))
		auditBlock.WriteString("<table class=\"booktabs\">\n<thead><tr><th>Audit Check</th><th class=\"num\">Observed</th><th class=\"num\">Status</th></tr></thead>\n<tbody>\n")
		auditRow := func(label, val string, ok bool) {
			cls := "status-pass"
			st := "PASS"
			if !ok {
				cls = "status-fail"
				st = "FAIL"
			}
			auditBlock.WriteString(fmt.Sprintf("<tr><td>%s</td><td class=\"num\">%s</td><td class=\"num\"><span class=\"%s\">%s</span></td></tr>\n",
				html.EscapeString(label), html.EscapeString(val), cls, st))
		}
		hostOOMLabel := fmt.Sprintf("%d", la.HostOOMKills)
		hostOOMOK := la.HostOOMKills == 0
		if la.ExpectedSandboxOOMKills > 0 {
			hostOOMLabel = fmt.Sprintf("%d (expected %d)", la.HostOOMKills, la.ExpectedSandboxOOMKills)
			if chk, exists := la.Checks["host_oom"]; exists {
				hostOOMOK = chk == "pass"
			} else {
				hostOOMOK = max(0, la.HostOOMKills-la.ExpectedSandboxOOMKills) == 0
			}
		}
		auditRow("Host OOM Kills", hostOOMLabel, hostOOMOK)
		auditRow("Pod Cgroup OOM Kills", fmt.Sprintf("%d", la.PodCgroupOOMKills), la.PodCgroupOOMKills == 0)
		auditRow("Residual Sandbox CRs", fmt.Sprintf("%d", la.ResidualSandboxCRs), la.ResidualSandboxCRs == 0)
		auditRow("Residual Snapshot CRs", fmt.Sprintf("%d", la.ResidualSnapshotCRs), la.ResidualSnapshotCRs == 0)
		auditRow("Orphaned ublk Devices", fmt.Sprintf("%d", la.OrphanedUblkDevices), la.OrphanedUblkDevices == 0)
		auditRow("Leaked Firecracker PIDs", fmt.Sprintf("%d", la.LeakedFirecrackerPIDs), la.LeakedFirecrackerPIDs == 0)
		if la.BaselineCleanSlots > 0 || la.LostCleanSlots > 0 {
			auditRow("Lost Clean Slots", fmt.Sprintf("%d", la.LostCleanSlots), la.LostCleanSlots == 0)
		}
		if la.StateRootFreeHeadroomG > 0 {
			auditRow("StateRoot Free Headroom", fmt.Sprintf("%.2f GiB", la.StateRootFreeHeadroomG), true)
		}
		auditBlock.WriteString(fmt.Sprintf("<tr><td><strong>Overall Audit Gate</strong></td><td class=\"num\">%s</td><td class=\"num\"><span class=\"%s\">%s</span></td></tr>\n",
			html.EscapeString(leakAuditFailureSummary(la)), gateCls, gateTxt))
		auditBlock.WriteString("</tbody>\n</table>\n")
	}

	return fmt.Sprintf(`
<section class="paper-section" id="section-suite-overview">
  <h2>%d. Suite Summary &amp; Stability Audit</h2>
  <h3>%d.1 Executed Suite Overview</h3>
  <table class="booktabs">
    <thead><tr><th>Suite</th><th>Status</th><th class="num">OK / Total</th><th class="num">Throughput (RPS)</th><th class="num">t_api_ack P50/P99 (ms)</th><th class="num">t_first_ping P50/P99 (ms)</th><th class="num">Duration (s)</th></tr></thead>
    <tbody>%s</tbody>
  </table>
  %s
</section>
`, secNum, secNum, rows.String(), auditBlock.String())
}

func renderFooter(rep *report.Report) string {
	return fmt.Sprintf(
		`<footer class="footer">OpenSandbox Benchmark Technical Report · Run ID: <code>%s</code> · Profile: <code>%s</code> · Commit: <code>%s</code></footer>`,
		html.EscapeString(rep.Provenance.RunID),
		html.EscapeString(rep.Provenance.ProfileName),
		html.EscapeString(shortSHA(rep.Provenance.OpenSandboxCommit)),
	)
}

func formatMemoryCapacity(raw string) string {
	s := strings.TrimSpace(raw)
	if strings.HasSuffix(s, "Ki") {
		var ki float64
		if _, err := fmt.Sscanf(strings.TrimSuffix(s, "Ki"), "%f", &ki); err == nil && ki > 0 {
			return fmt.Sprintf("%.0f GiB RAM", ki/(1024*1024))
		}
	}
	return s
}

func shortSHA(s string) string {
	if len(s) > 10 {
		return s[:10]
	}
	if s == "" {
		return "n/a"
	}
	return s
}

func niceCeiling(v float64) float64 {
	if v <= 0 {
		return 1
	}
	exp := math.Pow(10, math.Floor(math.Log10(v)))
	n := v / exp
	for _, step := range []float64{1.2, 1.5, 2.0, 2.5, 3.0, 4.0, 5.0, 6.0, 8.0, 10.0} {
		if n <= step {
			return step * exp
		}
	}
	return 10.0 * exp
}

func asMap(v any) map[string]any {
	if v == nil {
		return nil
	}
	if m, ok := v.(map[string]any); ok {
		return m
	}
	b, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	var m map[string]any
	if json.Unmarshal(b, &m) == nil {
		return m
	}
	return nil
}

func asFloat(v any) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case float32:
		return float64(t)
	case int:
		return float64(t)
	case int64:
		return float64(t)
	case json.Number:
		f, _ := t.Float64()
		return f
	default:
		return 0
	}
}

func asString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func absInt(x int) int {
	if x < 0 {
		return -x
	}
	return x
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

const reportCSS = `
:root {
  --bg: #ffffff;
  --ink: #111111;
  --muted: #444444;
  --rule: #111111;
  --rule-light: #e5e5e5;
  --grid: #d0d0d0;
  --font-serif: Georgia, "Times New Roman", "STIXGeneral", serif;
  --font-sans: Helvetica, Arial, sans-serif;
  --font-mono: "SFMono-Regular", Menlo, Consolas, monospace;
}
* { box-sizing: border-box; border-radius: 0; }
body {
  margin: 0;
  background: var(--bg);
  color: var(--ink);
  font-family: var(--font-serif);
  font-size: 15px;
  line-height: 1.55;
}
.container {
  max-width: 980px;
  margin: 0 auto;
  padding: 36px 28px 56px;
}

/* Academic Paper Masthead */
.paper-header {
  text-align: center;
  padding: 18px 0 16px;
  margin-bottom: 28px;
  border-top: 1.5px solid var(--rule);
  border-bottom: 1.5px solid var(--rule);
}
.paper-kicker {
  font-family: var(--font-sans);
  font-size: 0.72rem;
  letter-spacing: 0.12em;
  text-transform: uppercase;
  color: var(--muted);
  margin-bottom: 6px;
}
.paper-header h1 {
  margin: 0 0 10px;
  font-family: var(--font-serif);
  font-size: 1.65rem;
  font-weight: 700;
  color: var(--ink);
  letter-spacing: -0.01em;
}
.meta-row {
  display: flex;
  flex-wrap: wrap;
  justify-content: center;
  gap: 6px 10px;
  font-size: 0.84rem;
  color: var(--muted);
}
.meta-sep { color: #888888; }

/* Numbered Academic Sections */
.paper-section, .card {
  background: var(--bg);
  padding: 0;
  margin: 0 0 32px;
  border: none;
}
.paper-section h2, .card h2 {
  font-family: var(--font-serif);
  font-size: 1.22rem;
  font-weight: 700;
  color: var(--ink);
  margin: 0 0 12px;
  padding-bottom: 5px;
  border-bottom: 1px solid var(--rule);
}
.paper-section h3, .card h3 {
  font-family: var(--font-serif);
  font-size: 1.0rem;
  font-weight: 700;
  color: var(--ink);
  margin: 18px 0 10px;
}
.section-intro, .subtitle {
  margin: 0 0 12px;
  font-size: 0.9rem;
  color: var(--muted);
}
.subsection { margin-bottom: 22px; }
.subsection-head, .card-head {
  display: flex;
  flex-wrap: wrap;
  justify-content: space-between;
  align-items: baseline;
  gap: 12px;
  margin-bottom: 10px;
}
.subsection-head h3 { margin: 0; }
.view-caption {
  margin: 0 0 10px;
  font-family: var(--font-sans);
  font-size: 0.8rem;
  color: var(--muted);
}

/* Figures & Captions */
.figure {
  margin: 10px 0 18px;
  padding: 0;
}
.panel-title {
  font-family: var(--font-sans);
  font-size: 0.82rem;
  font-weight: 700;
  color: var(--ink);
  text-align: center;
  margin-bottom: 4px;
}
.figure figcaption {
  margin-top: 8px;
  font-family: var(--font-serif);
  font-size: 0.86rem;
  line-height: 1.45;
  color: var(--ink);
}
.two-col {
  display: grid;
  grid-template-columns: repeat(auto-fit, minmax(360px, 1fr));
  gap: 18px;
  align-items: start;
}

/* MATLAB SVG Styling */
.chart-svg { width: 100%; height: auto; display: block; background: #ffffff; }
.grid-line { stroke: var(--grid); stroke-width: 0.75; stroke-dasharray: 2,2; }
.axis-tick { stroke: #000000; stroke-width: 1; }
.axis-label { font-family: var(--font-sans); fill: #000000; font-size: 10.5px; }
.axis-title { font-family: var(--font-sans); fill: #000000; font-size: 11px; font-weight: 700; }
.data-label { font-family: var(--font-sans); font-size: 9.5px; font-weight: 600; }
.legend-label { font-family: var(--font-sans); fill: #000000; font-size: 9.5px; }
.hoverable { cursor: pointer; }
.hoverable:hover, .hoverable:focus { outline: none; stroke-width: 1.4; }

/* Concurrency Switcher (Crisp Square Tabs) */
.switcher {
  display: inline-flex;
  flex-wrap: wrap;
}
.switch-btn {
  background: #ffffff;
  color: var(--ink);
  border: 1px solid var(--rule);
  margin-left: -1px;
  padding: 4px 10px;
  font-family: var(--font-sans);
  font-size: 0.78rem;
  font-weight: 600;
  cursor: pointer;
}
.switch-btn:first-child { margin-left: 0; }
.switch-btn.active {
  background: var(--ink);
  color: #ffffff;
}

/* Booktabs Three-Line Tables */
.booktabs, .mini-table {
  width: 100%;
  border-collapse: collapse;
  margin: 12px 0 18px;
  font-size: 0.86rem;
  border-top: 1.5px solid var(--rule);
  border-bottom: 1.5px solid var(--rule);
  background: #ffffff;
}
.booktabs th, .booktabs td,
.mini-table th, .mini-table td {
  padding: 7px 10px;
  text-align: left;
  border-left: none;
  border-right: none;
  border-bottom: 1px solid var(--rule-light);
  vertical-align: top;
}
.booktabs thead th, .mini-table thead th {
  font-family: var(--font-serif);
  font-weight: 700;
  color: var(--ink);
  background: #ffffff;
  border-bottom: 1px solid var(--rule);
}
.booktabs tbody tr:last-child td,
.mini-table tbody tr:last-child td {
  border-bottom: none;
}
.booktabs.compact th, .booktabs.compact td { padding: 5px 8px; font-size: 0.82rem; }
.num {
  text-align: right !important;
  font-family: var(--font-mono);
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
}
.mono-cell {
  font-family: var(--font-mono);
  font-size: 0.82rem;
  word-break: break-word;
}

/* Flat Academic Status Labels (Zero Rounded Pills) */
.status-pass, .badge-pass {
  font-family: var(--font-mono);
  font-size: 0.78rem;
  font-weight: 700;
  color: #2e6b17;
  background: none;
  padding: 0;
}
.status-fail, .badge-fail {
  font-family: var(--font-mono);
  font-size: 0.78rem;
  font-weight: 700;
  color: #A2142F;
  background: none;
  padding: 0;
}
.badge { font-family: var(--font-mono); font-size: 0.78rem; font-weight: 700; }
.delta-good { color: #2e6b17; font-weight: 700; }
.delta-bad { color: #A2142F; font-weight: 700; }
.delta-neutral { color: var(--muted); font-weight: 600; }

/* Compatibility classes for compare.go */
.legend { display: flex; flex-wrap: wrap; gap: 14px; font-family: var(--font-sans); font-size: 0.78rem; color: var(--ink); }
.leg-item { display: inline-flex; align-items: center; gap: 6px; }
.swatch { display: inline-block; width: 10px; height: 10px; border: 0.8px solid #111111; }
.swatch-dash { display: inline-block; width: 16px; height: 0; border-top: 2px dashed; }
.swatch-line { display: inline-block; width: 16px; height: 0; border-top: 2px solid; }

code {
  font-family: var(--font-mono);
  font-size: 0.84em;
  color: var(--ink);
  background: none;
  border: none;
  padding: 0;
}
.muted { color: var(--muted); text-align: center; }

.footer {
  text-align: center;
  font-family: var(--font-serif);
  font-size: 0.8rem;
  color: var(--muted);
  margin-top: 36px;
  padding-top: 14px;
  border-top: 1px solid var(--rule);
}

/* Sharp Academic Tooltip */
.tooltip {
  position: fixed;
  pointer-events: none;
  background: #ffffff;
  color: #111111;
  border: 1px solid #111111;
  padding: 5px 9px;
  font-family: var(--font-mono);
  font-size: 0.76rem;
  opacity: 0;
  z-index: 100;
}

@media print {
  body { background: #ffffff; color: #000000; font-size: 11pt; -webkit-print-color-adjust: exact; print-color-adjust: exact; }
  .container { max-width: 100%; padding: 0; }
  .paper-section, .figure, .booktabs { break-inside: avoid; }
  .tooltip, .switcher { display: none !important; }
}
`

const reportJS = `
(function () {
  var tip = document.getElementById('tooltip');
  function showTip(el, clientX, clientY) {
    if (!tip || !el) return;
    tip.textContent = el.getAttribute('data-tip');
    var left = Math.max(8, Math.min(window.innerWidth - 280, clientX + 12));
    var top = Math.max(8, clientY - 32);
    tip.style.left = left + 'px';
    tip.style.top = top + 'px';
    tip.style.opacity = '1';
  }
  function hideTip() {
    if (tip) tip.style.opacity = '0';
  }
  document.addEventListener('mousemove', function (e) {
    var el = e.target.closest ? e.target.closest('[data-tip]') : null;
    if (!el) { hideTip(); return; }
    showTip(el, e.clientX, e.clientY);
  });
  document.addEventListener('focusin', function (e) {
    var el = e.target && e.target.getAttribute && e.target.getAttribute('data-tip') ? e.target : null;
    if (!el) return;
    var r = el.getBoundingClientRect();
    showTip(el, r.left + r.width / 2, r.top);
  });
  document.addEventListener('focusout', hideTip);
  var btns = document.querySelectorAll('[data-lat-target]');
  btns.forEach(function (btn) {
    btn.addEventListener('click', function () {
      var target = btn.getAttribute('data-lat-target');
      btns.forEach(function (b) {
        var active = b.getAttribute('data-lat-target') === target;
        b.classList.toggle('active', active);
        b.setAttribute('aria-selected', active ? 'true' : 'false');
      });
      document.querySelectorAll('[data-lat-view]').forEach(function (v) {
        v.style.display = v.getAttribute('data-lat-view') === target ? '' : 'none';
      });
    });
  });
})();
`
