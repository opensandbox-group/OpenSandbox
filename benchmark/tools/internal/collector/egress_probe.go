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

package collector

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// FastletPodInfo identifies a running Fastlet Pod and the node hosting it.
type FastletPodInfo struct {
	Namespace string
	PodName   string
	NodeName  string
	PodIP     string
}

// ContainerProcTelemetry holds point-in-time cgroup CPU/memory and process counters
// sampled directly inside a Fastlet Pod container (egress or fastlet).
type ContainerProcTelemetry struct {
	Timestamp     time.Time `json:"timestamp"`
	CPUUsageUsec  int64     `json:"cpu_usage_usec"`
	CPUUserUsec   int64     `json:"cpu_user_usec,omitempty"`
	CPUSystemUsec int64     `json:"cpu_system_usec,omitempty"`
	NrPeriods     int64     `json:"nr_periods,omitempty"`
	NrThrottled   int64     `json:"nr_throttled,omitempty"`
	ThrottledUsec int64     `json:"throttled_usec,omitempty"`
	CgroupMemMiB  float64   `json:"cgroup_mem_mib,omitempty"`

	PrimaryRSSMiB   float64 `json:"primary_rss_mib,omitempty"`
	PrimaryOpenFDs  int64   `json:"primary_open_fds,omitempty"`
	PrimaryThreads  int64   `json:"primary_threads,omitempty"`
	MitmRSSMiB      float64 `json:"mitm_rss_mib,omitempty"`
	MitmOpenFDs     int64   `json:"mitm_open_fds,omitempty"`
	MitmThreads     int64   `json:"mitm_threads,omitempty"`
	MitmPIDCount    int     `json:"mitm_pid_count,omitempty"`
	Goroutines      float64 `json:"goroutines,omitempty"`
	PromCPUSeconds  float64 `json:"prom_cpu_seconds,omitempty"`
	NftFastLines    int64   `json:"nft_fast_sandbox_lines,omitempty"`
	NftMitmLines    int64   `json:"nft_mitm_lines,omitempty"`
	NftGatewayLines int64   `json:"nft_gateway_dns_lines,omitempty"`
}

// EgressPodTelemetrySnapshot bundles synchronized egress + fastlet container telemetry
// from a single Fastlet Pod.
type EgressPodTelemetrySnapshot struct {
	Timestamp time.Time              `json:"timestamp"`
	Namespace string                 `json:"namespace"`
	PodName   string                 `json:"pod_name"`
	NodeName  string                 `json:"node_name,omitempty"`
	Egress    ContainerProcTelemetry `json:"egress"`
	Fastlet   ContainerProcTelemetry `json:"fastlet"`
	Warnings  []string               `json:"warnings,omitempty"`
}

// EgressDenyFirstLogEntry captures one parsed OnRegistered enforcement timing line
// emitted by components/egress/fastsandbox_server.go.
type EgressDenyFirstLogEntry struct {
	SubjectUID    string  `json:"subject_uid"`
	TotalMs       float64 `json:"total_ms"`
	DenyFirstMs   float64 `json:"deny_first_ms"`
	DNSRedirectMs float64 `json:"dns_redirect_ms"`
	MitmMs        float64 `json:"mitm_ms"`
}

var egressDenyFirstLogRe = regexp.MustCompile(
	`subject\s+([^\s]+)\s+deny-first enforced\s+\([^)]*\)\s+total=(\d+)ms\s+denyFirst=(\d+)ms\s+dnsRedirect=(\d+)ms\s+mitm=(\d+)ms`,
)

// EgressPodProbe inspects a single Fastlet Pod's egress and fastlet containers directly
// via pods/exec, pods/log, and local Prometheus /metrics.
type EgressPodProbe struct {
	cfg     Config
	clients *Clients
	scraper *PrometheusScraper
}

// NewEgressPodProbe constructs an EgressPodProbe.
func NewEgressPodProbe(cfg Config, clients *Clients, scraper *PrometheusScraper) *EgressPodProbe {
	cfg.applyDefaults()
	return &EgressPodProbe{
		cfg:     cfg,
		clients: clients,
		scraper: scraper,
	}
}

// ListFastletPods lists all Running, Ready, non-terminating Fastlet Pods sorted by NodeName.
func (p *EgressPodProbe) ListFastletPods(ctx context.Context) ([]FastletPodInfo, error) {
	if p == nil || p.clients == nil || p.clients.Clientset == nil {
		return nil, fmt.Errorf("egress probe requires kubernetes clientset")
	}
	podList, err := p.clients.Clientset.CoreV1().Pods(p.cfg.ResourceNamespace).List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list pods in %s: %w", p.cfg.ResourceNamespace, err)
	}
	var out []FastletPodInfo
	for i := range podList.Items {
		pod := &podList.Items[i]
		if !isFastletPod(pod) || pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning || !isPodReady(pod) {
			continue
		}
		out = append(out, FastletPodInfo{
			Namespace: pod.Namespace,
			PodName:   pod.Name,
			NodeName:  pod.Spec.NodeName,
			PodIP:     pod.Status.PodIP,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].NodeName != out[j].NodeName {
			return out[i].NodeName < out[j].NodeName
		}
		return out[i].PodName < out[j].PodName
	})
	return out, nil
}

