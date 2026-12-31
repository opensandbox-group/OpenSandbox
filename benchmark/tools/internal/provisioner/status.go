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
	"slices"
	"strconv"
	"strings"
	"time"

	opensandbox "github.com/alibaba/OpenSandbox/sdks/sandbox/go"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/collector"
	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
)

const (
	checkPass    = "pass"
	checkFail    = "fail"
	checkSkipped = "skipped"

	fastletPodSelector = "app=sandbox-fastlet"
)

// ContainerImage names one container image and, once the pod is running, the digest the
// kubelet actually pulled (the container status imageID).
type ContainerImage struct {
	Name    string `json:"name"`
	Image   string `json:"image"`
	ImageID string `json:"image_id,omitempty"`
}

// WorkloadStatus reports one Deployment or DaemonSet of the benchmark stack.
type WorkloadStatus struct {
	Kind       string           `json:"kind"`
	Namespace  string           `json:"namespace"`
	Name       string           `json:"name"`
	Ready      int32            `json:"ready"`
	Desired    int32            `json:"desired"`
	Status     string           `json:"status"` // ready | not_ready | missing | error
	Containers []ContainerImage `json:"containers,omitempty"`
	Error      string           `json:"error,omitempty"`
}

// HelmReleaseStatus reports the Helm release that owns the OpenSandbox stack.
type HelmReleaseStatus struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Status    string `json:"status"` // Helm release status, or not_found / unknown
	// Revision is the release revision (`version` in `helm status -o json`, an integer).
	Revision     int    `json:"revision"`
	AppVersion   string `json:"app_version,omitempty"`
	LastDeployed string `json:"last_deployed,omitempty"`
	Error        string `json:"error,omitempty"`
	// Warnings carries what Helm printed to stderr while the command still succeeded.
	Warnings []string `json:"warnings,omitempty"`
}

// TemplateStatus reports the golden OverlayBD template benchmark sandboxes are created from.
type TemplateStatus struct {
	Source      string `json:"source"` // server | crd
	ID          string `json:"id"`
	Phase       string `json:"phase"`
	Image       string `json:"image,omitempty"`
	ManifestRef string `json:"manifest_ref,omitempty"`
}

// PoolStatus reports the ResourceAware SandboxPool and its Ready fastlet pods.
type PoolStatus struct {
	Name          string           `json:"name"`
	Exists        bool             `json:"exists"`
	ReadyFastlets int              `json:"ready_fastlets"`
	MinFastlets   int              `json:"min_fastlets"`
	Containers    []ContainerImage `json:"containers,omitempty"`
}

// StackStatus is the read-only snapshot of the benchmark stack behind `env status`.
type StackStatus struct {
	Ready bool `json:"ready"`
	// FailedChecks lists every Checks entry set to "fail", sorted; Ready is len(FailedChecks) == 0.
	FailedChecks      []string           `json:"failed_checks"`
	Namespaces        map[string]string  `json:"namespaces"` // name -> present | missing
	HelmRelease       *HelmReleaseStatus `json:"helm_release"`
	Deployments       []WorkloadStatus   `json:"deployments"`
	DaemonSets        []WorkloadStatus   `json:"daemonsets"`
	SupportInfra      []WorkloadStatus   `json:"support_infra"`
	Template          *TemplateStatus    `json:"template"`
	Pool              *PoolStatus        `json:"pool"`
	RunnerRBAC        map[string]bool    `json:"runner_rbac"` // serviceaccount | clusterrole | clusterrolebinding
	IsolatedNodes     []string           `json:"isolated_nodes"`
	ResidualSandboxes *int               `json:"residual_sandboxes"` // null when the Sandbox CRs could not be listed
	Checks            map[string]string  `json:"checks"`             // name -> pass | fail | skipped
	Warnings          []string           `json:"warnings"`
}

// Status inspects the benchmark stack without changing anything. A probe that cannot
// answer degrades to a "fail" check or a warning; only lookups that prevent any
// meaningful verdict (namespaces, nodes, runner RBAC) return an error.
func (p *OverlayBDProvisioner) Status(ctx context.Context, prof *profile.BenchmarkProfile, opts Options) (*StackStatus, error) {
	if prof == nil {
		return nil, fmt.Errorf("benchmark profile must not be nil")
	}
	rc, err := p.resolveClients(opts)
	if err != nil {
		return nil, err
	}
	return p.status(ctx, rc, prof, opts, nil)
}

