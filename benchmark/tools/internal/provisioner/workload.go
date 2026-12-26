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
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/report"
)

const leakAuditContainerName = "audit"

var errTemplateEndpointUnsupported = errors.New("opensandbox-server does not expose /v1/templates")

func (p *OverlayBDProvisioner) ensureControllerNetworkCIDR(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile, systemNS string) error {
	if rc == nil || rc.kube == nil || prof == nil {
		return nil
	}
	cidr := strings.TrimSpace(prof.Stack.FastSandbox.Pool.NetworkCIDR)
	if cidr == "" {
		cidr = profile.DefaultPoolNetworkCIDR
	}
	dep, err := rc.kube.AppsV1().Deployments(systemNS).Get(ctx, "fast-sandbox-controller", metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get Deployment %s/fast-sandbox-controller for FAST_SANDBOX_NETWORK_CIDR: %w", systemNS, err)
	}
	if len(dep.Spec.Template.Spec.Containers) == 0 {
		return fmt.Errorf("Deployment %s/fast-sandbox-controller has no containers", systemNS)
	}
	c := &dep.Spec.Template.Spec.Containers[0]
	updated := false
	for i := range c.Env {
		if c.Env[i].Name == "FAST_SANDBOX_NETWORK_CIDR" {
			if c.Env[i].Value == cidr {
				return nil
			}
			c.Env[i].Value = cidr
			updated = true
			break
		}
	}
	if !updated {
		c.Env = append(c.Env, corev1.EnvVar{
			Name:  "FAST_SANDBOX_NETWORK_CIDR",
			Value: cidr,
		})
	}
	if _, err := rc.kube.AppsV1().Deployments(systemNS).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("set FAST_SANDBOX_NETWORK_CIDR=%s on %s/fast-sandbox-controller: %w", cidr, systemNS, err)
	}
	return nil
}

// ensureFastSandboxOTelEnv reconciles OTLP tracing env vars on fast-sandbox-controller
// and firecracker-runtime (whose Helm subcharts do not expose arbitrary container env
// overrides): upserts managed OTEL_* keys when tracing is enabled and strips them when
// tracing is disabled so switching to an OTel-OFF baseline leaves zero residual exporters.
func (p *OverlayBDProvisioner) ensureFastSandboxOTelEnv(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile, systemNS string) error {
	if rc == nil || rc.kube == nil {
		return nil
	}

	var ctrlUpdates, runtimeUpdates [][2]string
	if tracingEnabled(prof) {
		ctrlUpdates = otelFastSandboxEnvPairs(prof, "fast-sandbox-controller")
		runtimeUpdates = otelFastSandboxEnvPairs(prof, "firecracker-runtime")
	}
	if err := reconcileDeploymentContainerEnv(ctx, rc, systemNS, "fast-sandbox-controller", "manager", ctrlUpdates, managedFastSandboxOTelEnvKeys); err != nil {
		return err
	}
	return reconcileDaemonSetContainerEnv(ctx, rc, systemNS, "firecracker-runtime", "firecracker-agent", runtimeUpdates, managedFastSandboxOTelEnvKeys)
}

func reconcileEnvVars(env []corev1.EnvVar, updates [][2]string, managedKeys []string) ([]corev1.EnvVar, bool) {
	desired := make(map[string]string, len(updates))
	for _, kv := range updates {
		desired[kv[0]] = kv[1]
	}
	managed := make(map[string]struct{}, len(managedKeys))
	for _, k := range managedKeys {
		managed[k] = struct{}{}
	}

	changed := false
	filtered := make([]corev1.EnvVar, 0, len(env)+len(updates))
	for _, item := range env {
		if _, isManaged := managed[item.Name]; isManaged {
			if _, keep := desired[item.Name]; !keep {
				changed = true
				continue
			}
		}
		filtered = append(filtered, item)
	}

	for _, kv := range updates {
		found := false
		for i := range filtered {
			if filtered[i].Name == kv[0] {
				found = true
				if filtered[i].Value != kv[1] || filtered[i].ValueFrom != nil {
					filtered[i].Value = kv[1]
					filtered[i].ValueFrom = nil
					changed = true
				}
				break
			}
		}
		if !found {
			filtered = append(filtered, corev1.EnvVar{Name: kv[0], Value: kv[1]})
			changed = true
		}
	}
	return filtered, changed
}

func reconcileDeploymentContainerEnv(ctx context.Context, rc *resolvedClients, ns, depName, containerName string, updates [][2]string, managedKeys []string) error {
	dep, err := rc.kube.AppsV1().Deployments(ns).Get(ctx, depName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get Deployment %s/%s for OTel env: %w", ns, depName, err)
	}
	idx := -1
	for i := range dep.Spec.Template.Spec.Containers {
		if dep.Spec.Template.Spec.Containers[i].Name == containerName {
			idx = i
			break
		}
	}
	if idx < 0 {
		if len(dep.Spec.Template.Spec.Containers) == 0 {
			return fmt.Errorf("Deployment %s/%s has no containers", ns, depName)
		}
		idx = 0
	}
	newEnv, changed := reconcileEnvVars(dep.Spec.Template.Spec.Containers[idx].Env, updates, managedKeys)
	if !changed {
		return nil
	}
	dep.Spec.Template.Spec.Containers[idx].Env = newEnv
	if _, err := rc.kube.AppsV1().Deployments(ns).Update(ctx, dep, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update Deployment %s/%s with OTel env: %w", ns, depName, err)
	}
	return nil
}

func reconcileDaemonSetContainerEnv(ctx context.Context, rc *resolvedClients, ns, dsName, containerName string, updates [][2]string, managedKeys []string) error {
	ds, err := rc.kube.AppsV1().DaemonSets(ns).Get(ctx, dsName, metav1.GetOptions{})
	if err != nil {
		return fmt.Errorf("get DaemonSet %s/%s for OTel env: %w", ns, dsName, err)
	}
	idx := -1
	for i := range ds.Spec.Template.Spec.Containers {
		if ds.Spec.Template.Spec.Containers[i].Name == containerName {
			idx = i
			break
		}
	}
	if idx < 0 {
		return fmt.Errorf("DaemonSet %s/%s has no container %q", ns, dsName, containerName)
	}
	newEnv, changed := reconcileEnvVars(ds.Spec.Template.Spec.Containers[idx].Env, updates, managedKeys)
	if !changed {
		return nil
	}
	ds.Spec.Template.Spec.Containers[idx].Env = newEnv
	if _, err := rc.kube.AppsV1().DaemonSets(ns).Update(ctx, ds, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update DaemonSet %s/%s with OTel env: %w", ns, dsName, err)
	}
	return nil
}

