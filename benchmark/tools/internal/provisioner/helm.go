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

package provisioner

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
)

const (
	// BaselineReleaseTag is the OpenSandbox umbrella release tag pinned for the benchmark baseline
	// (https://github.com/opensandbox-group/OpenSandbox/releases/tag/release-1.3.0-rc.3).
	BaselineReleaseTag = "release-1.3.0-rc.3"

	// FastSandboxBaselineTag is the fast-sandbox image tag pinned for the benchmark baseline
	// (includes plainHTTP registry support from fast-sandbox PR #281).
	FastSandboxBaselineTag = "586ca2d62d7ffae0c806433b695f0f9b6b23fc70"

	defaultServerImageRepo                = "opensandbox/server"
	defaultIngressImageRepo               = "opensandbox/ingress"
	defaultExecdImage                     = "opensandbox/execd:" + BaselineReleaseTag
	defaultEgressImage                    = "opensandbox/egress:" + BaselineReleaseTag
	defaultFSBControllerImageRepo         = "opensandbox/fsb-controller"
	defaultFSBFastletImage                = "opensandbox/fsb-fastlet:" + FastSandboxBaselineTag
	defaultFSBFastletProxyImage           = "opensandbox/fsb-fastlet-proxy:" + FastSandboxBaselineTag
	defaultFSBJanitorImageRepo            = "opensandbox/fsb-janitor"
	defaultFSBFirecrackerRuntimeImageRepo = "opensandbox/fsb-firecracker-runtime"
	defaultFSBTemplateBuilderImage        = "opensandbox/fsb-sandboxtemplate-builder:" + FastSandboxBaselineTag
)