// status is Status with the clients resolved once. helm, when non-nil, is reused instead
// of running `helm status` again so WaitReady does not spawn a process on every poll.
func (p *OverlayBDProvisioner) status(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile, opts Options, helm *HelmReleaseStatus) (*StackStatus, error) {
	systemNS, resourceNS, benchNS := resolveNamespaces(prof)
	st := &StackStatus{
		FailedChecks:  []string{},
		Namespaces:    map[string]string{},
		Deployments:   []WorkloadStatus{},
		DaemonSets:    []WorkloadStatus{},
		SupportInfra:  []WorkloadStatus{},
		RunnerRBAC:    map[string]bool{},
		IsolatedNodes: []string{},
		Checks:        map[string]string{},
		Warnings:      []string{},
	}

	for _, ns := range uniqueStrings(systemNS, resourceNS, benchNS) {
		_, err := rc.kube.CoreV1().Namespaces().Get(ctx, ns, metav1.GetOptions{})
		switch {
		case err == nil:
			st.Namespaces[ns] = "present"
			st.Checks["namespace:"+ns] = checkPass
		case apierrors.IsNotFound(err):
			st.Namespaces[ns] = "missing"
			st.Checks["namespace:"+ns] = checkFail
		default:
			return nil, fmt.Errorf("get namespace %q: %w", ns, err)
		}
	}

	if helm == nil {
		helm = p.helmReleaseStatus(ctx, rc, opts, systemNS)
	}
	st.HelmRelease = helm
	st.Warnings = append(st.Warnings, helm.Warnings...)
	st.Checks["helm"] = boolCheck(st.HelmRelease.Status == "deployed")

	for _, name := range []string{"opensandbox-server", "opensandbox-ingress-gateway", "fast-sandbox-controller"} {
		ws := p.deploymentStatus(ctx, rc, systemNS, name)
		st.Deployments = append(st.Deployments, ws)
		st.Checks["deployment:"+name] = boolCheck(ws.Status == "ready")
	}
	ds := p.daemonSetStatus(ctx, rc, systemNS, "firecracker-runtime")
	st.DaemonSets = append(st.DaemonSets, ds)
	st.Checks["daemonset:firecracker-runtime"] = boolCheck(ds.Status == "ready")

	if prof.Environment.Registry.EphemeralInCluster {
		ws := p.deploymentStatus(ctx, rc, benchNS, ephemeralRegistryName)
		st.SupportInfra = append(st.SupportInfra, ws)
		st.Checks["support:registry"] = boolCheck(ws.Status == "ready")
	} else {
		st.Checks["support:registry"] = checkSkipped
	}
	if prof.Environment.Redis.Enabled {
		ws := p.deploymentStatus(ctx, rc, benchNS, ephemeralRedisName)
		st.SupportInfra = append(st.SupportInfra, ws)
		st.Checks["support:redis"] = boolCheck(ws.Status == "ready")
	} else {
		st.Checks["support:redis"] = checkSkipped
	}
	if prof.Environment.Tracing.InCluster {
		for _, name := range []string{otelCollectorName, otelJaegerName} {
			ws := p.deploymentStatus(ctx, rc, otelObsNamespace, name)
			st.SupportInfra = append(st.SupportInfra, ws)
			st.Checks["support:"+name] = boolCheck(ws.Status == "ready")
		}
	} else {
		st.Checks["support:otel"] = checkSkipped
	}

	st.Template = p.templateStatus(ctx, rc, prof, systemNS, resourceNS)
	st.Checks["template"] = boolCheck(st.Template != nil && st.Template.Phase == string(opensandbox.TemplatePhaseSucceeded))

	st.Pool = p.poolStatus(ctx, rc, prof, resourceNS)
	st.Checks["pool"] = boolCheck(st.Pool.Exists && st.Pool.ReadyFastlets >= st.Pool.MinFastlets)

	rbac := []struct {
		key string
		get func() error
	}{
		{"serviceaccount", func() error {
			_, err := rc.kube.CoreV1().ServiceAccounts(benchNS).Get(ctx, runnerServiceAccountName, metav1.GetOptions{})
			return err
		}},
		{"clusterrole", func() error {
			_, err := rc.kube.RbacV1().ClusterRoles().Get(ctx, runnerClusterRoleName, metav1.GetOptions{})
			return err
		}},
		{"clusterrolebinding", func() error {
			_, err := rc.kube.RbacV1().ClusterRoleBindings().Get(ctx, runnerClusterRoleName, metav1.GetOptions{})
			return err
		}},
	}
	rbacReady := true
	for _, r := range rbac {
		err := r.get()
		switch {
		case err == nil:
			st.RunnerRBAC[r.key] = true
		case apierrors.IsNotFound(err):
			st.RunnerRBAC[r.key] = false
			rbacReady = false
		default:
			return nil, fmt.Errorf("get runner %s: %w", r.key, err)
		}
	}
	st.Checks["runner-rbac"] = boolCheck(rbacReady)

	nodes, err := rc.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list nodes: %w", err)
	}
	for i := range nodes.Items {
		if hasIsolationTaint(&nodes.Items[i]) {
			st.IsolatedNodes = append(st.IsolatedNodes, nodes.Items[i].Name)
		}
	}
	if len(st.IsolatedNodes) > 0 {
		st.Warnings = append(st.Warnings, fmt.Sprintf(
			"nodes %s still carry the %s taint; cross-node placement is not deterministic until `worker node restore` or `env down` removes it",
			strings.Join(st.IsolatedNodes, ", "), collector.IsolationTaintKey))
	}

	if rc.dyn != nil {
		list, err := rc.dyn.Resource(sandboxGVR).Namespace(resourceNS).List(ctx, metav1.ListOptions{})
		if err != nil {
			st.Warnings = append(st.Warnings, fmt.Sprintf("list Sandbox CRs in %q: %v", resourceNS, err))
		} else {
			residual := len(list.Items)
			st.ResidualSandboxes = &residual
		}
	}

	for name, status := range st.Checks {
		if status == checkFail {
			st.FailedChecks = append(st.FailedChecks, name)
		}
	}
	slices.Sort(st.FailedChecks)
	st.Ready = len(st.FailedChecks) == 0
	return st, nil
}