func (p *OverlayBDProvisioner) ensureGoldenTemplate(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile, systemNS, resourceNS, benchNS string) error {
	if prof.Stack.FastSandbox.Pool.EgressEnabled {
		if err := p.ensureEgressMitmCASeedSecret(ctx, rc.kube, resourceNS); err != nil {
			return err
		}
	}
	if tplClient := rc.templateCatalogClient(systemNS); tplClient != nil {
		err := p.ensureGoldenTemplateViaServer(ctx, rc, tplClient, prof, benchNS)
		if err == nil {
			return nil
		}
		if !errors.Is(err, errTemplateEndpointUnsupported) {
			return err
		}
		rc.logger.Info("opensandbox-server does not expose /v1/templates; falling back to direct SandboxTemplate CR")
	}

	if rc.dyn == nil {
		return fmt.Errorf("dynamic client is required to manage SandboxTemplate CRs")
	}

	tmpl := buildGoldenTemplateCR(prof, resourceNS, benchNS)
	res := rc.dyn.Resource(sandboxTemplateGVR).Namespace(resourceNS)
	if err := upsertUnstructured(ctx, res, tmpl); err != nil {
		return fmt.Errorf("apply SandboxTemplate %s/%s: %w", resourceNS, defaultTemplateName, err)
	}
	return p.waitForSandboxTemplateReady(ctx, rc, res, resourceNS, defaultTemplateName)
}

func isUnsupportedTemplateAPIError(err error) bool {
	var apiErr *opensandbox.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	switch apiErr.StatusCode {
	case http.StatusNotFound, http.StatusMethodNotAllowed, http.StatusNotImplemented:
		return true
	default:
		return false
	}
}

func (p *OverlayBDProvisioner) ensureGoldenTemplateViaServer(
	ctx context.Context,
	rc *resolvedClients,
	tplClient TemplateCatalogClient,
	prof *profile.BenchmarkProfile,
	benchNS string,
) error {
	listResp, err := p.listServerTemplatesWithRetry(ctx, rc, tplClient)
	if err != nil {
		if isUnsupportedTemplateAPIError(err) {
			return errTemplateEndpointUnsupported
		}
		return fmt.Errorf("list server templates: %w", err)
	}

	if existing := pickMatchingCatalogTemplate(listResp.Items, prof.Stack.Template.BaseImage, desiredTemplateDiskGiB(prof)); existing != nil {
		switch existing.Status.Phase {
		case opensandbox.TemplatePhaseSucceeded:
			if !strings.HasPrefix(existing.Status.ManifestRef, "oci://") {
				return fmt.Errorf("server template %q succeeded with non-OCI manifestRef %q (expected oci:// prefix)", existing.TemplateID, existing.Status.ManifestRef)
			}
			rc.logger.Info("reusing existing Succeeded golden OverlayBD template from server catalog",
				"templateId", existing.TemplateID, "manifestRef", existing.Status.ManifestRef)
			return nil
		case opensandbox.TemplatePhasePending, opensandbox.TemplatePhaseBuilding:
			rc.logger.Info("waiting for in-flight golden OverlayBD template in server catalog",
				"templateId", existing.TemplateID, "phase", existing.Status.Phase)
			return p.waitForServerTemplateReady(ctx, rc, tplClient, existing.TemplateID)
		}
	}

	tpl := prof.Stack.Template
	vcpus := tpl.VCPUs
	if vcpus <= 0 {
		vcpus = 1
	}
	memMiB := tpl.MemoryMiB
	if memMiB <= 0 {
		memMiB = 2048
	}
	diskGiB := tpl.DiskGiB
	if diskGiB <= 0 {
		diskGiB = prof.Stack.FastSandbox.Runtime.OverlayBD.PoolSizeGB
	}
	if diskGiB <= 0 {
		diskGiB = 2
	}
	publishTarget := strings.TrimSpace(tpl.Publish)
	if publishTarget == "" {
		publishTarget = fmt.Sprintf("oci://%s/opensandbox/templates", ephemeralRegistryHost(benchNS))
	}

	req := opensandbox.CreateTemplateRequest{
		Image:   tpl.BaseImage,
		Publish: publishTarget,
		Format:  opensandbox.TemplateFormatOverlayBD,
		ResourceLimits: opensandbox.ResourceLimits{
			"cpu":    strconv.Itoa(vcpus),
			"memory": fmt.Sprintf("%dMi", memMiB),
			"disk":   fmt.Sprintf("%dGi", diskGiB),
		},
		Metadata: map[string]string{
			managedByLabelKey:     managedByLabelValue,
			goldenTemplateRoleKey: goldenTemplateRoleValue,
		},
	}

	rc.logger.Info("creating golden OverlayBD template via opensandbox-server /v1/templates",
		"image", req.Image, "publish", req.Publish)
	created, err := tplClient.CreateTemplate(ctx, req)
	if err != nil {
		if isUnsupportedTemplateAPIError(err) {
			return errTemplateEndpointUnsupported
		}
		return fmt.Errorf("create server template: %w", err)
	}
	if created.Status.Phase == opensandbox.TemplatePhaseSucceeded {
		if !strings.HasPrefix(created.Status.ManifestRef, "oci://") {
			return fmt.Errorf("server template %q succeeded with non-OCI manifestRef %q (expected oci:// prefix)", created.TemplateID, created.Status.ManifestRef)
		}
		rc.logger.Info("golden OverlayBD template ready in server catalog",
			"templateId", created.TemplateID, "manifestRef", created.Status.ManifestRef)
		return nil
	}
	return p.waitForServerTemplateReady(ctx, rc, tplClient, created.TemplateID)
}

func (p *OverlayBDProvisioner) listServerTemplatesWithRetry(
	ctx context.Context,
	rc *resolvedClients,
	tplClient TemplateCatalogClient,
) (*opensandbox.ListTemplatesResponse, error) {
	var resp *opensandbox.ListTemplatesResponse
	err := p.pollUntil(ctx, rc, p.readyTimeout(), "server template catalog", func(ctx context.Context) (bool, error) {
		got, err := tplClient.ListTemplates(ctx, opensandbox.ListTemplatesOptions{PageSize: 200})
		if err != nil {
			return false, err
		}
		resp = got
		return true, nil
	})
	return resp, err
}