// BuildHelmValues constructs the profile-pinned Helm values map matching the
// exact value keys of manifests/charts/opensandbox and its subcharts
// (base, fast-sandbox, opensandbox-server, ingress-gateway).
// Tracing is explicitly kept disabled in Phase 1 unless overridden via prof.Stack.HelmValues.
func BuildHelmValues(prof *profile.BenchmarkProfile) map[string]any {
	systemNS, resourceNS, benchNS := resolveNamespaces(prof)
	oci := prof.Stack.FastSandbox.Runtime.OCI
	fastpathEndpoint := fmt.Sprintf("fast-sandbox-fastpath.%s.svc.cluster.local:9090", systemNS)
	gatewayHost := fmt.Sprintf("opensandbox-ingress-gateway.%s.svc.cluster.local", systemNS)
	redisDSN := fmt.Sprintf("redis://%s.%s.svc.cluster.local:%d/0", ephemeralRedisName, benchNS, ephemeralRedisPort)

	execdImage := strings.TrimSpace(prof.Stack.Template.ExecdImage)
	if execdImage == "" {
		execdImage = defaultExecdImage
	}
	execdImage = applyImageMirror(prof, execdImage)

	egressImage := strings.TrimSpace(prof.Stack.FastSandbox.Pool.EgressImage)
	if egressImage == "" {
		egressImage = defaultEgressImage
	}
	egressImage = applyImageMirror(prof, egressImage)

	publishSecret := strings.TrimSpace(prof.Stack.Template.PublishSecretRef)
	if publishSecret == "" {
		publishSecret = ociPublishSecretName
	}

	configToml := buildServerConfigToml(resourceNS, fastpathEndpoint, defaultPoolName, execdImage, egressImage, publishSecret, prof.Environment.Redis.Enabled, redisDSN)

	gatewayValues := map[string]any{
		"image": map[string]any{
			"repository": applyImageMirror(prof, defaultIngressImageRepo),
			"tag":        BaselineReleaseTag,
		},
		"dataplaneNamespace":   resourceNS,
		"providerType":         "fast-sandbox",
		"gatewayRouteMode":     "header",
		"fastpathEndpoint":     fastpathEndpoint,
		"fastSandboxNamespace": resourceNS,
		"activity": map[string]any{
			"enabled":  prof.Environment.Redis.Enabled,
			"redisDsn": redisDSN,
		},
		"wake": map[string]any{
			"enabled": prof.Environment.Redis.Enabled,
		},
		"secureAccess": map[string]any{
			"existingSecret": secureAccessSecretName,
		},
		"resources": map[string]any{
			"requests": map[string]any{
				"cpu":    "2",
				"memory": "4Gi",
			},
			"limits": map[string]any{
				"cpu":    "4",
				"memory": "8Gi",
			},
		},
		"httpConnectionPool": map[string]any{
			"maxIdleConns":        2048,
			"maxIdleConnsPerHost": 512,
		},
	}
	if prof.Environment.Tracing.InCluster {
		gatewayValues["env"] = otelMetricsEnvMaps()
	}

	ociValues := map[string]any{
		"enabled":     oci.Enabled,
		"cacheSizeGB": oci.CacheSizeGB,
		"poolLow":     oci.PoolLow,
		"poolHigh":    oci.PoolHigh,
		"poolSizeGB":  oci.PoolSizeGB,
	}

	runtimeValues := map[string]any{
		"enabled": true,
		"p2p": map[string]any{
			"enabled": false,
		},
		"image": map[string]any{
			"repository": applyImageMirror(prof, defaultFSBFirecrackerRuntimeImageRepo),
			"tag":        FastSandboxBaselineTag,
		},
		"registrySecret": agentRegistrySecretName,
		"stateRoot":      defaultStateRoot,
		"oci":            ociValues,
		"resources": map[string]any{
			"agent": map[string]any{
				"requests": map[string]any{
					"cpu":    "1",
					"memory": "1Gi",
				},
			},
			"ublkd": map[string]any{
				"requests": map[string]any{
					"cpu":    "2",
					"memory": "2Gi",
				},
			},
			"janitor": map[string]any{
				"requests": map[string]any{
					"cpu":    "200m",
					"memory": "256Mi",
				},
			},
		},
	}

	janitorValues := map[string]any{
		"image": map[string]any{
			"repository": applyImageMirror(prof, defaultFSBJanitorImageRepo),
			"tag":        FastSandboxBaselineTag,
		},
	}

	controllerValues := map[string]any{
		"image": map[string]any{
			"repository": applyImageMirror(prof, defaultFSBControllerImageRepo),
			"tag":        FastSandboxBaselineTag,
		},
		"sandboxtemplateBuilderImage": applyImageMirror(prof, defaultFSBTemplateBuilderImage),
		"fastletProxyImage":           applyImageMirror(prof, defaultFSBFastletProxyImage),
		"resources": map[string]any{
			"requests": map[string]any{
				"cpu":    "2",
				"memory": "4Gi",
			},
			"limits": map[string]any{
				"cpu":    "8",
				"memory": "8Gi",
			},
		},
		"kubeClientQPS":   200,
		"kubeClientBurst": 400,
		"fastletProxy": map[string]any{
			"resources": buildContainerResources(prof.Stack.FastSandbox.Pool.FastletProxyResources, "2", "4Gi", "4", "8Gi"),
		},
	}

	fastSandboxValues := map[string]any{
		"enabled":             true,
		"systemNamespace":     systemNS,
		"resourceNamespace":   resourceNS,
		"runtimeEnvironments": buildRuntimeEnvironmentsYAML(),
		"controller":          controllerValues,
		"janitor":             janitorValues,
		"runtime":             runtimeValues,
	}

	serverEnv := []any{
		map[string]any{
			"name":  "OPENSANDBOX_INSECURE_SERVER",
			"value": "YES",
		},
	}
	if prof.Environment.Tracing.InCluster {
		serverEnv = append(serverEnv, otelMetricsEnvMaps()...)
	}

	values := map[string]any{
		"base": map[string]any{
			"enabled": true,
			"fastSandbox": map[string]any{
				"namespaces": map[string]any{
					"createSystem": false,
					"create":       false,
					"system":       systemNS,
					"resources":    resourceNS,
				},
			},
		},
		"tracing": map[string]any{
			"enabled": false,
		},
		"fast-sandbox": fastSandboxValues,
		"ingress-gateway": map[string]any{
			"enabled": true,
			"gateway": gatewayValues,
		},
		"opensandbox-server": map[string]any{
			"server": map[string]any{
				"replicaCount": 1,
				"image": map[string]any{
					"repository": applyImageMirror(prof, defaultServerImageRepo),
					"tag":        BaselineReleaseTag,
				},
				"resources": map[string]any{
					"requests": map[string]any{
						"cpu":    "2",
						"memory": "4Gi",
					},
					"limits": map[string]any{
						"cpu":    "8",
						"memory": "16Gi",
					},
				},
				"env": serverEnv,
				"gateway": map[string]any{
					"enabled":          true,
					"host":             gatewayHost,
					"gatewayRouteMode": "header",
					"secureAccess": map[string]any{
						"existingSecret": secureAccessSecretName,
					},
				},
			},
			"configToml": configToml,
		},
	}

	if len(prof.Stack.HelmValues) > 0 {
		mergeMaps(values, prof.Stack.HelmValues)
	}
	return values
}