// WaitReady polls Status until the stack is ready or timeout elapses. On timeout it still
// returns a status document: the last one observed, or — when not a single probe finished
// inside the timeout — one taken afterwards under an independent bounded context, so the
// caller can always report what was wrong instead of a bare "deadline exceeded".
func (p *OverlayBDProvisioner) WaitReady(ctx context.Context, prof *profile.BenchmarkProfile, opts Options, timeout time.Duration) (*StackStatus, error) {
	if prof == nil {
		return nil, fmt.Errorf("benchmark profile must not be nil")
	}
	rc, err := p.resolveClients(opts)
	if err != nil {
		return nil, err
	}
	systemNS, _, _ := resolveNamespaces(prof)
	var (
		last  *StackStatus
		helm  *HelmReleaseStatus
		polls int
	)
	err = p.pollUntil(ctx, rc, timeout, "benchmark stack to become ready", func(ctx context.Context) (bool, error) {
		polls++
		// `helm status` is a process spawn. Query it on the first poll and then every ~30 s
		// (15 polls at the default interval) instead of on every 2 s poll.
		if helm == nil || polls%15 == 0 {
			helm = p.helmReleaseStatus(ctx, rc, opts, systemNS)
		}
		st, err := p.status(ctx, rc, prof, opts, helm)
		if err != nil {
			return false, err
		}
		last = st
		return st.Ready, nil
	})
	if err != nil && last == nil && ctx.Err() == nil {
		finalCtx, cancel := context.WithTimeout(context.Background(), finalStatusProbeTimeout)
		defer cancel()
		if helm == nil {
			helm = p.helmReleaseStatus(finalCtx, rc, opts, systemNS)
		}
		if st, stErr := p.status(finalCtx, rc, prof, opts, helm); stErr == nil {
			last = st
		}
	}
	return last, err
}

// finalStatusProbeTimeout bounds the one extra Status taken after a --wait timeout that
// produced no document at all.
const finalStatusProbeTimeout = 30 * time.Second

func boolCheck(ok bool) string {
	if ok {
		return checkPass
	}
	return checkFail
}

func hasIsolationTaint(node *corev1.Node) bool {
	return slices.ContainsFunc(node.Spec.Taints, func(t corev1.Taint) bool {
		return t.Key == collector.IsolationTaintKey
	})
}