func (p *OverlayBDProvisioner) waitForServerTemplateReady(
	ctx context.Context,
	rc *resolvedClients,
	tplClient TemplateCatalogClient,
	templateID string,
) error {
	return p.pollUntil(ctx, rc, p.readyTimeout(), fmt.Sprintf("server template %q to succeed", templateID), func(ctx context.Context) (bool, error) {
		info, err := tplClient.GetTemplate(ctx, templateID)
		if err != nil {
			return false, fmt.Errorf("poll server template %q: %w", templateID, err)
		}
		switch info.Status.Phase {
		case opensandbox.TemplatePhaseSucceeded:
			if !strings.HasPrefix(info.Status.ManifestRef, "oci://") {
				return false, fmt.Errorf("server template %q succeeded with non-OCI manifestRef %q (expected oci:// prefix)", templateID, info.Status.ManifestRef)
			}
			rc.logger.Info("golden OverlayBD template ready in server catalog",
				"templateId", templateID, "manifestRef", info.Status.ManifestRef)
			return true, nil
		case opensandbox.TemplatePhaseFailed:
			return false, fmt.Errorf("server template %q build failed: %s", templateID, info.Status.Message)
		}
		return false, nil
	})
}

func desiredTemplateDiskGiB(prof *profile.BenchmarkProfile) int {
	if prof == nil {
		return 0
	}
	if prof.Stack.Template.DiskGiB > 0 {
		return prof.Stack.Template.DiskGiB
	}
	return prof.Stack.FastSandbox.Runtime.OverlayBD.PoolSizeGB
}

// pickMatchingCatalogTemplate selects an existing OverlayBD template matching baseImage
// (and diskGiB when wantDiskGiB > 0).
// Preference order: Succeeded golden -> Succeeded bench-managed -> Succeeded matching image ->
// Pending/Building golden -> Pending/Building bench-managed -> Pending/Building matching image.
func pickMatchingCatalogTemplate(items []opensandbox.TemplateInfo, baseImage string, wantDiskGiB int) *opensandbox.TemplateInfo {
	var best *opensandbox.TemplateInfo
	bestRank := 0
	for i := range items {
		tpl := &items[i]
		if tpl.TemplateID == "" || tpl.Format != opensandbox.TemplateFormatOverlayBD {
			continue
		}
		if baseImage != "" && tpl.Image != baseImage {
			continue
		}
		if !profile.TemplateDiskMatches(tpl.ResourceLimits["disk"], wantDiskGiB) {
			continue
		}
		isGolden := tpl.Metadata[goldenTemplateRoleKey] == goldenTemplateRoleValue
		isBench := tpl.Metadata[managedByLabelKey] == managedByLabelValue
		var rank int
		switch tpl.Status.Phase {
		case opensandbox.TemplatePhaseSucceeded:
			switch {
			case isGolden:
				rank = 6
			case isBench:
				rank = 5
			default:
				rank = 4
			}
		case opensandbox.TemplatePhasePending, opensandbox.TemplatePhaseBuilding:
			switch {
			case isGolden:
				rank = 3
			case isBench:
				rank = 2
			default:
				rank = 1
			}
		default:
			continue
		}
		if rank > bestRank {
			bestRank = rank
			best = tpl
		}
	}
	return best
}

func (p *OverlayBDProvisioner) waitForSandboxTemplateReady(
	ctx context.Context,
	rc *resolvedClients,
	res unstructuredClient,
	resourceNS, templateName string,
) error {
	return p.pollUntil(ctx, rc, p.readyTimeout(), fmt.Sprintf("SandboxTemplate %s/%s to succeed", resourceNS, templateName), func(ctx context.Context) (bool, error) {
		obj, err := res.Get(ctx, templateName, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("poll SandboxTemplate %s/%s: %w", resourceNS, templateName, err)
		}
		phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
		manifestRef, _, _ := unstructured.NestedString(obj.Object, "status", "manifestRef")
		switch phase {
		case "Succeeded":
			if !strings.HasPrefix(manifestRef, "oci://") {
				return false, fmt.Errorf("SandboxTemplate %s/%s succeeded with non-OCI manifestRef %q (expected oci:// prefix)", resourceNS, templateName, manifestRef)
			}
			rc.logger.Info("golden OverlayBD SandboxTemplate ready", "template", templateName, "manifestRef", manifestRef)
			return true, nil
		case "Failed":
			return false, fmt.Errorf("SandboxTemplate %s/%s build failed", resourceNS, templateName)
		}
		return false, nil
	})
}

func buildGoldenTemplateCR(prof *profile.BenchmarkProfile, resourceNS, benchNS string) *unstructured.Unstructured {
	tpl := prof.Stack.Template
	vcpus := tpl.VCPUs
	if vcpus <= 0 {
		vcpus = 1
	}
	memMiB := tpl.MemoryMiB
	if memMiB <= 0 {
		memMiB = 2048
	}
	diskGiB := tpl.DiskGiB
	if diskGiB <= 0 {
		diskGiB = prof.Stack.FastSandbox.Runtime.OverlayBD.PoolSizeGB
	}

	publishTarget := strings.TrimSpace(tpl.Publish)
	if publishTarget == "" {
		publishTarget = fmt.Sprintf("oci://%s/opensandbox/templates", ephemeralRegistryHost(benchNS))
	}
	publishSecret := strings.TrimSpace(tpl.PublishSecretRef)
	if publishSecret == "" {
		publishSecret = ociPublishSecretName
	}

	spec := map[string]any{
		"image":  tpl.BaseImage,
		"kernel": "vmlinux.bin",
		"machine": map[string]any{
			"vcpu":   strconv.Itoa(vcpus),
			"memory": fmt.Sprintf("%dMi", memMiB),
		},
		"output": map[string]any{
			"format":     "overlaybd",
			"rootfsSize": fmt.Sprintf("%dGi", diskGiB),
			"publish":    publishTarget,
			"publishSecretRef": map[string]any{
				"name": publishSecret,
			},
		},
		"readiness": map[string]any{
			"warmupSeconds": int64(60),
		},
	}
	if prof.Stack.FastSandbox.Pool.EgressEnabled {
		spec["egressMitmCertificate"] = map[string]any{
			"secretRef": map[string]any{
				"name": egressMitmCASeedSecretName,
			},
			"key": egressMitmCASeedCertKey,
		}
	}
	execdImg := strings.TrimSpace(tpl.ExecdImage)
	if execdImg == "" {
		execdImg = defaultExecdImage
	}
	spec["execd"] = applyImageMirror(prof, execdImg)

	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "sandbox.fast.io/v1alpha2",
			"kind":       "SandboxTemplate",
			"metadata": map[string]any{
				"name":      defaultTemplateName,
				"namespace": resourceNS,
				"labels": map[string]any{
					managedByLabelKey:     managedByLabelValue,
					goldenTemplateRoleKey: goldenTemplateRoleValue,
				},
			},
			"spec": spec,
		},
	}
}