// buildRuntimeEnvironmentsYAML returns the fast-sandbox runtime-environments.yaml
// with firecracker.kernelPath pinned to /opt/fast-sandbox/firecracker/vmlinux.bin
// (staged by ensureFirecrackerKernel) so FSEP-0001 RootfsOnly cold-boot restores
// work without requiring operators to manually install a guest kernel.
func buildRuntimeEnvironmentsYAML() string {
	return `version: v1alpha2
environments:
  default:
    containerd:
      socket: /run/containerd/containerd.sock
      namespace: k8s.io
      defaultSnapshotter: overlayfs
      root: /var/lib/containerd
    kubelet:
      root: /var/lib/kubelet
    runtimes:
      container: {}
      gvisor: {}
      kata-qemu: {}
      kata-clh: {}
      kata-fc:
        snapshotter: blockfile
        configPath: /opt/kata/share/defaults/kata-containers/configuration-fc-fast-sandbox.toml
      kata-dragonball:
        configPath: /opt/kata/share/defaults/kata-containers/runtime-rs/configuration-dragonball-fast-sandbox.toml
      boxlite: {}
      firecracker:
        firecracker:
          binaryPath: /opt/fast-sandbox/firecracker/firecracker
          vmmDir: /opt/fast-sandbox/firecracker
          jailerPath: /opt/fast-sandbox/firecracker/jailer
          kernelPath: /opt/fast-sandbox/firecracker/vmlinux.bin
          rootfsPath: /var/lib/fast-sandbox/firecracker/rootfs
          stateRoot: /var/lib/fast-sandbox/firecracker
`
}

func buildServerConfigToml(resourceNS, fastpathEndpoint, poolName, execdImage, egressImage, publishSecret string, redisEnabled bool, redisDSN string) string {
	var b strings.Builder
	fmt.Fprintf(&b, `[server]
host = "0.0.0.0"
port = 80
api_key = ""

[log]
level = "INFO"

[runtime]
type = "kubernetes"
execd_image = %q

[kubernetes]
kubeconfig_path = ""
namespace = %q
workload_provider = "batchsandbox"
fastpath_endpoint = %q
fastpath_resource_pool = %q
template_oci_publish_secret = %q

[egress]
image = %q
mode = "dns+nft"
`, execdImage, resourceNS, fastpathEndpoint, poolName, publishSecret, egressImage)

	if redisEnabled {
		fmt.Fprintf(&b, `
[automation.idle_pause]
enabled = true
[automation.idle_pause.redis]
dsn = %q
`, redisDSN)
	}
	return b.String()
}

func mergeMaps(dst, src map[string]any) {
	for k, v := range src {
		if srcSub, ok := v.(map[string]any); ok {
			if dstSub, ok := dst[k].(map[string]any); ok {
				mergeMaps(dstSub, srcSub)
				continue
			}
		}
		dst[k] = v
	}
}

type helmChartFile struct {
	Name         string                `yaml:"name"`
	Version      string                `yaml:"version"`
	Dependencies []helmChartDependency `yaml:"dependencies"`
}

type helmChartDependency struct {
	Name       string `yaml:"name"`
	Version    string `yaml:"version"`
	Repository string `yaml:"repository"`
}

type helmChartLock struct {
	Dependencies []helmChartDependency `yaml:"dependencies"`
}