func (p *OverlayBDProvisioner) deploymentStatus(ctx context.Context, rc *resolvedClients, namespace, name string) WorkloadStatus {
	ws := WorkloadStatus{Kind: "Deployment", Namespace: namespace, Name: name, Status: "missing"}
	dep, err := rc.kube.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ws
	}
	if err != nil {
		ws.Status, ws.Error = "error", err.Error()
		return ws
	}
	ws.Desired = 1
	if dep.Spec.Replicas != nil {
		ws.Desired = *dep.Spec.Replicas
	}
	ws.Ready = dep.Status.ReadyReplicas
	for _, c := range dep.Spec.Template.Spec.Containers {
		ws.Containers = append(ws.Containers, ContainerImage{Name: c.Name, Image: c.Image})
	}
	p.annotateImageIDs(ctx, rc, namespace, dep.Spec.Selector, ws.Containers)
	if dep.Status.ReadyReplicas >= ws.Desired && dep.Status.AvailableReplicas >= ws.Desired {
		ws.Status = "ready"
	} else {
		ws.Status = "not_ready"
	}
	return ws
}

func (p *OverlayBDProvisioner) daemonSetStatus(ctx context.Context, rc *resolvedClients, namespace, name string) WorkloadStatus {
	ws := WorkloadStatus{Kind: "DaemonSet", Namespace: namespace, Name: name, Status: "missing"}
	ds, err := rc.kube.AppsV1().DaemonSets(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return ws
	}
	if err != nil {
		ws.Status, ws.Error = "error", err.Error()
		return ws
	}
	ws.Desired = ds.Status.DesiredNumberScheduled
	ws.Ready = ds.Status.NumberReady
	for _, c := range ds.Spec.Template.Spec.Containers {
		ws.Containers = append(ws.Containers, ContainerImage{Name: c.Name, Image: c.Image})
	}
	p.annotateImageIDs(ctx, rc, namespace, ds.Spec.Selector, ws.Containers)
	if ds.Status.DesiredNumberScheduled > 0 && ds.Status.NumberReady >= ds.Status.DesiredNumberScheduled {
		ws.Status = "ready"
	} else {
		ws.Status = "not_ready"
	}
	return ws
}

// annotateImageIDs fills ImageID from the first pod matching selector that reports
// container statuses, so the status shows the digests actually running in the cluster.
func (p *OverlayBDProvisioner) annotateImageIDs(ctx context.Context, rc *resolvedClients, namespace string, selector *metav1.LabelSelector, containers []ContainerImage) {
	sel, err := metav1.LabelSelectorAsSelector(selector)
	if err != nil || sel.Empty() {
		return
	}
	pods, err := rc.kube.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{LabelSelector: sel.String()})
	if err != nil {
		return
	}
	for i := range pods.Items {
		statuses := pods.Items[i].Status.ContainerStatuses
		if len(statuses) == 0 {
			continue
		}
		for j := range containers {
			for _, cs := range statuses {
				if cs.Name == containers[j].Name {
					containers[j].ImageID = cs.ImageID
				}
			}
		}
		return
	}
}

func (p *OverlayBDProvisioner) helmReleaseStatus(ctx context.Context, rc *resolvedClients, opts Options, namespace string) *HelmReleaseStatus {
	hs := &HelmReleaseStatus{Name: p.helmReleaseName(), Namespace: namespace, Status: "unknown"}
	args := []string{"status", hs.Name, "--namespace", namespace, "--output", "json"}
	if opts.Kubeconfig != "" {
		args = append(args, "--kubeconfig", opts.Kubeconfig)
	}
	if opts.KubeContext != "" {
		args = append(args, "--kube-context", opts.KubeContext)
	}
	stdout, stderr, err := rc.cmd.Run(ctx, "helm", args...)
	if err != nil {
		// `helm status` exits non-zero both when the release is absent and when Helm itself cannot run.
		detail := strings.TrimSpace(strings.TrimSpace(string(stderr)) + "\n" + strings.TrimSpace(string(stdout)))
		if strings.Contains(strings.ToLower(detail), "not found") {
			hs.Status = "not_found"
		}
		hs.Error = detail
		return hs
	}
	// Helm writes warnings (e.g. a group-readable kubeconfig) to stderr; they do not
	// affect the release, so surface them as warnings instead of letting them corrupt the JSON.
	if warning := strings.TrimSpace(string(stderr)); warning != "" {
		hs.Warnings = []string{"helm status stderr: " + warning}
	}
	parsed, err := ParseHelmStatus(stdout)
	if err != nil {
		hs.Error = err.Error()
		return hs
	}
	hs.Name, hs.Status, hs.Revision = parsed.Name, parsed.Status, parsed.Revision
	hs.AppVersion, hs.LastDeployed = parsed.AppVersion, parsed.LastDeployed
	return hs
}