const containerTelemetryScriptBody = `
echo "===CGROUP==="
if [ -r /sys/fs/cgroup/cpu.stat ]; then
  awk '/^(usage_usec|user_usec|system_usec|nr_periods|nr_throttled|throttled_usec)[[:space:]]/{print $1"="$2}' /sys/fs/cgroup/cpu.stat 2>/dev/null || true
elif [ -r /sys/fs/cgroup/cpu/cpuacct.usage ]; then
  ns=$(cat /sys/fs/cgroup/cpu/cpuacct.usage 2>/dev/null || echo 0)
  echo "usage_usec=$((ns / 1000))"
  if [ -r /sys/fs/cgroup/cpu/cpu.stat ]; then
    awk '/^nr_periods/{print "nr_periods="$2} /^nr_throttled/{print "nr_throttled="$2} /^throttled_time/{printf "throttled_usec=%.0f\n", $2/1000}' /sys/fs/cgroup/cpu/cpu.stat 2>/dev/null || true
  fi
fi
if [ -r /sys/fs/cgroup/memory.current ]; then
  echo "mem_current_bytes=$(cat /sys/fs/cgroup/memory.current 2>/dev/null || echo 0)"
elif [ -r /sys/fs/cgroup/memory/memory.usage_in_bytes ]; then
  echo "mem_current_bytes=$(cat /sys/fs/cgroup/memory/memory.usage_in_bytes 2>/dev/null || echo 0)"
fi

echo "===PROCS==="
prim_rss=0
prim_fds=0
prim_thr=0
mitm_rss=0
mitm_fds=0
mitm_thr=0
mitm_cnt=0
for comm in /proc/[0-9]*/comm; do
  [ -r "$comm" ] || continue
  dir=${comm%/comm}
  pid=${dir#/proc/}
  [ "$pid" = "$$" ] && continue
  name=$(cat "$comm" 2>/dev/null || true)
  case "$name" in
    sh|ash|dash|bash) continue ;;
  esac
  ppid=$(awk '/^PPid:/{print $2; exit}' "$dir/status" 2>/dev/null || echo 0)
  [ "$ppid" = "$$" ] && continue
  argv0=$(tr '\0' '\n' < "$dir/cmdline" 2>/dev/null | head -n 1 || true)
  base=${argv0##*/}
  cmdline=$(tr '\0' ' ' < "$dir/cmdline" 2>/dev/null || true)
  rss=$(awk '/^VmRSS:/{print $2; exit}' "$dir/status" 2>/dev/null || echo 0)
  thr=$(awk '/^Threads:/{print $2; exit}' "$dir/status" 2>/dev/null || echo 0)
  fds=$(ls -1 "$dir/fd" 2>/dev/null | wc -l | tr -d ' ')
  if [ "$mode" = "egress" ]; then
    case "$name:$base" in
      mitmdump:*|mitmproxy:*|*:mitmdump|*:mitmproxy)
        mitm_rss=$((mitm_rss + ${rss:-0}))
        mitm_fds=$((mitm_fds + ${fds:-0}))
        mitm_thr=$((mitm_thr + ${thr:-0}))
        mitm_cnt=$((mitm_cnt + 1))
        ;;
      python*:*)
        case "$cmdline" in
          *mitm*|*system.py*)
            mitm_rss=$((mitm_rss + ${rss:-0}))
            mitm_fds=$((mitm_fds + ${fds:-0}))
            mitm_thr=$((mitm_thr + ${thr:-0}))
            mitm_cnt=$((mitm_cnt + 1))
            ;;
        esac
        ;;
      egress:*|opensandbox-egress:*|*:egress|*:opensandbox-egress)
        prim_rss=$((prim_rss + ${rss:-0}))
        prim_fds=$((prim_fds + ${fds:-0}))
        prim_thr=$((prim_thr + ${thr:-0}))
        ;;
    esac
  else
    case "$name:$base" in
      fsb-fastlet:*|fastlet:*|*:fsb-fastlet|*:fastlet)
        prim_rss=$((prim_rss + ${rss:-0}))
        prim_fds=$((prim_fds + ${fds:-0}))
        prim_thr=$((prim_thr + ${thr:-0}))
        ;;
    esac
  fi
done
echo "prim_rss_kib=$prim_rss"
echo "prim_fds=$prim_fds"
echo "prim_thr=$prim_thr"
echo "mitm_rss_kib=$mitm_rss"
echo "mitm_fds=$mitm_fds"
echo "mitm_thr=$mitm_thr"
echo "mitm_cnt=$mitm_cnt"

if [ "$mode" = "egress" ] && [ "${skip_nft:-0}" = "0" ]; then
  echo "===NFT==="
  if command -v nft >/dev/null 2>&1; then
    echo "nft_fast=$(nft list table inet opensandbox-fast-sandbox 2>/dev/null | wc -l | tr -d ' ')"
    echo "nft_mitm=$(nft list table inet opensandbox_gateway_mitm 2>/dev/null | wc -l | tr -d ' ')"
    echo "nft_gw=$(nft list table inet opensandbox_gateway_dns 2>/dev/null | wc -l | tr -d ' ')"
  fi
fi
`