func (p *OverlayBDProvisioner) ensureHelmChartDependencies(ctx context.Context, rc *resolvedClients, chartPath string) error {
	info, err := os.Stat(chartPath)
	if err != nil || !info.IsDir() {
		return nil
	}
	chartYAMLPath := filepath.Join(chartPath, "Chart.yaml")
	rawChart, err := os.ReadFile(chartYAMLPath)
	if err != nil {
		return nil
	}
	var meta helmChartFile
	if err := yaml.Unmarshal(rawChart, &meta); err != nil {
		return fmt.Errorf("parse %s: %w", chartYAMLPath, err)
	}
	if len(meta.Dependencies) == 0 {
		return nil
	}

	needsUpdate, reason := helmDependenciesNeedUpdate(chartPath, meta)
	if !needsUpdate {
		return nil
	}

	rc.logger.Info("updating stale or missing Helm chart dependencies", "chart", chartPath, "reason", reason)
	if _, err := rc.cmd.Run(ctx, "helm", "dependency", "update", chartPath); err != nil {
		return fmt.Errorf("helm dependency update %s: %w", chartPath, err)
	}
	return nil
}

func helmDependenciesNeedUpdate(chartPath string, meta helmChartFile) (bool, string) {
	chartsDir := filepath.Join(chartPath, "charts")
	entries, err := os.ReadDir(chartsDir)
	if err != nil {
		return true, "charts/ directory is missing"
	}

	lockVersions := make(map[string]string)
	if rawLock, err := os.ReadFile(filepath.Join(chartPath, "Chart.lock")); err == nil {
		var lock helmChartLock
		if yaml.Unmarshal(rawLock, &lock) == nil {
			for _, d := range lock.Dependencies {
				if d.Name != "" {
					lockVersions[d.Name] = strings.TrimSpace(d.Version)
				}
			}
		}
	}

	for _, dep := range meta.Dependencies {
		depName := strings.TrimSpace(dep.Name)
		if depName == "" {
			continue
		}
		expectedVer := strings.TrimSpace(dep.Version)
		var subChartYAMLPath string
		if strings.HasPrefix(dep.Repository, "file://") {
			relPath := strings.TrimPrefix(dep.Repository, "file://")
			subDir := filepath.Join(chartPath, filepath.FromSlash(relPath))
			subChartYAMLPath = filepath.Join(subDir, "Chart.yaml")
			if rawSub, readErr := os.ReadFile(subChartYAMLPath); readErr == nil {
				var subMeta helmChartFile
				if yaml.Unmarshal(rawSub, &subMeta) == nil && strings.TrimSpace(subMeta.Version) != "" {
					expectedVer = strings.TrimSpace(subMeta.Version)
				}
			}
		}

		if lockVer, ok := lockVersions[depName]; ok && expectedVer != "" && lockVer != expectedVer {
			return true, fmt.Sprintf("Chart.lock pins %s=%s but local chart expects %s", depName, lockVer, expectedVer)
		}

		expectedArchive := fmt.Sprintf("%s-%s.tgz", depName, expectedVer)
		archivePrefix := depName + "-"
		foundExpectedArchive := false
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			name := entry.Name()
			if !strings.HasPrefix(name, archivePrefix) || !strings.HasSuffix(name, ".tgz") {
				continue
			}
			verPart := strings.TrimSuffix(strings.TrimPrefix(name, archivePrefix), ".tgz")
			// Guard against prefix collisions (e.g., "foo-bar-1.0.0.tgz" vs dep "foo"):
			// chart versions start with an ASCII digit.
			if verPart == "" || verPart[0] < '0' || verPart[0] > '9' {
				continue
			}
			if name != expectedArchive {
				return true, fmt.Sprintf("stale subchart archive %s (expected %s)", name, expectedArchive)
			}
			foundExpectedArchive = true
		}

		if foundExpectedArchive {
			if subChartYAMLPath != "" {
				subInfo, sErr := os.Stat(subChartYAMLPath)
				tgzInfo, tErr := os.Stat(filepath.Join(chartsDir, expectedArchive))
				if sErr == nil && tErr == nil && subInfo.ModTime().After(tgzInfo.ModTime()) {
					return true, fmt.Sprintf("local subchart %s Chart.yaml is newer than %s", depName, expectedArchive)
				}
			}
			continue
		}

		// Accept an unpacked subchart directory in charts/<depName> if its Chart.yaml matches.
		unpackedChartYAML := filepath.Join(chartsDir, depName, "Chart.yaml")
		if rawUnpacked, uErr := os.ReadFile(unpackedChartYAML); uErr == nil {
			var unpackedMeta helmChartFile
			if yaml.Unmarshal(rawUnpacked, &unpackedMeta) == nil &&
				(expectedVer == "" || strings.TrimSpace(unpackedMeta.Version) == expectedVer) {
				continue
			}
			return true, fmt.Sprintf("unpacked subchart %s version %q mismatches expected %q", depName, unpackedMeta.Version, expectedVer)
		}

		return true, fmt.Sprintf("missing subchart archive %s", expectedArchive)
	}

	return false, ""
}