func (p *OverlayBDProvisioner) ensureResourceAwarePool(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile, resourceNS string, extraPullSecrets []string) error {
	if rc.dyn == nil {
		return fmt.Errorf("dynamic client is required to manage SandboxPool CRs")
	}
	if prof.Stack.FastSandbox.Pool.EgressEnabled {
		if err := p.ensureEgressMitmCASeedSecret(ctx, rc.kube, resourceNS); err != nil {
			return err
		}
	}

	poolCR := buildResourceAwarePoolCRWithPullSecrets(prof, resourceNS, extraPullSecrets)
	res := rc.dyn.Resource(sandboxPoolGVR).Namespace(resourceNS)
	if err := upsertUnstructured(ctx, res, poolCR); err != nil {
		return fmt.Errorf("apply SandboxPool %s/%s: %w", resourceNS, defaultPoolName, err)
	}

	var desiredGen int64
	if appliedPool, err := res.Get(ctx, defaultPoolName, metav1.GetOptions{}); err == nil && appliedPool != nil {
		desiredGen = appliedPool.GetGeneration()
	}

	return p.waitForSandboxPoolReady(ctx, rc, resourceNS, prof.Stack.FastSandbox.Pool.MinFastlets, prof.Stack.FastSandbox.Pool.EgressEnabled, desiredGen)
}

func (p *OverlayBDProvisioner) waitForSandboxPoolReady(
	ctx context.Context,
	rc *resolvedClients,
	resourceNS string,
	minFastlets int,
	egressEnabled bool,
	desiredGen int64,
) error {
	return p.pollUntil(ctx, rc, p.readyTimeout(), fmt.Sprintf("%d Ready fastlet pods (egress=%v, gen=%d) in %q", minFastlets, egressEnabled, desiredGen, resourceNS), func(ctx context.Context) (bool, error) {
		curPool, err := rc.dyn.Resource(sandboxPoolGVR).Namespace(resourceNS).Get(ctx, defaultPoolName, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("get SandboxPool %s/%s: %w", resourceNS, defaultPoolName, err)
		}
		if desiredGen > 0 {
			if curPool.GetGeneration() < desiredGen {
				return false, nil
			}
			if obsGen, ok, _ := unstructured.NestedInt64(curPool.Object, "status", "observedGeneration"); ok && obsGen < desiredGen {
				return false, nil
			}
			if conds, ok, _ := unstructured.NestedSlice(curPool.Object, "status", "conditions"); ok {
				for _, raw := range conds {
					c, ok := raw.(map[string]any)
					if !ok || c["type"] != "RuntimeReady" {
						continue
					}
					if cGen, ok, _ := unstructured.NestedInt64(c, "observedGeneration"); ok && cGen < desiredGen {
						return false, nil
					}
					if status, _ := c["status"].(string); !strings.EqualFold(status, "True") {
						return false, nil
					}
				}
			}
		}
		if phase, ok, _ := unstructured.NestedString(curPool.Object, "status", "upgrade", "phase"); ok && phase != "" && !strings.EqualFold(phase, "Completed") {
			return false, nil
		}

		pods, err := rc.kube.CoreV1().Pods(resourceNS).List(ctx, metav1.ListOptions{
			LabelSelector: fastletPodSelector,
		})
		if err != nil {
			return false, fmt.Errorf("list fastlet pods in %q: %w", resourceNS, err)
		}
		readyFastlets := 0
		for i := range pods.Items {
			if pods.Items[i].DeletionTimestamp == nil && isFastletReady(&pods.Items[i], egressEnabled) {
				readyFastlets++
			}
		}
		if readyFastlets >= minFastlets {
			rc.logger.Info("ResourceAware SandboxPool ready", "pool", defaultPoolName, "readyFastlets", readyFastlets, "egressEnabled", egressEnabled, "generation", curPool.GetGeneration())
			return true, nil
		}
		return false, nil
	})
}

func buildResourceAwarePoolCR(prof *profile.BenchmarkProfile, resourceNS string) *unstructured.Unstructured {
	return buildResourceAwarePoolCRWithPullSecrets(prof, resourceNS, nil)
}