// SnapshotPod captures synchronized cgroup CPU/memory, process RSS/FDs/threads,
// nftables rule counts, and fastlet Prometheus gauges from one Fastlet Pod.
func (p *EgressPodProbe) SnapshotPod(ctx context.Context, namespace, podName string) (*EgressPodTelemetrySnapshot, error) {
	if p == nil || p.clients == nil || p.clients.Clientset == nil || p.clients.Execer == nil {
		return nil, fmt.Errorf("egress probe requires kubernetes clientset and pod execer")
	}
	pod, err := p.clients.Clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get fastlet pod %s/%s: %w", namespace, podName, err)
	}

	snap := &EgressPodTelemetrySnapshot{
		Timestamp: time.Now().UTC(),
		Namespace: namespace,
		PodName:   podName,
		NodeName:  pod.Spec.NodeName,
	}

	egressContainer := pickRuntimeContainer(pod, "egress", "opensandbox-egress")
	fastletContainer := pickRuntimeContainer(pod, "fastlet", "fsb-fastlet")

	var (
		wg          sync.WaitGroup
		egressExec  *ContainerProcTelemetry
		fastletExec *ContainerProcTelemetry
		fastletProm *MetricSet
		egressErr   error
		fastletErr  error
	)

	execTimeout := p.cfg.ExecTimeout
	if execTimeout < 30*time.Second {
		execTimeout = 30 * time.Second
	}

	if egressContainer != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			script := "mode=\"egress\"\n" + containerTelemetryScriptBody
			stdout, stderr, execErr := execCommand(ctx, p.clients.Execer, namespace, podName, egressContainer, []string{"/bin/sh", "-c", script}, execTimeout)
			if execErr != nil {
				egressErr = fmt.Errorf("egress exec (%s): %w (%s)", egressContainer, execErr, strings.TrimSpace(stderr))
				return
			}
			parsed := parseContainerProcTelemetry(stdout)
			egressExec = &parsed
		}()
	}

	if fastletContainer != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			script := "mode=\"fastlet\"\n" + containerTelemetryScriptBody
			stdout, stderr, execErr := execCommand(ctx, p.clients.Execer, namespace, podName, fastletContainer, []string{"/bin/sh", "-c", script}, execTimeout)
			if execErr != nil {
				fastletErr = fmt.Errorf("fastlet exec (%s): %w (%s)", fastletContainer, execErr, strings.TrimSpace(stderr))
				return
			}
			parsed := parseContainerProcTelemetry(stdout)
			fastletExec = &parsed
		}()
	}

	// Also scrape Fastlet's Prometheus /metrics endpoint for go_goroutines & CPU fallback.
	if p.scraper != nil && pod.Status.PodIP != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			port := resolveContainerMetricsPort(pod, []string{"fastlet", "fsb-fastlet"}, 0, 5758)
			tgt := ScrapeTarget{
				Component: ComponentFSBFastlet,
				Namespace: pod.Namespace,
				PodName:   pod.Name,
				NodeName:  pod.Spec.NodeName,
				Port:      port,
				Path:      "/metrics",
				URL:       fmt.Sprintf("http://%s:%d/metrics", pod.Status.PodIP, port),
			}
			ms, scrapeErr := p.scraper.ScrapeTarget(ctx, tgt)
			if scrapeErr != nil || ms == nil {
				return
			}
			fastletProm = ms
		}()
	}

	wg.Wait()
	if egressExec != nil {
		snap.Egress = *egressExec
	}
	if fastletExec != nil {
		snap.Fastlet = *fastletExec
	}
	if fastletProm != nil {
		if v := fastletProm.Sum("go_goroutines", nil); v > 0 {
			snap.Fastlet.Goroutines = v
		}
		if v := fastletProm.Sum("process_cpu_seconds_total", nil); v > 0 {
			snap.Fastlet.PromCPUSeconds = v
		}
		if snap.Fastlet.PrimaryRSSMiB == 0 {
			if v := fastletProm.Sum("process_resident_memory_bytes", nil); v > 0 {
				snap.Fastlet.PrimaryRSSMiB = v / float64(bytesPerMiB)
			}
		}
		if snap.Fastlet.PrimaryOpenFDs == 0 {
			if v := fastletProm.Sum("process_open_fds", nil); v > 0 {
				snap.Fastlet.PrimaryOpenFDs = int64(v)
			}
		}
	}
	if egressErr != nil {
		snap.Warnings = append(snap.Warnings, egressErr.Error())
	}
	if fastletErr != nil {
		snap.Warnings = append(snap.Warnings, fastletErr.Error())
	}
	if egressErr != nil && fastletErr != nil {
		return snap, egressErr
	}
	return snap, nil
}