func (p *OverlayBDProvisioner) installHelmStack(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile, opts Options, systemNS string) error {
	chartPath := strings.TrimSpace(prof.Stack.ChartPath)
	if chartPath == "" {
		chartPath = "manifests/charts/opensandbox"
	}

	if err := p.ensureHelmChartDependencies(ctx, rc, chartPath); err != nil {
		return err
	}

	values := BuildHelmValues(prof)
	rawYAML, err := yaml.Marshal(values)
	if err != nil {
		return fmt.Errorf("marshal helm values: %w", err)
	}

	tmpFile, err := os.CreateTemp("", "opensandbox-bench-values-*.yaml")
	if err != nil {
		return fmt.Errorf("create temp helm values file: %w", err)
	}
	valuesPath := tmpFile.Name()
	defer os.Remove(valuesPath)

	if _, err := tmpFile.Write(rawYAML); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write temp helm values file: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp helm values file: %w", err)
	}

	args := []string{
		"upgrade", "--install", p.helmReleaseName(), chartPath,
		"--namespace", systemNS,
		"--create-namespace",
		"-f", valuesPath,
		"--wait",
		"--timeout", p.readyTimeout().String(),
	}
	if opts.Kubeconfig != "" {
		args = append(args, "--kubeconfig", opts.Kubeconfig)
	}
	if opts.KubeContext != "" {
		args = append(args, "--kube-context", opts.KubeContext)
	}

	rc.logger.Info("installing OpenSandbox + fast-sandbox Helm stack", "release", p.helmReleaseName(), "chart", chartPath, "namespace", systemNS)
	if _, err := rc.cmd.Run(ctx, "helm", args...); err != nil {
		return fmt.Errorf("helm upgrade --install: %w", err)
	}
	return nil
}

func (p *OverlayBDProvisioner) uninstallHelmStack(ctx context.Context, rc *resolvedClients, opts Options, systemNS string) error {
	args := []string{
		"uninstall", p.helmReleaseName(),
		"--namespace", systemNS,
		"--ignore-not-found",
	}
	if opts.Kubeconfig != "" {
		args = append(args, "--kubeconfig", opts.Kubeconfig)
	}
	if opts.KubeContext != "" {
		args = append(args, "--kube-context", opts.KubeContext)
	}
	rc.logger.Info("uninstalling Helm release", "release", p.helmReleaseName(), "namespace", systemNS)
	if _, err := rc.cmd.Run(ctx, "helm", args...); err != nil {
		return fmt.Errorf("helm uninstall: %w", err)
	}
	return nil
}

func (p *OverlayBDProvisioner) waitForStackReady(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile, systemNS string) error {
	for _, dep := range []string{"opensandbox-server", "opensandbox-ingress-gateway", "fast-sandbox-controller"} {
		if err := p.waitForDeploymentReady(ctx, rc.kube, systemNS, dep); err != nil {
			return err
		}
	}
	if err := p.waitForDaemonSetReady(ctx, rc.kube, systemNS, "firecracker-runtime"); err != nil {
		return err
	}
	if err := p.waitForFirecrackerNodesReady(ctx, rc); err != nil {
		return err
	}
	if poolLow := prof.Stack.FastSandbox.Runtime.OCI.PoolLow; poolLow > 0 {
		if err := p.waitForUblkdPoolWarm(ctx, rc, systemNS, poolLow); err != nil {
			return err
		}
	}
	return nil
}