func buildResourceAwarePoolCRWithPullSecrets(prof *profile.BenchmarkProfile, resourceNS string, extraPullSecrets []string) *unstructured.Unstructured {
	pool := prof.Stack.FastSandbox.Pool
	tpl := prof.Stack.Template

	vcpus := tpl.VCPUs
	if vcpus <= 0 {
		vcpus = 1
	}
	memMiB := tpl.MemoryMiB
	if memMiB <= 0 {
		memMiB = 2048
	}
	cpuRatio := pool.OvercommitRatio.CPU
	if cpuRatio < 1 {
		cpuRatio = 1
	}
	memRatio := pool.OvercommitRatio.Memory
	if memRatio < 1 {
		memRatio = 1
	}

	fastletEnv := []any{
		map[string]any{"name": "FAST_SANDBOX_RUNTIME_AGENT_SOCKET", "value": "/run/fast-sandbox/firecracker/runtime.sock"},
		map[string]any{"name": "FAST_SANDBOX_OCI_ENABLED", "value": "true"},
	}
	if strings.TrimSpace(pool.SpillDir) != "" {
		fastletEnv = append(fastletEnv, map[string]any{
			"name":  "FAST_SANDBOX_SNAPSHOT_SPILL_DIR",
			"value": pool.SpillDir,
		})
	}
	if pool.BlobCacheMaxBytes > 0 {
		fastletEnv = append(fastletEnv, map[string]any{
			"name":  "FAST_SANDBOX_OCI_BLOB_CACHE_SIZE_BYTES",
			"value": strconv.FormatInt(pool.BlobCacheMaxBytes, 10),
		})
	}
	if pool.SoftMemoryReclaim {
		fastletEnv = append(fastletEnv, map[string]any{
			"name":  "FAST_SANDBOX_EXPERIMENTAL_SOFT_MEMORY_RECLAIM",
			"value": "true",
		})
	}
	if tracingEnabled(prof) {
		// fastlet-proxy inherits OTEL_* (except OTEL_SERVICE_NAME) from the fastlet container.
		fastletEnv = append(fastletEnv, otelFastSandboxEnvMaps(prof, "fast-sandbox-fastlet")...)
	}

	fastletMounts := []any{
		map[string]any{"name": "agent-socket", "mountPath": "/run/fast-sandbox/firecracker"},
		map[string]any{"name": "oci-tools", "mountPath": "/opt/fast-sandbox/oci", "readOnly": true},
		map[string]any{"name": "oci-socket", "mountPath": "/run/fast-sandbox/overlaybd"},
		map[string]any{"name": "host-dev", "mountPath": "/dev"},
	}
	spillDir := strings.TrimSpace(pool.SpillDir)
	if spillDir != "" {
		fastletMounts = append(fastletMounts, map[string]any{
			"name":      "snapshot-spill",
			"mountPath": spillDir,
		})
	}

	fastletImage := strings.TrimSpace(pool.FastletImage)
	if fastletImage == "" {
		fastletImage = defaultFSBFastletImage
	}
	fastletImage = applyImageMirror(prof, fastletImage)

	containers := []any{
		map[string]any{
			"name":            "fastlet",
			"image":           fastletImage,
			"imagePullPolicy": "IfNotPresent",
			"env":             fastletEnv,
			"volumeMounts":    fastletMounts,
		},
	}

	volumes := []any{
		map[string]any{
			"name": "agent-socket",
			"hostPath": map[string]any{
				"path": "/run/fast-sandbox/firecracker",
				"type": "DirectoryOrCreate",
			},
		},
		map[string]any{
			"name": "oci-tools",
			"hostPath": map[string]any{
				"path": "/opt/fast-sandbox/oci",
				"type": "DirectoryOrCreate",
			},
		},
		map[string]any{
			"name": "oci-socket",
			"hostPath": map[string]any{
				"path": "/run/fast-sandbox/overlaybd",
				"type": "DirectoryOrCreate",
			},
		},
		map[string]any{
			"name": "host-dev",
			"hostPath": map[string]any{
				"path": "/dev",
				"type": "Directory",
			},
		},
	}
	if spillDir != "" {
		// Back spillDir with a tmpfs EmptyDir so Firecracker snapshot spills do not hit
		// Kubernetes's default 64MiB /dev/shm cap and fall back to disk staging.
		volumes = append(volumes, map[string]any{
			"name": "snapshot-spill",
			"emptyDir": map[string]any{
				"medium":    "Memory",
				"sizeLimit": "32Gi",
			},
		})
	}

	poolMode := strings.TrimSpace(pool.Mode)
	if poolMode == "" {
		poolMode = profile.PoolModeResourceAware
	}
	sandboxResources := map[string]any{
		"mode":   poolMode,
		"cpu":    strconv.Itoa(vcpus),
		"memory": fmt.Sprintf("%dMi", memMiB),
		"pids":   int64(256),
	}
	if poolMode == profile.PoolModeResourceAware {
		sandboxResources["overcommitRatio"] = map[string]any{
			"cpu":    strconv.FormatFloat(cpuRatio, 'f', -1, 64),
			"memory": strconv.FormatFloat(memRatio, 'f', -1, 64),
		}
	}

	maxSandboxesPerPod := pool.MaxSandboxesPerPod
	if maxSandboxesPerPod <= 0 {
		maxSandboxesPerPod = profile.DefaultMaxSandboxesPerPod
	}

	spec := map[string]any{
		"runtime":            "firecracker",
		"maxSandboxesPerPod": int64(maxSandboxesPerPod),
		"capacity": map[string]any{
			"poolMin":   int64(pool.MinFastlets),
			"poolMax":   int64(pool.MaxFastlets),
			"bufferMin": int64(0),
			"bufferMax": int64(0),
		},
		"sandboxResources": sandboxResources,
	}

	if pool.EgressEnabled {
		egressImage := strings.TrimSpace(pool.EgressImage)
		if egressImage == "" {
			egressImage = defaultEgressImage
		}
		egressImage = applyImageMirror(prof, egressImage)
		egressEnv := []any{
			map[string]any{"name": "OPENSANDBOX_EGRESS_PROFILE", "value": "fast-sandbox"},
			map[string]any{"name": "OPENSANDBOX_EGRESS_MODE", "value": "dns+nft"},
			map[string]any{"name": "OPENSANDBOX_EGRESS_VAULT_DIR", "value": "/var/lib/opensandbox-egress/vault"},
			map[string]any{"name": "OPENSANDBOX_EGRESS_POLICY_DIR", "value": "/var/lib/opensandbox-egress/policy"},
			map[string]any{"name": "OPENSANDBOX_EGRESS_MITMPROXY_TRANSPARENT", "value": "true"},
			map[string]any{"name": "OPENSANDBOX_EGRESS_MITM_CA_SEED_DIR", "value": egressMitmCASeedMountPath},
		}
		if tracingEnabled(prof) {
			egressEnv = append(egressEnv, otelGoComponentEnvMaps(prof)...)
		}
		containers = append(containers, map[string]any{
			"name":            "egress",
			"image":           egressImage,
			"imagePullPolicy": "IfNotPresent",
			"env":             egressEnv,
			"volumeMounts": []any{
				map[string]any{"name": "egress-vault", "mountPath": "/var/lib/opensandbox-egress"},
				map[string]any{"name": "firecracker-state", "mountPath": defaultStateRoot},
				map[string]any{"name": "mitm-ca-seed", "mountPath": egressMitmCASeedMountPath, "readOnly": true},
			},
			"securityContext": map[string]any{
				"capabilities": map[string]any{
					"add": []any{"NET_ADMIN", "NET_RAW"},
				},
			},
			"resources": buildContainerResources(pool.EgressResources, "2", "4Gi", "8", "16Gi"),
		})
		volumes = append(volumes,
			map[string]any{
				"name":     "egress-vault",
				"emptyDir": map[string]any{},
			},
			map[string]any{
				"name": "mitm-ca-seed",
				"secret": map[string]any{
					"secretName": egressMitmCASeedSecretName,
				},
			},
		)
		spec["infraComponents"] = []any{
			map[string]any{
				"name":     "egress",
				"delivery": "host-process",
				"process": map[string]any{
					"command": []any{"/bin/egress"},
					"healthCheck": map[string]any{
						"tcpConnect":     map[string]any{},
						"timeoutSeconds": int64(10),
					},
				},
				"endpoint": map[string]any{
					"protocol": "HTTP",
					"port":     int64(18080),
				},
			},
		}
		spec["actionHandlers"] = []any{
			map[string]any{
				"name":           "egress",
				"targetHTTPPort": int64(18080),
				"hooks":          []any{"sandbox.runtime-ready", "sandbox.data-plane-ready"},
			},
		}
	}
	if pool.RuntimeInitEnabled {
		handlers, _ := spec["actionHandlers"].([]any)
		handlers = append(handlers, map[string]any{
			"name":  "runtime-init",
			"hooks": []any{"sandbox.data-plane-ready"},
			"exec": map[string]any{
				"timeoutSeconds": int64(15),
				"maxRetries":     int64(10),
				"command": []any{
					"/usr/bin/curl",
					"-sS",
					"--fail-with-body",
					"--max-time",
					"10",
					"-X",
					"POST",
					"-H",
					"Content-Type: application/json",
					"--data-binary",
					"@-",
					"http://{{.Attachment.Network.IP}}:44772/internal/init",
				},
			},
		})
		spec["actionHandlers"] = handlers
	}

	fastletTemplateSpec := map[string]any{
		"containers": containers,
		"volumes":    volumes,
		"nodeSelector": map[string]any{
			firecrackerNodeLabelKey: "true",
		},
	}
	if pool.PodAntiAffinity == nil || *pool.PodAntiAffinity {
		fastletTemplateSpec["affinity"] = map[string]any{
			"podAntiAffinity": map[string]any{
				"requiredDuringSchedulingIgnoredDuringExecution": []any{
					map[string]any{
						"labelSelector": map[string]any{
							"matchLabels": map[string]any{"app": "sandbox-fastlet"},
						},
						"topologyKey": "kubernetes.io/hostname",
					},
				},
			},
		}
	}
	mergedPullSecrets := make([]string, 0, len(pool.ImagePullSecrets)+len(extraPullSecrets))
	for _, s := range pool.ImagePullSecrets {
		if name := strings.TrimSpace(s); name != "" {
			mergedPullSecrets = append(mergedPullSecrets, name)
		}
	}
	for _, s := range extraPullSecrets {
		if name := strings.TrimSpace(s); name != "" {
			mergedPullSecrets = append(mergedPullSecrets, name)
		}
	}
	mergedPullSecrets = uniqueStrings(mergedPullSecrets...)
	if len(mergedPullSecrets) > 0 {
		pullSecrets := make([]any, 0, len(mergedPullSecrets))
		for _, name := range mergedPullSecrets {
			pullSecrets = append(pullSecrets, map[string]any{"name": name})
		}
		fastletTemplateSpec["imagePullSecrets"] = pullSecrets
	}

	spec["fastletTemplate"] = map[string]any{
		"spec": fastletTemplateSpec,
	}

	return &unstructured.Unstructured{
		Object: map[string]any{
			"apiVersion": "sandbox.fast.io/v1alpha2",
			"kind":       "SandboxPool",
			"metadata": map[string]any{
				"name":      defaultPoolName,
				"namespace": resourceNS,
				"labels": map[string]any{
					managedByLabelKey: managedByLabelValue,
				},
			},
			"spec": spec,
		},
	}
}