func parseContainerProcTelemetry(raw string) ContainerProcTelemetry {
	out := ContainerProcTelemetry{Timestamp: time.Now().UTC()}
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		iv, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
		if err != nil {
			continue
		}
		switch strings.TrimSpace(k) {
		case "usage_usec":
			out.CPUUsageUsec = iv
		case "user_usec":
			out.CPUUserUsec = iv
		case "system_usec":
			out.CPUSystemUsec = iv
		case "nr_periods":
			out.NrPeriods = iv
		case "nr_throttled":
			out.NrThrottled = iv
		case "throttled_usec":
			out.ThrottledUsec = iv
		case "mem_current_bytes":
			out.CgroupMemMiB = float64(iv) / float64(bytesPerMiB)
		case "prim_rss_kib":
			out.PrimaryRSSMiB = float64(iv) / 1024.0
		case "prim_fds":
			out.PrimaryOpenFDs = iv
		case "prim_thr":
			out.PrimaryThreads = iv
		case "mitm_rss_kib":
			out.MitmRSSMiB = float64(iv) / 1024.0
		case "mitm_fds":
			out.MitmOpenFDs = iv
		case "mitm_thr":
			out.MitmThreads = iv
		case "mitm_cnt":
			out.MitmPIDCount = int(iv)
		case "nft_fast":
			out.NftFastLines = iv
		case "nft_mitm":
			out.NftMitmLines = iv
		case "nft_gw":
			out.NftGatewayLines = iv
		}
	}
	return out
}

// ReadDenyFirstLogs fetches egress container logs since `since` and parses every
// "subject <uid> deny-first enforced (...) total=Xms denyFirst=Yms dnsRedirect=Zms mitm=Wms" entry.
func (p *EgressPodProbe) ReadDenyFirstLogs(ctx context.Context, namespace, podName string, since time.Time) ([]EgressDenyFirstLogEntry, error) {
	if p == nil || p.clients == nil || p.clients.Clientset == nil {
		return nil, fmt.Errorf("egress probe requires kubernetes clientset")
	}
	pod, err := p.clients.Clientset.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return nil, fmt.Errorf("get fastlet pod %s/%s: %w", namespace, podName, err)
	}
	container := pickRuntimeContainer(pod, "egress", "opensandbox-egress")
	if container == "" {
		return nil, fmt.Errorf("egress container not found in pod %s/%s", namespace, podName)
	}
	opts := &corev1.PodLogOptions{
		Container: container,
	}
	if !since.IsZero() {
		mt := metav1.NewTime(since.Add(-1 * time.Second))
		opts.SinceTime = &mt
	}
	stream, err := p.clients.Clientset.CoreV1().Pods(namespace).GetLogs(podName, opts).Stream(ctx)
	if err != nil {
		return nil, fmt.Errorf("read egress logs %s/%s: %w", namespace, podName, err)
	}
	defer stream.Close()
	raw, err := io.ReadAll(io.LimitReader(stream, 8*1024*1024))
	if err != nil {
		return nil, fmt.Errorf("stream egress logs %s/%s: %w", namespace, podName, err)
	}
	var entries []EgressDenyFirstLogEntry
	for _, line := range strings.Split(string(raw), "\n") {
		m := egressDenyFirstLogRe.FindStringSubmatch(line)
		if len(m) != 6 {
			continue
		}
		totalMs, _ := strconv.ParseFloat(m[2], 64)
		denyFirstMs, _ := strconv.ParseFloat(m[3], 64)
		dnsMs, _ := strconv.ParseFloat(m[4], 64)
		mitmMs, _ := strconv.ParseFloat(m[5], 64)
		entries = append(entries, EgressDenyFirstLogEntry{
			SubjectUID:    m[1],
			TotalMs:       totalMs,
			DenyFirstMs:   denyFirstMs,
			DNSRedirectMs: dnsMs,
			MitmMs:        mitmMs,
		})
	}
	return entries, nil
}