// ParseHelmStatus decodes the stdout of `helm status -o json` (Helm 3). Helm emits the
// release revision as the integer `version`; json.Number also tolerates a quoted one.
func ParseHelmStatus(stdout []byte) (HelmReleaseStatus, error) {
	var parsed struct {
		Name       string      `json:"name"`
		Version    json.Number `json:"version"`
		AppVersion string      `json:"app_version"`
		Info       struct {
			Status       string `json:"status"`
			LastDeployed string `json:"last_deployed"`
		} `json:"info"`
	}
	if err := json.Unmarshal(stdout, &parsed); err != nil {
		return HelmReleaseStatus{}, fmt.Errorf("parse `helm status` stdout: %w", err)
	}
	hs := HelmReleaseStatus{
		Name:         parsed.Name,
		Status:       parsed.Info.Status,
		AppVersion:   parsed.AppVersion,
		LastDeployed: parsed.Info.LastDeployed,
	}
	if rev, err := strconv.Atoi(parsed.Version.String()); err == nil {
		hs.Revision = rev
	}
	return hs, nil
}

// templateStatus prefers the opensandbox-server catalog (the source `env up` uses) and
// falls back to the SandboxTemplate CR when the catalog is unreachable.
func (p *OverlayBDProvisioner) templateStatus(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile, systemNS, resourceNS string) *TemplateStatus {
	if tplClient := rc.templateCatalogClient(systemNS); tplClient != nil {
		resp, err := tplClient.ListTemplates(ctx, opensandbox.ListTemplatesOptions{PageSize: 200})
		if err == nil {
			if tpl := pickMatchingCatalogTemplate(resp.Items, prof.Stack.Template.BaseImage, desiredTemplateDiskGiB(prof)); tpl != nil {
				return &TemplateStatus{
					Source:      "server",
					ID:          tpl.TemplateID,
					Phase:       string(tpl.Status.Phase),
					Image:       tpl.Image,
					ManifestRef: tpl.Status.ManifestRef,
				}
			}
			return nil
		}
	}
	if rc.dyn == nil {
		return nil
	}
	obj, err := rc.dyn.Resource(sandboxTemplateGVR).Namespace(resourceNS).Get(ctx, defaultTemplateName, metav1.GetOptions{})
	if err != nil {
		return nil
	}
	phase, _, _ := unstructured.NestedString(obj.Object, "status", "phase")
	manifestRef, _, _ := unstructured.NestedString(obj.Object, "status", "manifestRef")
	image, _, _ := unstructured.NestedString(obj.Object, "spec", "image")
	return &TemplateStatus{Source: "crd", ID: defaultTemplateName, Phase: phase, Image: image, ManifestRef: manifestRef}
}

func (p *OverlayBDProvisioner) poolStatus(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile, resourceNS string) *PoolStatus {
	pool := &PoolStatus{Name: defaultPoolName, MinFastlets: prof.Stack.FastSandbox.Pool.MinFastlets}
	if rc.dyn != nil {
		if _, err := rc.dyn.Resource(sandboxPoolGVR).Namespace(resourceNS).Get(ctx, defaultPoolName, metav1.GetOptions{}); err == nil {
			pool.Exists = true
		}
	}
	pods, err := rc.kube.CoreV1().Pods(resourceNS).List(ctx, metav1.ListOptions{LabelSelector: fastletPodSelector})
	if err != nil {
		return pool
	}
	egressEnabled := prof.Stack.FastSandbox.Pool.EgressEnabled
	for i := range pods.Items {
		pod := &pods.Items[i]
		if !isFastletReady(pod, egressEnabled) {
			continue
		}
		pool.ReadyFastlets++
		if len(pool.Containers) == 0 {
			pool.Containers = podContainerImages(pod)
		}
	}
	return pool
}

func podContainerImages(pod *corev1.Pod) []ContainerImage {
	out := make([]ContainerImage, 0, len(pod.Spec.Containers))
	for _, c := range pod.Spec.Containers {
		ci := ContainerImage{Name: c.Name, Image: c.Image}
		for _, cs := range pod.Status.ContainerStatuses {
			if cs.Name == c.Name {
				ci.ImageID = cs.ImageID
			}
		}
		out = append(out, ci)
	}
	return out
}