func buildContainerResources(res *profile.ContainerResourcesSpec, defReqCPU, defReqMem, defLimCPU, defLimMem string) map[string]any {
	reqCPU, reqMem, limCPU, limMem := defReqCPU, defReqMem, defLimCPU, defLimMem
	if res != nil {
		if v := strings.TrimSpace(res.Requests.CPU); v != "" {
			reqCPU = v
		}
		if v := strings.TrimSpace(res.Requests.Memory); v != "" {
			reqMem = v
		}
		if v := strings.TrimSpace(res.Limits.CPU); v != "" {
			limCPU = v
		}
		if v := strings.TrimSpace(res.Limits.Memory); v != "" {
			limMem = v
		}
	}
	return map[string]any{
		"requests": map[string]any{"cpu": reqCPU, "memory": reqMem},
		"limits":   map[string]any{"cpu": limCPU, "memory": limMem},
	}
}

type unstructuredClient interface {
	Get(ctx context.Context, name string, opts metav1.GetOptions, subresources ...string) (*unstructured.Unstructured, error)
	Create(ctx context.Context, obj *unstructured.Unstructured, opts metav1.CreateOptions, subresources ...string) (*unstructured.Unstructured, error)
	Update(ctx context.Context, obj *unstructured.Unstructured, opts metav1.UpdateOptions, subresources ...string) (*unstructured.Unstructured, error)
}

func upsertUnstructured(ctx context.Context, res unstructuredClient, obj *unstructured.Unstructured) error {
	existing, err := res.Get(ctx, obj.GetName(), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		_, err = res.Create(ctx, obj, metav1.CreateOptions{})
		return err
	}
	if err != nil {
		return err
	}
	obj.SetResourceVersion(existing.GetResourceVersion())
	_, err = res.Update(ctx, obj, metav1.UpdateOptions{})
	return err
}

func deleteAllCRs(ctx context.Context, rc *resolvedClients, gvr schema.GroupVersionResource, namespace string) error {
	res := rc.dyn.Resource(gvr).Namespace(namespace)
	list, err := res.List(ctx, metav1.ListOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return nil
		}
		return err
	}
	for _, item := range list.Items {
		if err := res.Delete(ctx, item.GetName(), metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
			return fmt.Errorf("delete %s %s/%s: %w", gvr.Resource, namespace, item.GetName(), err)
		}
	}
	return nil
}