func (p *OverlayBDProvisioner) waitForFirecrackerNodesReady(ctx context.Context, rc *resolvedClients) error {
	waitCtx, cancel := context.WithTimeout(ctx, p.readyTimeout())
	defer cancel()

	ticker := time.NewTicker(p.pollInterval())
	defer ticker.Stop()

	var lastErr error
	for {
		nodeList, err := rc.kube.CoreV1().Nodes().List(waitCtx, metav1.ListOptions{})
		if err != nil {
			if ctx.Err() == nil && isTransientPollError(err) {
				lastErr = err
				rc.logger.Warn("transient error listing nodes for FirecrackerReady check; retrying", "error", err)
			} else {
				return fmt.Errorf("list nodes for FirecrackerReady check: %w", err)
			}
		} else {
			lastErr = nil
			readyCount := 0
			for _, n := range nodeList.Items {
				if n.Labels[firecrackerNodeLabelKey] == "true" && hasFirecrackerReadyCondition(&n) {
					readyCount++
				}
			}
			if readyCount > 0 {
				return nil
			}
		}

		select {
		case <-waitCtx.Done():
			if lastErr != nil {
				return fmt.Errorf("timed out waiting for nodes with label %s=true and condition %s=True (last error: %v): %w",
					firecrackerNodeLabelKey, firecrackerReadyCondition, lastErr, waitCtx.Err())
			}
			return fmt.Errorf("timed out waiting for nodes with label %s=true and condition %s=True: %w",
				firecrackerNodeLabelKey, firecrackerReadyCondition, waitCtx.Err())
		case <-ticker.C:
		}
	}
}

func hasFirecrackerReadyCondition(node *corev1.Node) bool {
	for _, cond := range node.Status.Conditions {
		if cond.Type == firecrackerReadyCondition && cond.Status == corev1.ConditionTrue {
			return true
		}
	}
	return false
}

type ublkdPoolStatus struct {
	Idle   int `json:"idle"`
	Active int `json:"active"`
	Hits   int `json:"hits"`
	Misses int `json:"misses"`
}

func (p *OverlayBDProvisioner) waitForUblkdPoolWarm(ctx context.Context, rc *resolvedClients, systemNS string, poolLow int) error {
	if rc.execer == nil {
		return fmt.Errorf("cannot verify overlaybd-ublkd /v1/pool readiness: pod execer is nil")
	}

	waitCtx, cancel := context.WithTimeout(ctx, p.readyTimeout())
	defer cancel()

	ticker := time.NewTicker(p.pollInterval())
	defer ticker.Stop()

	probeCmd := []string{"sh", "-ec", fmt.Sprintf("curl -fsS --max-time 2 --unix-socket %s http://localhost/v1/pool", defaultUblkdSocketPath)}

	var lastErr error
	for {
		pods, err := rc.kube.CoreV1().Pods(systemNS).List(waitCtx, metav1.ListOptions{
			LabelSelector: "app=fast-sandbox,component=firecracker-runtime",
		})
		if err != nil {
			if ctx.Err() == nil && isTransientPollError(err) {
				lastErr = err
				rc.logger.Warn("transient error listing firecracker-runtime pods; retrying", "namespace", systemNS, "error", err)
			} else {
				return fmt.Errorf("list firecracker-runtime pods: %w", err)
			}
		} else {
			lastErr = nil
			if len(pods.Items) > 0 {
				allWarm := true
				for _, pod := range pods.Items {
					if pod.Status.Phase != corev1.PodRunning || !isPodReady(&pod) {
						allWarm = false
						break
					}
					stdout, _, execErr := rc.execer.Exec(waitCtx, systemNS, pod.Name, "overlaybd-ublkd", probeCmd)
					if execErr != nil {
						allWarm = false
						break
					}
					var st ublkdPoolStatus
					if err := json.Unmarshal([]byte(strings.TrimSpace(stdout)), &st); err != nil || st.Idle < poolLow {
						allWarm = false
						break
					}
				}
				if allWarm {
					return nil
				}
			}
		}

		select {
		case <-waitCtx.Done():
			if lastErr != nil {
				return fmt.Errorf("timed out waiting for overlaybd-ublkd /v1/pool idle >= %d across firecracker-runtime pods (last error: %v): %w", poolLow, lastErr, waitCtx.Err())
			}
			return fmt.Errorf("timed out waiting for overlaybd-ublkd /v1/pool idle >= %d across firecracker-runtime pods: %w", poolLow, waitCtx.Err())
		case <-ticker.C:
		}
	}
}