func (p *OverlayBDProvisioner) deleteBenchResources(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile, systemNS, resourceNS, benchNS string, warn warningSink) {
	ignoreNotFound := func(err error, what string) {
		if err != nil && !apierrors.IsNotFound(err) {
			warn("deleting %s: %v", what, err)
		}
	}

	for _, ns := range uniqueStrings(systemNS, resourceNS) {
		ignoreNotFound(rc.kube.CoreV1().ConfigMaps(ns).Delete(ctx, fastSandboxLoggingConfigMapName, metav1.DeleteOptions{}), ns+"/configmap/"+fastSandboxLoggingConfigMapName)
	}
	ignoreNotFound(rc.kube.CoreV1().ConfigMaps(resourceNS).Delete(ctx, fastSandboxRegistryConfigMapName, metav1.DeleteOptions{}), resourceNS+"/configmap/"+fastSandboxRegistryConfigMapName)
	ignoreNotFound(rc.kube.CoreV1().Secrets(systemNS).Delete(ctx, secureAccessSecretName, metav1.DeleteOptions{}), systemNS+"/secret/"+secureAccessSecretName)
	ignoreNotFound(rc.kube.CoreV1().Secrets(resourceNS).Delete(ctx, egressMitmCASeedSecretName, metav1.DeleteOptions{}), resourceNS+"/secret/"+egressMitmCASeedSecretName)

	// Ephemeral registry + Redis in benchNS.
	ignoreNotFound(rc.kube.AppsV1().Deployments(benchNS).Delete(ctx, ephemeralRegistryName, metav1.DeleteOptions{}), "deployment/"+ephemeralRegistryName)
	ignoreNotFound(rc.kube.CoreV1().Services(benchNS).Delete(ctx, ephemeralRegistryName, metav1.DeleteOptions{}), "service/"+ephemeralRegistryName)
	ignoreNotFound(rc.kube.CoreV1().PersistentVolumeClaims(benchNS).Delete(ctx, ephemeralRegistryName+"-data", metav1.DeleteOptions{}), "pvc/"+ephemeralRegistryName+"-data")
	ignoreNotFound(rc.kube.CoreV1().Secrets(benchNS).Delete(ctx, ephemeralRegistryTLSSecret, metav1.DeleteOptions{}), "secret/"+ephemeralRegistryTLSSecret)

	ignoreNotFound(rc.kube.AppsV1().Deployments(benchNS).Delete(ctx, ephemeralRedisName, metav1.DeleteOptions{}), "deployment/"+ephemeralRedisName)
	ignoreNotFound(rc.kube.CoreV1().Services(benchNS).Delete(ctx, ephemeralRedisName, metav1.DeleteOptions{}), "service/"+ephemeralRedisName)

	// Ephemeral OTel Collector + Jaeger stack in opensandbox-bench-obs.
	ignoreNotFound(rc.kube.AppsV1().Deployments(otelObsNamespace).Delete(ctx, otelCollectorName, metav1.DeleteOptions{}), otelObsNamespace+"/deployment/"+otelCollectorName)
	ignoreNotFound(rc.kube.CoreV1().Services(otelObsNamespace).Delete(ctx, otelCollectorName, metav1.DeleteOptions{}), otelObsNamespace+"/service/"+otelCollectorName)
	ignoreNotFound(rc.kube.CoreV1().ConfigMaps(otelObsNamespace).Delete(ctx, otelCollectorConfigMapName, metav1.DeleteOptions{}), otelObsNamespace+"/configmap/"+otelCollectorConfigMapName)
	ignoreNotFound(rc.kube.AppsV1().Deployments(otelObsNamespace).Delete(ctx, otelJaegerName, metav1.DeleteOptions{}), otelObsNamespace+"/deployment/"+otelJaegerName)
	ignoreNotFound(rc.kube.CoreV1().Services(otelObsNamespace).Delete(ctx, otelJaegerName, metav1.DeleteOptions{}), otelObsNamespace+"/service/"+otelJaegerName)
	ignoreNotFound(rc.kube.CoreV1().Namespaces().Delete(ctx, otelObsNamespace, metav1.DeleteOptions{}), "namespace/"+otelObsNamespace)

	// Distributed CA and registry secrets.
	for _, ns := range uniqueStrings(benchNS, systemNS, resourceNS) {
		ignoreNotFound(rc.kube.CoreV1().Secrets(ns).Delete(ctx, ephemeralRegistryCASecret, metav1.DeleteOptions{}), "secret/"+ns+"/"+ephemeralRegistryCASecret)
	}
	ignoreNotFound(rc.kube.CoreV1().Secrets(systemNS).Delete(ctx, agentRegistrySecretName, metav1.DeleteOptions{}), "secret/"+systemNS+"/"+agentRegistrySecretName)
	publishSecret := resolvedPublishSecretName(prof)
	regHost := ephemeralRegistryHost(benchNS)
	for _, ns := range uniqueStrings(resourceNS, systemNS) {
		for _, secName := range uniqueStrings(publishSecret, ociPublishSecretName) {
			p.cleanupEphemeralPublishSecret(ctx, rc, ns, secName, regHost)
		}
	}

	// Runner RBAC & ServiceAccount.
	ignoreNotFound(rc.kube.RbacV1().RoleBindings(systemNS).Delete(ctx, runnerSystemRoleName, metav1.DeleteOptions{}), "rolebinding/"+systemNS+"/"+runnerSystemRoleName)
	ignoreNotFound(rc.kube.RbacV1().Roles(systemNS).Delete(ctx, runnerSystemRoleName, metav1.DeleteOptions{}), "role/"+systemNS+"/"+runnerSystemRoleName)
	ignoreNotFound(rc.kube.RbacV1().RoleBindings(benchNS).Delete(ctx, runnerBenchRoleName, metav1.DeleteOptions{}), "rolebinding/"+benchNS+"/"+runnerBenchRoleName)
	ignoreNotFound(rc.kube.RbacV1().Roles(benchNS).Delete(ctx, runnerBenchRoleName, metav1.DeleteOptions{}), "role/"+benchNS+"/"+runnerBenchRoleName)
	ignoreNotFound(rc.kube.RbacV1().ClusterRoleBindings().Delete(ctx, runnerClusterRoleName, metav1.DeleteOptions{}), "clusterrolebinding/"+runnerClusterRoleName)
	ignoreNotFound(rc.kube.RbacV1().ClusterRoles().Delete(ctx, runnerClusterRoleName, metav1.DeleteOptions{}), "clusterrole/"+runnerClusterRoleName)
	ignoreNotFound(rc.kube.CoreV1().ServiceAccounts(benchNS).Delete(ctx, runnerServiceAccountName, metav1.DeleteOptions{}), "serviceaccount/"+runnerServiceAccountName)
}

func (p *OverlayBDProvisioner) cleanupEphemeralPublishSecret(ctx context.Context, rc *resolvedClients, namespace, secretName, regHost string) {
	sec, err := rc.kube.CoreV1().Secrets(namespace).Get(ctx, secretName, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			rc.logger.Warn("teardown secret lookup warning", "resource", "secret/"+namespace+"/"+secretName, "error", err)
		}
		return
	}
	updatedCfg, hasRemaining, stripErr := stripRegistryFromDockerConfigJSON(sec.Data[corev1.DockerConfigJsonKey], regHost)
	if stripErr == nil && hasRemaining {
		updated := sec.DeepCopy()
		updated.Data[corev1.DockerConfigJsonKey] = updatedCfg
		if _, err := rc.kube.CoreV1().Secrets(namespace).Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
			rc.logger.Warn("teardown secret update warning", "resource", "secret/"+namespace+"/"+secretName, "error", err)
		}
		return
	}
	if err := rc.kube.CoreV1().Secrets(namespace).Delete(ctx, secretName, metav1.DeleteOptions{}); err != nil && !apierrors.IsNotFound(err) {
		rc.logger.Warn("teardown resource deletion warning", "resource", "secret/"+namespace+"/"+secretName, "error", err)
	}
}

func (p *OverlayBDProvisioner) runPostTeardownLeakAudit(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile, resourceNS, benchNS string) (*report.LeakAudit, error) {
	audit := &report.LeakAudit{Passed: true}

	if rc.dyn != nil {
		if list, err := rc.dyn.Resource(sandboxGVR).Namespace(resourceNS).List(ctx, metav1.ListOptions{}); err == nil {
			audit.ResidualSandboxCRs = len(list.Items)
		}
		if list, err := rc.dyn.Resource(sandboxSnapshotGVR).Namespace(resourceNS).List(ctx, metav1.ListOptions{}); err == nil {
			audit.ResidualSnapshotCRs = len(list.Items)
		}
	}

	if err := ensureNamespace(ctx, rc.kube, benchNS); err == nil {
		nodeList, err := rc.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
		if err == nil {
			probeImage := resolveProbeImage(prof)
			minHeadroom := -1.0
			for _, node := range selectCandidateNodes(nodeList.Items) {
				nodeRes, err := p.runNodeLeakAuditProbe(ctx, rc, benchNS, node.Name, probeImage, defaultStateRoot)
				if err != nil {
					audit.Failures = append(audit.Failures, fmt.Sprintf("node %q leak audit probe failed: %v", node.Name, err))
					continue
				}
				audit.OrphanedUblkDevices += nodeRes.orphanedUblk
				audit.LeakedFirecrackerPIDs += nodeRes.leakedFirecrackerPIDs
				audit.HostOOMKills += nodeRes.hostOOMKills
				if minHeadroom < 0 || nodeRes.stateRootFreeGiB < minHeadroom {
					minHeadroom = nodeRes.stateRootFreeGiB
				}
			}
			if minHeadroom >= 0 {
				audit.StateRootFreeHeadroomG = minHeadroom
			}
		}
	}

	if audit.ResidualSandboxCRs > 0 {
		audit.Failures = append(audit.Failures, fmt.Sprintf("%d residual Sandbox CR(s) remain in %s", audit.ResidualSandboxCRs, resourceNS))
	}
	if audit.ResidualSnapshotCRs > 0 {
		audit.Failures = append(audit.Failures, fmt.Sprintf("%d residual SandboxSnapshot CR(s) remain in %s", audit.ResidualSnapshotCRs, resourceNS))
	}
	if audit.OrphanedUblkDevices > 0 {
		audit.Failures = append(audit.Failures, fmt.Sprintf("%d orphaned ublk device(s) detected", audit.OrphanedUblkDevices))
	}
	if audit.LeakedFirecrackerPIDs > 0 {
		audit.Failures = append(audit.Failures, fmt.Sprintf("%d leaked firecracker PID(s) detected", audit.LeakedFirecrackerPIDs))
	}
	if audit.HostOOMKills > 0 {
		audit.Failures = append(audit.Failures, fmt.Sprintf("%d host OOM kill(s) detected", audit.HostOOMKills))
	}

	audit.Passed = len(audit.Failures) == 0
	return audit, nil
}

type nodeLeakAuditResult struct {
	orphanedUblk          int
	leakedFirecrackerPIDs int
	hostOOMKills          int
	stateRootFreeGiB      float64
}

func (p *OverlayBDProvisioner) runNodeLeakAuditProbe(
	ctx context.Context,
	rc *resolvedClients,
	namespace, nodeName, probeImage, stateRoot string,
) (*nodeLeakAuditResult, error) {
	podName := fmt.Sprintf("osb-leakaudit-%s", sanitizeDNSLabel(nodeName, 38))
	pod := buildLeakAuditPod(namespace, podName, nodeName, probeImage, stateRoot)

	_ = rc.kube.CoreV1().Pods(namespace).Delete(ctx, podName, metav1.DeleteOptions{GracePeriodSeconds: int64Ptr(0)})
	if _, err := rc.kube.CoreV1().Pods(namespace).Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		return nil, fmt.Errorf("create leak audit pod %s/%s: %w", namespace, podName, err)
	}
	defer func() {
		cleanCtx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		_ = rc.kube.CoreV1().Pods(namespace).Delete(cleanCtx, podName, metav1.DeleteOptions{GracePeriodSeconds: int64Ptr(0)})
	}()

	if err := p.waitForPodTerminal(ctx, rc, namespace, podName); err != nil {
		return nil, err
	}
	logs, err := rc.logs.ReadLogs(ctx, rc.kube, namespace, podName, leakAuditContainerName)
	if err != nil {
		return nil, err
	}
	return parseLeakAuditOutput(logs), nil
}

func buildLeakAuditPod(namespace, podName, nodeName, image, stateRoot string) *corev1.Pod {
	script := `set -u
UBLK_COUNT=$(ls -1 /host-dev/ublkc* 2>/dev/null | wc -l | tr -d ' ')
FC_PIDS=$(pgrep -x firecracker 2>/dev/null | wc -l | tr -d ' ')
OOM_KILLS=$(awk '/^oom_kill /{print $2; exit}' /host-proc/vmstat 2>/dev/null || echo 0)
FREE_KB=$(df -kP /host-stateroot 2>/dev/null | awk 'NR==2{print $4}')
echo "ORPHANED_UBLK=${UBLK_COUNT:-0}"
echo "LEAKED_FC_PIDS=${FC_PIDS:-0}"
echo "HOST_OOM_KILLS=${OOM_KILLS:-0}"
echo "STATEROOT_FREE_KB=${FREE_KB:-0}"
`
	dirType := corev1.HostPathDirectory
	dirOrCreate := corev1.HostPathDirectoryOrCreate

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name": "opensandbox-bench-leak-audit",
				managedByLabelKey:        managedByLabelValue,
			},
		},
		Spec: corev1.PodSpec{
			NodeName:      nodeName,
			RestartPolicy: corev1.RestartPolicyNever,
			HostPID:       true,
			Tolerations: []corev1.Toleration{
				{Operator: corev1.TolerationOpExists},
			},
			Containers: []corev1.Container{
				{
					Name:    leakAuditContainerName,
					Image:   image,
					Command: []string{"sh", "-c", script},
					SecurityContext: &corev1.SecurityContext{
						Privileged: boolPtr(true),
					},
					VolumeMounts: []corev1.VolumeMount{
						{Name: "host-dev", MountPath: "/host-dev", ReadOnly: true},
						{Name: "host-proc", MountPath: "/host-proc", ReadOnly: true},
						{Name: "host-stateroot", MountPath: "/host-stateroot", ReadOnly: true},
					},
				},
			},
			Volumes: []corev1.Volume{
				{Name: "host-dev", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/dev", Type: &dirType}}},
				{Name: "host-proc", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: "/proc", Type: &dirType}}},
				{Name: "host-stateroot", VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{Path: stateRoot, Type: &dirOrCreate}}},
			},
		},
	}
}

func parseLeakAuditOutput(raw string) *nodeLeakAuditResult {
	res := &nodeLeakAuditResult{}
	for _, line := range strings.Split(raw, "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		v = strings.TrimSpace(v)
		switch strings.TrimSpace(k) {
		case "ORPHANED_UBLK":
			res.orphanedUblk, _ = strconv.Atoi(v)
		case "LEAKED_FC_PIDS":
			res.leakedFirecrackerPIDs, _ = strconv.Atoi(v)
		case "HOST_OOM_KILLS":
			res.hostOOMKills, _ = strconv.Atoi(v)
		case "STATEROOT_FREE_KB":
			if kb, err := strconv.ParseFloat(v, 64); err == nil {
				res.stateRootFreeGiB = kb / (1024 * 1024)
			}
		}
	}
	return res
}
