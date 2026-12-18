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
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"net/url"
	"strconv"
	"strings"
	"time"

	appsv1 "k8s.io/api/apps/v1"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"

	"github.com/opensandbox-group/OpenSandbox/benchmark/tools/internal/profile"
)

func (p *OverlayBDProvisioner) ensureRunnerRBAC(ctx context.Context, client kubernetes.Interface, benchNS, systemNS string) error {
	labels := map[string]string{
		"app.kubernetes.io/name": runnerServiceAccountName,
		managedByLabelKey:        managedByLabelValue,
	}

	if err := upsertServiceAccount(ctx, client, &corev1.ServiceAccount{
		ObjectMeta: metav1.ObjectMeta{
			Name:      runnerServiceAccountName,
			Namespace: benchNS,
			Labels:    labels,
		},
	}); err != nil {
		return err
	}

	cr := &rbacv1.ClusterRole{
		ObjectMeta: metav1.ObjectMeta{
			Name:   runnerClusterRoleName,
			Labels: labels,
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{""},
				Resources: []string{"nodes/status", "nodes/proxy", "pods/proxy", "pods/log", "services", "endpoints", "configmaps", "namespaces"},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{""},
				Resources: []string{"nodes"},
				Verbs:     []string{"get", "list", "watch", "patch"},
			},
			{
				APIGroups: []string{""},
				Resources: []string{"pods"},
				Verbs:     []string{"get", "list", "watch", "delete"},
			},
			{
				APIGroups: []string{""},
				Resources: []string{"pods/exec"},
				Verbs:     []string{"create", "get"},
			},
			{
				APIGroups: []string{"apps"},
				Resources: []string{"deployments"},
				Verbs:     []string{"get", "list", "watch"},
			},
			{
				APIGroups: []string{"apps"},
				Resources: []string{"daemonsets"},
				Verbs:     []string{"get", "list", "watch", "patch"},
			},
			{
				APIGroups: []string{"sandbox.fast.io"},
				Resources: []string{"sandboxes", "sandboxsnapshots", "sandboxpools", "sandboxtemplates"},
				Verbs:     []string{"get", "list", "watch", "create", "update", "patch", "delete"},
			},
		},
	}
	if err := upsertClusterRole(ctx, client, cr); err != nil {
		return err
	}

	crb := &rbacv1.ClusterRoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:   runnerClusterRoleName,
			Labels: labels,
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "ClusterRole",
			Name:     runnerClusterRoleName,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      rbacv1.ServiceAccountKind,
				Name:      runnerServiceAccountName,
				Namespace: benchNS,
			},
		},
	}
	if err := upsertClusterRoleBinding(ctx, client, crb); err != nil {
		return err
	}

	// Namespaced bench-only permissions for worker egress-echo ensure|delete.
	benchRole := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      runnerBenchRoleName,
			Namespace: benchNS,
			Labels:    labels,
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{""},
				Resources: []string{"services"},
				Verbs:     []string{"get", "list", "watch", "create", "update", "patch", "delete"},
			},
			{
				APIGroups: []string{""},
				Resources: []string{"pods"},
				Verbs:     []string{"get", "patch"},
			},
		},
	}
	if err := upsertRole(ctx, client, benchRole); err != nil {
		return err
	}
	benchRB := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      runnerBenchRoleName,
			Namespace: benchNS,
			Labels:    labels,
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "Role",
			Name:     runnerBenchRoleName,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      rbacv1.ServiceAccountKind,
				Name:      runnerServiceAccountName,
				Namespace: benchNS,
			},
		},
	}
	if err := upsertRoleBinding(ctx, client, benchRB); err != nil {
		return err
	}

	// Namespaced system-only permissions for worker rollout controller (patching the
	// controller Deployment in systemNS without granting cluster-wide Deployment patch).
	if strings.TrimSpace(systemNS) == "" {
		return nil
	}
	systemRole := &rbacv1.Role{
		ObjectMeta: metav1.ObjectMeta{
			Name:      runnerSystemRoleName,
			Namespace: systemNS,
			Labels:    labels,
		},
		Rules: []rbacv1.PolicyRule{
			{
				APIGroups: []string{"apps"},
				Resources: []string{"deployments"},
				Verbs:     []string{"get", "list", "watch", "patch"},
			},
		},
	}
	if err := upsertRole(ctx, client, systemRole); err != nil {
		return err
	}
	systemRB := &rbacv1.RoleBinding{
		ObjectMeta: metav1.ObjectMeta{
			Name:      runnerSystemRoleName,
			Namespace: systemNS,
			Labels:    labels,
		},
		RoleRef: rbacv1.RoleRef{
			APIGroup: rbacv1.GroupName,
			Kind:     "Role",
			Name:     runnerSystemRoleName,
		},
		Subjects: []rbacv1.Subject{
			{
				Kind:      rbacv1.ServiceAccountKind,
				Name:      runnerServiceAccountName,
				Namespace: benchNS,
			},
		},
	}
	return upsertRoleBinding(ctx, client, systemRB)
}

// ensureFastSandboxLoggingConfig creates the optional fast-sandbox-logging ConfigMap
// with alsoStderr: true in each target namespace so fast-sandbox components (controller,
// firecracker-runtime, janitor, fastlet, fastlet-proxy, sandboxtemplate-builder) mirror
// application logs to container stderr/stdout for `kubectl logs`.
func (p *OverlayBDProvisioner) ensureFastSandboxLoggingConfig(ctx context.Context, client kubernetes.Interface, namespaces ...string) error {
	const loggingYAML = "directory: /var/log/fast-sandbox\nmaxSizeMB: 100\nmaxBackups: 10\nmaxAgeDays: 7\ncompress: true\nalsoStderr: true\n"
	labels := map[string]string{
		managedByLabelKey: managedByLabelValue,
	}
	for _, ns := range uniqueStrings(namespaces...) {
		cm := &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      fastSandboxLoggingConfigMapName,
				Namespace: ns,
				Labels:    labels,
			},
			Data: map[string]string{
				"logging.yaml": loggingYAML,
			},
		}
		if err := upsertConfigMap(ctx, client, cm); err != nil {
			return err
		}
	}
	return nil
}

// ensureSecureAccessSecret creates the OSEP-0011 route-token signing Secret shared between
// opensandbox-server and opensandbox-ingress-gateway in systemNS if it does not already exist.
func (p *OverlayBDProvisioner) ensureSecureAccessSecret(ctx context.Context, client kubernetes.Interface, systemNS string) error {
	if _, err := client.CoreV1().Secrets(systemNS).Get(ctx, secureAccessSecretName, metav1.GetOptions{}); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get secret %s/%s: %w", systemNS, secureAccessSecretName, err)
	}

	rawKey := make([]byte, 32)
	if _, err := rand.Read(rawKey); err != nil {
		return fmt.Errorf("generate secure-access key: %w", err)
	}
	keyB64 := base64.StdEncoding.EncodeToString(rawKey)

	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      secureAccessSecretName,
			Namespace: systemNS,
			Labels: map[string]string{
				managedByLabelKey: managedByLabelValue,
			},
		},
		Type: corev1.SecretTypeOpaque,
		StringData: map[string]string{
			"keys":       "a=" + keyB64,
			"active-key": "a",
		},
	}
	if _, err := client.CoreV1().Secrets(systemNS).Create(ctx, sec, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create secret %s/%s: %w", systemNS, secureAccessSecretName, err)
	}
	return nil
}

// ensureEgressMitmCASeedSecret creates a self-signed CA Secret in resourceNS
// with tls.crt + tls.key (for the egress mitm-ca-seed mount) and ca.crt
// (certificate-only entry for opensandbox-server template_mitm_ca_secret baking).
func (p *OverlayBDProvisioner) ensureEgressMitmCASeedSecret(ctx context.Context, client kubernetes.Interface, resourceNS string) error {
	if existing, err := client.CoreV1().Secrets(resourceNS).Get(ctx, egressMitmCASeedSecretName, metav1.GetOptions{}); err == nil {
		if len(existing.Data[egressMitmCASeedCertKey]) == 0 && len(existing.Data[corev1.TLSCertKey]) > 0 {
			updated := existing.DeepCopy()
			if updated.Data == nil {
				updated.Data = map[string][]byte{}
			}
			updated.Data[egressMitmCASeedCertKey] = existing.Data[corev1.TLSCertKey]
			if _, err := client.CoreV1().Secrets(resourceNS).Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
				return fmt.Errorf("update secret %s/%s with %s: %w", resourceNS, egressMitmCASeedSecretName, egressMitmCASeedCertKey, err)
			}
		}
		return nil
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get secret %s/%s: %w", resourceNS, egressMitmCASeedSecretName, err)
	}

	privKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		return fmt.Errorf("generate egress MITM CA key: %w", err)
	}
	serialLimit := new(big.Int).Lsh(big.NewInt(1), 128)
	serial, err := rand.Int(rand.Reader, serialLimit)
	if err != nil {
		return fmt.Errorf("generate egress MITM CA serial: %w", err)
	}
	now := time.Now().UTC()
	tmpl := &x509.Certificate{
		SerialNumber: serial,
		Subject: pkix.Name{
			CommonName:   egressMitmCASeedSecretName,
			Organization: []string{"OpenSandbox Benchmark"},
		},
		NotBefore:             now.Add(-5 * time.Minute),
		NotAfter:              now.Add(365 * 24 * time.Hour),
		KeyUsage:              x509.KeyUsageCertSign | x509.KeyUsageCRLSign,
		BasicConstraintsValid: true,
		IsCA:                  true,
	}
	certDER, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &privKey.PublicKey, privKey)
	if err != nil {
		return fmt.Errorf("create egress MITM CA certificate: %w", err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(privKey)
	if err != nil {
		return fmt.Errorf("marshal egress MITM CA key: %w", err)
	}
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: certDER})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER})

	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      egressMitmCASeedSecretName,
			Namespace: resourceNS,
			Labels: map[string]string{
				managedByLabelKey: managedByLabelValue,
			},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			corev1.TLSCertKey:       certPEM,
			corev1.TLSPrivateKeyKey: keyPEM,
			egressMitmCASeedCertKey: certPEM,
		},
	}
	if _, err := client.CoreV1().Secrets(resourceNS).Create(ctx, sec, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create secret %s/%s: %w", resourceNS, egressMitmCASeedSecretName, err)
	}
	return nil
}

// ensureFastSandboxRegistryConfig creates/updates the fast-sandbox-registry ConfigMap
// (registries.yaml) in resourceNS so fastlets can pull OCI templates and push/pull
// pause/resume & rootfs-only snapshots using the configured publish registry Secret.
func (p *OverlayBDProvisioner) ensureFastSandboxRegistryConfig(ctx context.Context, client kubernetes.Interface, prof *profile.BenchmarkProfile, resourceNS, benchNS string) error {
	publishTarget := strings.TrimSpace(prof.Stack.Template.Publish)
	plainHTTP := false
	if publishTarget == "" {
		if !prof.Environment.Registry.EphemeralInCluster {
			return nil
		}
		publishTarget = fmt.Sprintf("oci://%s/opensandbox/templates", ephemeralRegistryHost(benchNS))
		plainHTTP = true
	}
	raw := strings.TrimPrefix(publishTarget, "oci://")
	host, repoPath, ok := strings.Cut(raw, "/")
	if !ok || strings.TrimSpace(host) == "" {
		return fmt.Errorf("invalid OCI publish target %q: expected oci://<host>/<repo>", publishTarget)
	}
	repoPrefix, _, _ := strings.Cut(strings.TrimPrefix(repoPath, "/"), "/")
	secretName := resolvedPublishSecretName(prof)

	var b strings.Builder
	b.WriteString("registries:\n")
	fmt.Fprintf(&b, "  - host: %s\n", host)
	if repoPrefix != "" {
		fmt.Fprintf(&b, "    repositoryPrefix: %s\n", repoPrefix)
	}
	if plainHTTP {
		b.WriteString("    plainHTTP: true\n")
	}
	if secretName != "" {
		b.WriteString("    secretRef:\n")
		fmt.Fprintf(&b, "      name: %s\n", secretName)
	}

	cm := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      fastSandboxRegistryConfigMapName,
			Namespace: resourceNS,
			Labels: map[string]string{
				managedByLabelKey: managedByLabelValue,
			},
		},
		Data: map[string]string{
			"registries.yaml": b.String(),
		},
	}
	return upsertConfigMap(ctx, client, cm)
}

// ensureAgentRegistrySecretIfMissing ensures the Secret mounted by firecracker-runtime
// (fast-sandbox-agent-registry) exists in systemNS when ephemeralInCluster is false so
// firecracker-runtime pods do not hang in Init:0/1 after a prior env down.
func (p *OverlayBDProvisioner) ensureAgentRegistrySecretIfMissing(ctx context.Context, client kubernetes.Interface, systemNS string) error {
	if _, err := client.CoreV1().Secrets(systemNS).Get(ctx, agentRegistrySecretName, metav1.GetOptions{}); err == nil {
		return nil
	} else if !apierrors.IsNotFound(err) {
		return fmt.Errorf("get secret %s/%s: %w", systemNS, agentRegistrySecretName, err)
	}
	sec := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      agentRegistrySecretName,
			Namespace: systemNS,
			Labels: map[string]string{
				managedByLabelKey: managedByLabelValue,
			},
		},
		Type: corev1.SecretTypeOpaque,
		StringData: map[string]string{
			"registry.json": "{\"registries\":[]}\n",
		},
	}
	if _, err := client.CoreV1().Secrets(systemNS).Create(ctx, sec, metav1.CreateOptions{}); err != nil && !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("create secret %s/%s: %w", systemNS, agentRegistrySecretName, err)
	}
	return nil
}

func (p *OverlayBDProvisioner) prepareNodes(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile, benchNS string) error {
	nodeList, err := rc.kube.CoreV1().Nodes().List(ctx, metav1.ListOptions{})
	if err != nil {
		return fmt.Errorf("list nodes for prepare-nodes: %w", err)
	}
	candidates := selectCandidateNodes(nodeList.Items)
	if len(candidates) == 0 {
		return fmt.Errorf("prepare-nodes: no Ready candidate nodes found")
	}

	probeImage := resolveProbeImage(prof)
	for _, node := range candidates {
		jobName := fmt.Sprintf("osb-prep-%s", sanitizeDNSLabel(node.Name, 40))
		job := buildPrepareNodeJob(benchNS, jobName, node.Name, probeImage, defaultStateRoot)

		// Delete any previous job with the same name.
		prop := metav1.DeletePropagationBackground
		_ = rc.kube.BatchV1().Jobs(benchNS).Delete(ctx, jobName, metav1.DeleteOptions{PropagationPolicy: &prop})

		rc.logger.Info("launching host preparation job", "node", node.Name, "job", jobName)
		if _, err := rc.kube.BatchV1().Jobs(benchNS).Create(ctx, job, metav1.CreateOptions{}); err != nil {
			return fmt.Errorf("create prepare-nodes job %s/%s: %w", benchNS, jobName, err)
		}
		if err := p.waitForJobComplete(ctx, rc, benchNS, jobName); err != nil {
			return fmt.Errorf("prepare-nodes on %q: %w", node.Name, err)
		}
		_ = rc.kube.BatchV1().Jobs(benchNS).Delete(ctx, jobName, metav1.DeleteOptions{PropagationPolicy: &prop})
	}
	return nil
}

func buildPrepareNodeJob(namespace, jobName, nodeName, image, stateRoot string) *batchv1.Job {
	script := fmt.Sprintf(`set -eu
nsenter -t 1 -m -u -i -n -- sh -eu -c '
  if [ ! -c /dev/ublk-control ]; then
    modprobe ublk_drv
  fi
  mkdir -p %s
  SRC="%s/.osb-reflink-check-$$"
  DST="%s/.osb-reflink-check-dst-$$"
  if ! (touch "$SRC" && cp --reflink=always "$SRC" "$DST" 2>/dev/null); then
    rm -f "$SRC" "$DST"
    IMG="/var/lib/opensandbox-bench-stateroot.xfs"
    if ! mountpoint -q %s; then
      if [ ! -f "$IMG" ]; then
        truncate -s 64G "$IMG"
        mkfs.xfs -m reflink=1 "$IMG"
      fi
      mount -o loop "$IMG" %s
    fi
  else
    rm -f "$SRC" "$DST"
  fi
'
`, stateRoot, stateRoot, stateRoot, stateRoot, stateRoot)

	return &batchv1.Job{
		ObjectMeta: metav1.ObjectMeta{
			Name:      jobName,
			Namespace: namespace,
			Labels: map[string]string{
				"app.kubernetes.io/name": "opensandbox-bench-prepare-node",
				managedByLabelKey:        managedByLabelValue,
			},
		},
		Spec: batchv1.JobSpec{
			BackoffLimit: int32Ptr(0),
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: map[string]string{
						"app.kubernetes.io/name": "opensandbox-bench-prepare-node",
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
							Name:    "prepare",
							Image:   image,
							Command: []string{"sh", "-c", script},
							SecurityContext: &corev1.SecurityContext{
								Privileged: boolPtr(true),
							},
						},
					},
				},
			},
		},
	}
}

func (p *OverlayBDProvisioner) waitForJobComplete(ctx context.Context, rc *resolvedClients, namespace, jobName string) error {
	return p.pollUntil(ctx, rc, p.readyTimeout(), fmt.Sprintf("job %s/%s", namespace, jobName), func(ctx context.Context) (bool, error) {
		job, err := rc.kube.BatchV1().Jobs(namespace).Get(ctx, jobName, metav1.GetOptions{})
		if err != nil {
			return false, fmt.Errorf("poll job %s/%s: %w", namespace, jobName, err)
		}
		for _, cond := range job.Status.Conditions {
			if cond.Type == batchv1.JobComplete && cond.Status == corev1.ConditionTrue {
				return true, nil
			}
			if cond.Type == batchv1.JobFailed && cond.Status == corev1.ConditionTrue {
				return false, fmt.Errorf("job %s/%s failed: %s", namespace, jobName, cond.Message)
			}
		}
		if job.Status.Succeeded > 0 {
			return true, nil
		}
		if job.Status.Failed > 0 {
			return false, fmt.Errorf("job %s/%s failed (%d failed pods)", namespace, jobName, job.Status.Failed)
		}
		return false, nil
	})
}

func ephemeralRegistryHost(benchNS string) string {
	return fmt.Sprintf("%s.%s.svc:%d", ephemeralRegistryName, benchNS, ephemeralRegistryPort)
}

func (p *OverlayBDProvisioner) deployEphemeralRegistry(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile, systemNS, resourceNS, benchNS string) error {
	labels := map[string]string{
		"app.kubernetes.io/name": ephemeralRegistryName,
		managedByLabelKey:        managedByLabelValue,
	}

	regHost := ephemeralRegistryHost(benchNS)
	agentRegJSON, err := buildAgentRegistryJSON("http://" + regHost)
	if err != nil {
		return fmt.Errorf("marshal fast-sandbox-agent-registry payload: %w", err)
	}
	if err := upsertSecret(ctx, rc.kube, &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      agentRegistrySecretName,
			Namespace: systemNS,
			Labels:    labels,
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{
			"registry.json": agentRegJSON,
		},
	}); err != nil {
		return err
	}

	publishSecret := resolvedPublishSecretName(prof)
	if err := p.mergeEphemeralRegistryIntoPublishSecrets(ctx, rc, publishSecret, regHost, labels, uniqueStrings(resourceNS, systemNS)); err != nil {
		return err
	}

	// Storage volume: hostPath if configured, else PVC sized per profile.registry.storageSize.
	var dataVolume corev1.Volume
	if hp := strings.TrimSpace(prof.Environment.Registry.HostPath); hp != "" {
		dirOrCreate := corev1.HostPathDirectoryOrCreate
		dataVolume = corev1.Volume{
			Name: "registry-data",
			VolumeSource: corev1.VolumeSource{
				HostPath: &corev1.HostPathVolumeSource{
					Path: hp,
					Type: &dirOrCreate,
				},
			},
		}
	} else {
		storageSize := strings.TrimSpace(prof.Environment.Registry.StorageSize)
		if storageSize == "" {
			storageSize = "200Gi"
		}
		qty, err := resource.ParseQuantity(storageSize)
		if err != nil {
			return fmt.Errorf("parse registry.storageSize %q: %w", storageSize, err)
		}
		pvcName := ephemeralRegistryName + "-data"
		pvc := &corev1.PersistentVolumeClaim{
			ObjectMeta: metav1.ObjectMeta{
				Name:      pvcName,
				Namespace: benchNS,
				Labels:    labels,
			},
			Spec: corev1.PersistentVolumeClaimSpec{
				AccessModes: []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce},
				Resources: corev1.VolumeResourceRequirements{
					Requests: corev1.ResourceList{
						corev1.ResourceStorage: qty,
					},
				},
			},
		}
		if sc := strings.TrimSpace(prof.Environment.Registry.StorageClass); sc != "" {
			pvc.Spec.StorageClassName = &sc
		}
		if err := ensurePVC(ctx, rc.kube, pvc); err != nil {
			return err
		}
		dataVolume = corev1.Volume{
			Name: "registry-data",
			VolumeSource: corev1.VolumeSource{
				PersistentVolumeClaim: &corev1.PersistentVolumeClaimVolumeSource{
					ClaimName: pvcName,
				},
			},
		}
	}

	regImage := strings.TrimSpace(prof.Environment.Registry.Image)
	if regImage == "" {
		regImage = "registry:2"
	}
	regImage = applyImageMirror(prof, regImage)

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ephemeralRegistryName,
			Namespace: benchNS,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Strategy: appsv1.DeploymentStrategy{Type: appsv1.RecreateDeploymentStrategyType},
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": ephemeralRegistryName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					Affinity: nonFirecrackerNodeAffinity(),
					Containers: []corev1.Container{
						{
							Name:            "registry",
							Image:           regImage,
							ImagePullPolicy: corev1.PullIfNotPresent,
							Ports: []corev1.ContainerPort{
								{Name: "http", ContainerPort: ephemeralRegistryPort, Protocol: corev1.ProtocolTCP},
							},
							Env: []corev1.EnvVar{
								{Name: "REGISTRY_STORAGE_DELETE_ENABLED", Value: "true"},
								{Name: "REGISTRY_HTTP_ADDR", Value: fmt.Sprintf("0.0.0.0:%d", ephemeralRegistryPort)},
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "registry-data", MountPath: "/var/lib/registry"},
							},
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("2"),
									corev1.ResourceMemory: resource.MustParse("4Gi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("4"),
									corev1.ResourceMemory: resource.MustParse("8Gi"),
								},
							},
							ReadinessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(ephemeralRegistryPort)},
								},
								InitialDelaySeconds: 2,
								PeriodSeconds:       5,
							},
						},
					},
					Volumes: []corev1.Volume{
						dataVolume,
					},
				},
			},
		},
	}
	if err := upsertDeployment(ctx, rc.kube, dep); err != nil {
		return err
	}

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ephemeralRegistryName,
			Namespace: benchNS,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: map[string]string{"app.kubernetes.io/name": ephemeralRegistryName},
			Ports: []corev1.ServicePort{
				{
					Name:       "http",
					Port:       ephemeralRegistryPort,
					TargetPort: intstr.FromInt32(ephemeralRegistryPort),
					Protocol:   corev1.ProtocolTCP,
				},
			},
		},
	}
	if err := upsertService(ctx, rc.kube, svc); err != nil {
		return err
	}

	return p.waitForDeploymentReady(ctx, rc, benchNS, ephemeralRegistryName)
}

func (p *OverlayBDProvisioner) deployRedis(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile, benchNS string) error {
	labels := map[string]string{
		"app.kubernetes.io/name": ephemeralRedisName,
		managedByLabelKey:        managedByLabelValue,
	}
	redisImage := applyImageMirror(prof, "redis:7-alpine")

	dep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ephemeralRedisName,
			Namespace: benchNS,
			Labels:    labels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": ephemeralRedisName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					Affinity: nonFirecrackerNodeAffinity(),
					Containers: []corev1.Container{
						{
							Name:            "redis",
							Image:           redisImage,
							ImagePullPolicy: corev1.PullIfNotPresent,
							Args:            []string{"--save", "", "--appendonly", "no"},
							Ports: []corev1.ContainerPort{
								{Name: "redis", ContainerPort: ephemeralRedisPort, Protocol: corev1.ProtocolTCP},
							},
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("500m"),
									corev1.ResourceMemory: resource.MustParse("512Mi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("2"),
									corev1.ResourceMemory: resource.MustParse("2Gi"),
								},
							},
							ReadinessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(ephemeralRedisPort)},
								},
								InitialDelaySeconds: 2,
								PeriodSeconds:       5,
							},
						},
					},
				},
			},
		},
	}
	if err := upsertDeployment(ctx, rc.kube, dep); err != nil {
		return err
	}

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      ephemeralRedisName,
			Namespace: benchNS,
			Labels:    labels,
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: map[string]string{"app.kubernetes.io/name": ephemeralRedisName},
			Ports: []corev1.ServicePort{
				{
					Name:       "redis",
					Port:       ephemeralRedisPort,
					TargetPort: intstr.FromInt32(ephemeralRedisPort),
					Protocol:   corev1.ProtocolTCP,
				},
			},
		},
	}
	if err := upsertService(ctx, rc.kube, svc); err != nil {
		return err
	}

	return p.waitForDeploymentReady(ctx, rc, benchNS, ephemeralRedisName)
}

var managedFastSandboxOTelEnvKeys = []string{
	"OTEL_EXPORTER_OTLP_ENDPOINT",
	"OTEL_EXPORTER_OTLP_PROTOCOL",
	"OTEL_EXPORTER_OTLP_INSECURE",
	"OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE",
	"OTEL_METRIC_EXPORT_INTERVAL",
	"OTEL_SDK_DISABLED",
	"OTEL_SERVICE_NAME",
	"OTEL_TRACES_SAMPLER",
	"OTEL_TRACES_SAMPLER_ARG",
}

func tracingEnabled(prof *profile.BenchmarkProfile) bool {
	if prof == nil {
		return false
	}
	t := prof.Environment.Tracing
	return t.InCluster ||
		strings.TrimSpace(t.Endpoint) != "" ||
		strings.TrimSpace(t.EndpointGRPC) != "" ||
		strings.TrimSpace(t.EndpointHTTP) != ""
}

func otelCollectorOTLPEndpoint() string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", otelCollectorName, otelObsNamespace, otelCollectorOTLPGRPCPort)
}

func otelCollectorOTLPHTTPEndpoint() string {
	return fmt.Sprintf("http://%s.%s.svc.cluster.local:%d", otelCollectorName, otelObsNamespace, otelCollectorOTLPHTTPPort)
}

// deriveOTLPEndpoint resolves an OTLP endpoint for the requested protocol port
// (4317 for gRPC, 4318 for HTTP). Explicit protocol-specific fields (endpointGrpc /
// endpointHttp) take precedence; otherwise a shared environment.tracing.endpoint
// is normalized and mapped between standard OTLP ports (:4317 <-> :4318).
func deriveOTLPEndpoint(explicit, shared string, inCluster bool, targetPort int, defaultInCluster string) string {
	if v := strings.TrimSpace(explicit); v != "" {
		return v
	}
	raw := strings.TrimSpace(shared)
	if raw == "" {
		if inCluster {
			return defaultInCluster
		}
		return ""
	}
	parseInput := raw
	if !strings.Contains(raw, "://") {
		parseInput = "http://" + raw
	}
	u, err := url.Parse(parseInput)
	if err != nil || u.Hostname() == "" {
		return raw
	}
	port := u.Port()
	if port == "" || port == strconv.Itoa(otelCollectorOTLPGRPCPort) || port == strconv.Itoa(otelCollectorOTLPHTTPPort) {
		u.Host = net.JoinHostPort(u.Hostname(), strconv.Itoa(targetPort))
	}
	return u.String()
}

func otelEffectiveGRPCEndpoint(prof *profile.BenchmarkProfile) string {
	if prof == nil {
		return ""
	}
	t := prof.Environment.Tracing
	return deriveOTLPEndpoint(t.EndpointGRPC, t.Endpoint, t.InCluster, otelCollectorOTLPGRPCPort, otelCollectorOTLPEndpoint())
}

func otelEffectiveHTTPEndpoint(prof *profile.BenchmarkProfile) string {
	if prof == nil {
		return ""
	}
	t := prof.Environment.Tracing
	return deriveOTLPEndpoint(t.EndpointHTTP, t.Endpoint, t.InCluster, otelCollectorOTLPHTTPPort, otelCollectorOTLPHTTPEndpoint())
}

func otelEndpointIsInsecure(endpoint string) bool {
	return !strings.HasPrefix(strings.ToLower(strings.TrimSpace(endpoint)), "https://")
}

func otelSamplerEnvPairs(prof *profile.BenchmarkProfile) [][2]string {
	if prof == nil {
		return nil
	}
	var pairs [][2]string
	if sampler := strings.TrimSpace(prof.Environment.Tracing.Sampler); sampler != "" {
		pairs = append(pairs, [2]string{"OTEL_TRACES_SAMPLER", sampler})
		if strings.Contains(sampler, "ratio") {
			pairs = append(pairs, [2]string{"OTEL_TRACES_SAMPLER_ARG", strconv.FormatFloat(prof.Environment.Tracing.DefaultSamplerArg, 'f', -1, 64)})
		}
	}
	return pairs
}

// otelGoComponentEnvMaps returns OTLP gRPC tracing and cumulative Prometheus-friendly
// metrics env vars for OpenSandbox Go components (ingress-gateway, egress).
func otelGoComponentEnvMaps(prof *profile.BenchmarkProfile) []any {
	endpoint := otelEffectiveGRPCEndpoint(prof)
	if endpoint == "" {
		return nil
	}
	out := []any{
		map[string]any{"name": "OTEL_EXPORTER_OTLP_ENDPOINT", "value": endpoint},
		map[string]any{"name": "OTEL_EXPORTER_OTLP_PROTOCOL", "value": "grpc"},
		map[string]any{"name": "OTEL_EXPORTER_OTLP_INSECURE", "value": strconv.FormatBool(otelEndpointIsInsecure(endpoint))},
		map[string]any{"name": "OTEL_EXPORTER_OTLP_METRICS_TEMPORALITY_PREFERENCE", "value": "cumulative"},
		map[string]any{"name": "OTEL_METRIC_EXPORT_INTERVAL", "value": "5000"},
	}
	for _, kv := range otelSamplerEnvPairs(prof) {
		out = append(out, map[string]any{"name": kv[0], "value": kv[1]})
	}
	return out
}

// otelFastSandboxEnvPairs returns OTLP gRPC tracing env vars for fast-sandbox Go components
// (controller, firecracker-runtime, fastlet; fastlet-proxy inherits OTEL_* from fastlet).
func otelFastSandboxEnvPairs(prof *profile.BenchmarkProfile, serviceName string) [][2]string {
	endpoint := otelEffectiveGRPCEndpoint(prof)
	if endpoint == "" {
		return nil
	}
	pairs := [][2]string{
		{"OTEL_EXPORTER_OTLP_ENDPOINT", endpoint},
		{"OTEL_EXPORTER_OTLP_INSECURE", strconv.FormatBool(otelEndpointIsInsecure(endpoint))},
	}
	if strings.TrimSpace(serviceName) != "" {
		pairs = append(pairs, [2]string{"OTEL_SERVICE_NAME", serviceName})
	}
	pairs = append(pairs, otelSamplerEnvPairs(prof)...)
	return pairs
}

func otelFastSandboxEnvMaps(prof *profile.BenchmarkProfile, serviceName string) []any {
	pairs := otelFastSandboxEnvPairs(prof, serviceName)
	out := make([]any, 0, len(pairs))
	for _, kv := range pairs {
		out = append(out, map[string]any{"name": kv[0], "value": kv[1]})
	}
	return out
}

func otelServerEnvMaps(prof *profile.BenchmarkProfile) []any {
	out := []any{
		map[string]any{"name": "OTEL_SERVICE_NAME", "value": "opensandbox-server"},
	}
	for _, kv := range otelSamplerEnvPairs(prof) {
		out = append(out, map[string]any{"name": kv[0], "value": kv[1]})
	}
	return out
}

func (p *OverlayBDProvisioner) deployOTelStack(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile) error {
	if err := ensureNamespace(ctx, rc.kube, otelObsNamespace); err != nil {
		return err
	}

	jaegerLabels := map[string]string{
		"app.kubernetes.io/name": otelJaegerName,
		managedByLabelKey:        managedByLabelValue,
	}
	jaegerImage := applyImageMirror(prof, otelJaegerImage)

	jaegerDep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      otelJaegerName,
			Namespace: otelObsNamespace,
			Labels:    jaegerLabels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": otelJaegerName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: jaegerLabels},
				Spec: corev1.PodSpec{
					Affinity: nonFirecrackerNodeAffinity(),
					Containers: []corev1.Container{
						{
							Name:            "jaeger",
							Image:           jaegerImage,
							ImagePullPolicy: corev1.PullIfNotPresent,
							Ports: []corev1.ContainerPort{
								{Name: "otlp-grpc", ContainerPort: otelJaegerOTLPGRPCPort, Protocol: corev1.ProtocolTCP},
								{Name: "query-http", ContainerPort: otelJaegerQueryHTTPPort, Protocol: corev1.ProtocolTCP},
							},
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("500m"),
									corev1.ResourceMemory: resource.MustParse("512Mi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("2"),
									corev1.ResourceMemory: resource.MustParse("4Gi"),
								},
							},
							ReadinessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(otelJaegerOTLPGRPCPort)},
								},
								InitialDelaySeconds: 2,
								PeriodSeconds:       5,
							},
						},
					},
				},
			},
		},
	}
	if err := upsertDeployment(ctx, rc.kube, jaegerDep); err != nil {
		return err
	}

	jaegerSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      otelJaegerName,
			Namespace: otelObsNamespace,
			Labels:    jaegerLabels,
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: map[string]string{"app.kubernetes.io/name": otelJaegerName},
			Ports: []corev1.ServicePort{
				{
					Name:       "otlp-grpc",
					Port:       otelJaegerOTLPGRPCPort,
					TargetPort: intstr.FromInt32(otelJaegerOTLPGRPCPort),
					Protocol:   corev1.ProtocolTCP,
				},
				{
					Name:       "query-http",
					Port:       otelJaegerQueryHTTPPort,
					TargetPort: intstr.FromInt32(otelJaegerQueryHTTPPort),
					Protocol:   corev1.ProtocolTCP,
				},
			},
		},
	}
	if err := upsertService(ctx, rc.kube, jaegerSvc); err != nil {
		return err
	}

	collectorLabels := map[string]string{
		"app.kubernetes.io/name": otelCollectorName,
		managedByLabelKey:        managedByLabelValue,
	}
	collectorConfigYAML := fmt.Sprintf(`receivers:
  otlp:
    protocols:
      grpc:
        endpoint: 0.0.0.0:%d
        max_recv_msg_size_mib: 32
      http:
        endpoint: 0.0.0.0:%d
processors:
  memory_limiter:
    check_interval: 1s
    limit_mib: 1536
    spike_limit_mib: 384
  batch:
    send_batch_size: 1024
    timeout: 1s
exporters:
  prometheus:
    endpoint: 0.0.0.0:%d
    resource_to_telemetry_conversion:
      enabled: true
  otlp/jaeger:
    endpoint: %s:%d
    tls:
      insecure: true
service:
  pipelines:
    metrics:
      receivers: [otlp]
      processors: [memory_limiter, batch]
      exporters: [prometheus]
    traces:
      receivers: [otlp]
      processors: [memory_limiter, batch]
      exporters: [otlp/jaeger]
`, otelCollectorOTLPGRPCPort, otelCollectorOTLPHTTPPort, otelCollectorPrometheusPort, otelJaegerName, otelJaegerOTLPGRPCPort)

	collectorCM := &corev1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      otelCollectorConfigMapName,
			Namespace: otelObsNamespace,
			Labels:    collectorLabels,
		},
		Data: map[string]string{
			"config.yaml": collectorConfigYAML,
		},
	}
	if err := upsertConfigMap(ctx, rc.kube, collectorCM); err != nil {
		return err
	}

	collectorConfigSum := sha256.Sum256([]byte(collectorConfigYAML))
	collectorConfigChecksum := hex.EncodeToString(collectorConfigSum[:])

	collectorImage := applyImageMirror(prof, otelCollectorImage)
	collectorDep := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      otelCollectorName,
			Namespace: otelObsNamespace,
			Labels:    collectorLabels,
		},
		Spec: appsv1.DeploymentSpec{
			Replicas: int32Ptr(1),
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": otelCollectorName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{
					Labels: collectorLabels,
					Annotations: map[string]string{
						"checksum/config":      collectorConfigChecksum,
						"prometheus.io/scrape": "true",
						"prometheus.io/port":   fmt.Sprintf("%d", otelCollectorPrometheusPort),
					},
				},
				Spec: corev1.PodSpec{
					Affinity: nonFirecrackerNodeAffinity(),
					Containers: []corev1.Container{
						{
							Name:            "otel-collector",
							Image:           collectorImage,
							ImagePullPolicy: corev1.PullIfNotPresent,
							Args:            []string{"--config=/etc/otelcol-contrib/config.yaml"},
							Ports: []corev1.ContainerPort{
								{Name: "otlp-grpc", ContainerPort: otelCollectorOTLPGRPCPort, Protocol: corev1.ProtocolTCP},
								{Name: "otlp-http", ContainerPort: otelCollectorOTLPHTTPPort, Protocol: corev1.ProtocolTCP},
								{Name: "metrics", ContainerPort: otelCollectorPrometheusPort, Protocol: corev1.ProtocolTCP},
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "otel-config", MountPath: "/etc/otelcol-contrib", ReadOnly: true},
							},
							Resources: corev1.ResourceRequirements{
								Requests: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("500m"),
									corev1.ResourceMemory: resource.MustParse("512Mi"),
								},
								Limits: corev1.ResourceList{
									corev1.ResourceCPU:    resource.MustParse("2"),
									corev1.ResourceMemory: resource.MustParse("2Gi"),
								},
							},
							ReadinessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(otelCollectorOTLPGRPCPort)},
								},
								InitialDelaySeconds: 2,
								PeriodSeconds:       5,
							},
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "otel-config",
							VolumeSource: corev1.VolumeSource{
								ConfigMap: &corev1.ConfigMapVolumeSource{
									LocalObjectReference: corev1.LocalObjectReference{Name: otelCollectorConfigMapName},
								},
							},
						},
					},
				},
			},
		},
	}
	if err := upsertDeployment(ctx, rc.kube, collectorDep); err != nil {
		return err
	}

	collectorSvc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      otelCollectorName,
			Namespace: otelObsNamespace,
			Labels:    collectorLabels,
		},
		Spec: corev1.ServiceSpec{
			Type:     corev1.ServiceTypeClusterIP,
			Selector: map[string]string{"app.kubernetes.io/name": otelCollectorName},
			Ports: []corev1.ServicePort{
				{
					Name:       "otlp-grpc",
					Port:       otelCollectorOTLPGRPCPort,
					TargetPort: intstr.FromInt32(otelCollectorOTLPGRPCPort),
					Protocol:   corev1.ProtocolTCP,
				},
				{
					Name:       "otlp-http",
					Port:       otelCollectorOTLPHTTPPort,
					TargetPort: intstr.FromInt32(otelCollectorOTLPHTTPPort),
					Protocol:   corev1.ProtocolTCP,
				},
				{
					Name:       "metrics",
					Port:       otelCollectorPrometheusPort,
					TargetPort: intstr.FromInt32(otelCollectorPrometheusPort),
					Protocol:   corev1.ProtocolTCP,
				},
			},
		},
	}
	if err := upsertService(ctx, rc.kube, collectorSvc); err != nil {
		return err
	}

	if err := p.waitForDeploymentReady(ctx, rc, otelObsNamespace, otelJaegerName); err != nil {
		return err
	}
	return p.waitForDeploymentReady(ctx, rc, otelObsNamespace, otelCollectorName)
}

func (p *OverlayBDProvisioner) waitForDeploymentReady(ctx context.Context, rc *resolvedClients, namespace, name string) error {
	return p.pollUntil(ctx, rc, p.readyTimeout(), fmt.Sprintf("deployment %s/%s to become Ready", namespace, name), func(ctx context.Context) (bool, error) {
		dep, err := rc.kube.AppsV1().Deployments(namespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("poll deployment %s/%s: %w", namespace, name, err)
		}
		desired := int32(1)
		if dep.Spec.Replicas != nil {
			desired = *dep.Spec.Replicas
		}
		return dep.Status.ObservedGeneration >= dep.Generation &&
			dep.Status.UpdatedReplicas >= desired &&
			dep.Status.ReadyReplicas >= desired &&
			dep.Status.AvailableReplicas >= desired, nil
	})
}

func (p *OverlayBDProvisioner) waitForDaemonSetReady(ctx context.Context, rc *resolvedClients, namespace, name string) error {
	return p.pollUntil(ctx, rc, p.readyTimeout(), fmt.Sprintf("daemonset %s/%s to become Ready", namespace, name), func(ctx context.Context) (bool, error) {
		ds, err := rc.kube.AppsV1().DaemonSets(namespace).Get(ctx, name, metav1.GetOptions{})
		if apierrors.IsNotFound(err) {
			return false, nil
		}
		if err != nil {
			return false, fmt.Errorf("poll daemonset %s/%s: %w", namespace, name, err)
		}
		return ds.Status.ObservedGeneration >= ds.Generation &&
			ds.Status.DesiredNumberScheduled > 0 &&
			ds.Status.UpdatedNumberScheduled >= ds.Status.DesiredNumberScheduled &&
			ds.Status.NumberReady >= ds.Status.DesiredNumberScheduled, nil
	})
}

// ensureFirecrackerKernel stages /usr/local/share/firecracker/vmlinux.bin from
// the sandboxtemplate-builder image into /opt/fast-sandbox/firecracker/vmlinux.bin
// on all Firecracker nodes so FSEP-0001 RootfsOnly snapshot restores can cold-boot.
func (p *OverlayBDProvisioner) ensureFirecrackerKernel(ctx context.Context, rc *resolvedClients, prof *profile.BenchmarkProfile, benchNS string) error {
	const dsName = "opensandbox-bench-kernel-stager"
	builderImage := applyImageMirror(prof, defaultFSBTemplateBuilderImage)
	dirOrCreate := corev1.HostPathDirectoryOrCreate
	labels := map[string]string{
		"app.kubernetes.io/name":       dsName,
		"app.kubernetes.io/managed-by": "opensandbox-bench",
	}
	ds := &appsv1.DaemonSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dsName,
			Namespace: benchNS,
			Labels:    labels,
		},
		Spec: appsv1.DaemonSetSpec{
			Selector: &metav1.LabelSelector{MatchLabels: map[string]string{"app.kubernetes.io/name": dsName}},
			Template: corev1.PodTemplateSpec{
				ObjectMeta: metav1.ObjectMeta{Labels: labels},
				Spec: corev1.PodSpec{
					NodeSelector: map[string]string{"fast-sandbox.io/firecracker-node": "true"},
					Containers: []corev1.Container{
						{
							Name:            "stager",
							Image:           builderImage,
							ImagePullPolicy: corev1.PullIfNotPresent,
							Command: []string{
								"/bin/sh", "-c",
								"if [ ! -f /host-fc/vmlinux.bin ]; then cp -f /usr/local/share/firecracker/vmlinux.bin /host-fc/vmlinux.bin; fi && touch /tmp/staged && sleep 3600",
							},
							ReadinessProbe: &corev1.Probe{
								ProbeHandler: corev1.ProbeHandler{
									Exec: &corev1.ExecAction{Command: []string{"test", "-f", "/tmp/staged"}},
								},
								InitialDelaySeconds: 1,
								PeriodSeconds:       2,
							},
							VolumeMounts: []corev1.VolumeMount{
								{Name: "host-fc", MountPath: "/host-fc"},
							},
						},
					},
					Volumes: []corev1.Volume{
						{
							Name: "host-fc",
							VolumeSource: corev1.VolumeSource{
								HostPath: &corev1.HostPathVolumeSource{
									Path: "/opt/fast-sandbox/firecracker",
									Type: &dirOrCreate,
								},
							},
						},
					},
				},
			},
		},
	}

	if _, err := rc.kube.AppsV1().DaemonSets(benchNS).Create(ctx, ds, metav1.CreateOptions{}); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create kernel stager daemonset: %w", err)
		}
		if _, err := rc.kube.AppsV1().DaemonSets(benchNS).Update(ctx, ds, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("update kernel stager daemonset: %w", err)
		}
	}
	defer func() {
		_ = rc.kube.AppsV1().DaemonSets(benchNS).Delete(context.Background(), dsName, metav1.DeleteOptions{})
	}()

	if err := p.waitForDaemonSetReady(ctx, rc, benchNS, dsName); err != nil {
		return fmt.Errorf("stage firecracker vmlinux.bin on nodes: %w", err)
	}
	rc.logger.Info("firecracker direct-boot kernel staged on nodes", "path", "/opt/fast-sandbox/firecracker/vmlinux.bin")
	return nil
}

func (p *OverlayBDProvisioner) mergeEphemeralRegistryIntoPublishSecrets(
	ctx context.Context,
	rc *resolvedClients,
	secretName, regHost string,
	defaultLabels map[string]string,
	namespaces []string,
) error {
	existingByNS := make(map[string]*corev1.Secret, len(namespaces))
	var seedRaw []byte
	for _, ns := range namespaces {
		sec, err := rc.kube.CoreV1().Secrets(ns).Get(ctx, secretName, metav1.GetOptions{})
		if err == nil {
			existingByNS[ns] = sec
			if len(seedRaw) == 0 && len(sec.Data[corev1.DockerConfigJsonKey]) > 0 {
				seedRaw = sec.Data[corev1.DockerConfigJsonKey]
			}
		} else if !apierrors.IsNotFound(err) {
			return fmt.Errorf("get secret %s/%s: %w", ns, secretName, err)
		}
	}

	for _, ns := range namespaces {
		existing := existingByNS[ns]
		baseRaw := seedRaw
		if existing != nil && len(existing.Data[corev1.DockerConfigJsonKey]) > 0 {
			baseRaw = existing.Data[corev1.DockerConfigJsonKey]
		}
		mergedCfg, err := mergeDockerConfigJSON(baseRaw, regHost)
		if err != nil {
			return fmt.Errorf("marshal dockerconfigjson for %s/%s: %w", ns, secretName, err)
		}

		if existing == nil {
			sec := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{
					Name:      secretName,
					Namespace: ns,
					Labels:    cloneStringMap(defaultLabels),
				},
				Type: corev1.SecretTypeDockerConfigJson,
				Data: map[string][]byte{
					corev1.DockerConfigJsonKey: mergedCfg,
				},
			}
			if _, err := rc.kube.CoreV1().Secrets(ns).Create(ctx, sec, metav1.CreateOptions{}); err != nil {
				return fmt.Errorf("create secret %s/%s: %w", ns, secretName, err)
			}
			continue
		}

		// Preserve pre-existing secret metadata (labels/annotations) and other data keys
		// while updating .dockerconfigjson with merged credentials.
		updated := existing.DeepCopy()
		if updated.Data == nil {
			updated.Data = make(map[string][]byte)
		}
		updated.Type = corev1.SecretTypeDockerConfigJson
		updated.Data[corev1.DockerConfigJsonKey] = mergedCfg
		if _, err := rc.kube.CoreV1().Secrets(ns).Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("update secret %s/%s: %w", ns, secretName, err)
		}
	}
	return nil
}

// dataplaneServiceAccounts lists the ServiceAccounts in resourceNamespace that pull
// private template-builder and fastlet/egress/proxy images.
var dataplaneServiceAccounts = []string{
	"sandbox-template-builder",
	"default",
	"fast-sandbox-fastlet",
}

// resolveDataplaneImagePullSecrets returns the unique imagePullSecret names to attach
// to dataplane ServiceAccounts and SandboxPool pods. It includes explicit pool
// imagePullSecrets, any imagePullSecrets declared in helmValues that exist in
// resourceNS, and the OCI publish Secret when it holds non-ephemeral registry credentials.
func (p *OverlayBDProvisioner) resolveDataplaneImagePullSecrets(
	ctx context.Context,
	client kubernetes.Interface,
	prof *profile.BenchmarkProfile,
	resourceNS, benchNS string,
) ([]string, error) {
	var names []string
	for _, s := range prof.Stack.FastSandbox.Pool.ImagePullSecrets {
		if trimmed := strings.TrimSpace(s); trimmed != "" {
			names = append(names, trimmed)
		}
	}

	for _, candidate := range extractHelmImagePullSecrets(prof.Stack.HelmValues) {
		if _, err := client.CoreV1().Secrets(resourceNS).Get(ctx, candidate, metav1.GetOptions{}); err == nil {
			names = append(names, candidate)
		} else if !apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("check secret %s/%s: %w", resourceNS, candidate, err)
		}
	}

	publishSecret := resolvedPublishSecretName(prof)
	if sec, err := client.CoreV1().Secrets(resourceNS).Get(ctx, publishSecret, metav1.GetOptions{}); err == nil {
		if hasNonEphemeralRegistryAuth(sec.Data[corev1.DockerConfigJsonKey], ephemeralRegistryHost(benchNS)) {
			names = append(names, publishSecret)
		}
	} else if !apierrors.IsNotFound(err) {
		return nil, fmt.Errorf("get secret %s/%s: %w", resourceNS, publishSecret, err)
	}

	return uniqueStrings(names...), nil
}

// ensureDataplaneImagePullSecrets ensures sandbox-template-builder, default, and
// fast-sandbox-fastlet ServiceAccounts in resourceNS include all resolved private
// registry pull secrets so builder and fastlet pods do not hit ImagePullBackOff.
func (p *OverlayBDProvisioner) ensureDataplaneImagePullSecrets(
	ctx context.Context,
	rc *resolvedClients,
	prof *profile.BenchmarkProfile,
	resourceNS, benchNS string,
) ([]string, error) {
	pullSecrets, err := p.resolveDataplaneImagePullSecrets(ctx, rc.kube, prof, resourceNS, benchNS)
	if err != nil {
		return nil, err
	}
	if len(pullSecrets) == 0 {
		return nil, nil
	}

	for _, saName := range dataplaneServiceAccounts {
		if err := ensureServiceAccountImagePullSecrets(ctx, rc.kube, resourceNS, saName, pullSecrets); err != nil {
			return nil, err
		}
	}
	rc.logger.Info("configured dataplane ServiceAccount imagePullSecrets",
		"namespace", resourceNS,
		"serviceAccounts", dataplaneServiceAccounts,
		"imagePullSecrets", pullSecrets,
	)
	return pullSecrets, nil
}

func ensureServiceAccountImagePullSecrets(
	ctx context.Context,
	client kubernetes.Interface,
	namespace, saName string,
	pullSecrets []string,
) error {
	sa, err := client.CoreV1().ServiceAccounts(namespace).Get(ctx, saName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		refs := make([]corev1.LocalObjectReference, 0, len(pullSecrets))
		for _, name := range pullSecrets {
			refs = append(refs, corev1.LocalObjectReference{Name: name})
		}
		_, err = client.CoreV1().ServiceAccounts(namespace).Create(ctx, &corev1.ServiceAccount{
			ObjectMeta: metav1.ObjectMeta{
				Name:      saName,
				Namespace: namespace,
			},
			ImagePullSecrets: refs,
		}, metav1.CreateOptions{})
		if err != nil && !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("create serviceaccount %s/%s with imagePullSecrets: %w", namespace, saName, err)
		}
		if err == nil {
			return nil
		}
		sa, err = client.CoreV1().ServiceAccounts(namespace).Get(ctx, saName, metav1.GetOptions{})
		if err != nil {
			return fmt.Errorf("get serviceaccount %s/%s: %w", namespace, saName, err)
		}
	} else if err != nil {
		return fmt.Errorf("get serviceaccount %s/%s: %w", namespace, saName, err)
	}

	existing := make(map[string]bool, len(sa.ImagePullSecrets))
	for _, ref := range sa.ImagePullSecrets {
		existing[ref.Name] = true
	}
	updated := sa.DeepCopy()
	changed := false
	for _, name := range pullSecrets {
		if !existing[name] {
			updated.ImagePullSecrets = append(updated.ImagePullSecrets, corev1.LocalObjectReference{Name: name})
			existing[name] = true
			changed = true
		}
	}
	if !changed {
		return nil
	}
	if _, err := client.CoreV1().ServiceAccounts(namespace).Update(ctx, updated, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("update serviceaccount %s/%s imagePullSecrets: %w", namespace, saName, err)
	}
	return nil
}

func extractHelmImagePullSecrets(helmValues map[string]any) []string {
	if len(helmValues) == 0 {
		return nil
	}
	var out []string
	var walk func(v any)
	walk = func(v any) {
		m, ok := v.(map[string]any)
		if !ok {
			return
		}
		for k, child := range m {
			if k == "imagePullSecrets" {
				if list, ok := child.([]any); ok {
					for _, item := range list {
						switch typed := item.(type) {
						case string:
							if s := strings.TrimSpace(typed); s != "" {
								out = append(out, s)
							}
						case map[string]any:
							if name, ok := typed["name"].(string); ok && strings.TrimSpace(name) != "" {
								out = append(out, strings.TrimSpace(name))
							}
						}
					}
				}
				continue
			}
			walk(child)
		}
	}
	walk(helmValues)
	return uniqueStrings(out...)
}

// cleanStaleOverlayBDCredentials removes any stale host /run/fast-sandbox/overlaybd/cred.json
// via firecracker-runtime pods when no sandboxes are running on the node, preventing
// "shared overlaybd credential conflict" when switching publishSecret credentials.
func (p *OverlayBDProvisioner) cleanStaleOverlayBDCredentials(ctx context.Context, rc *resolvedClients, systemNS, resourceNS string) error {
	if rc == nil || rc.kube == nil {
		return nil
	}
	if rc.dyn != nil {
		list, err := rc.dyn.Resource(sandboxGVR).Namespace(resourceNS).List(ctx, metav1.ListOptions{})
		if err != nil {
			if !apierrors.IsNotFound(err) {
				rc.logger.Warn("unable to list Sandbox CRs before cleaning stale overlaybd cred.json; skipping cleanup",
					"namespace", resourceNS, "error", err)
				return nil
			}
		} else if len(list.Items) > 0 {
			rc.logger.Warn("skipping stale overlaybd cred.json cleanup because active Sandbox CR(s) exist",
				"namespace", resourceNS, "activeSandboxes", len(list.Items))
			return nil
		}
	}

	if rc.execer == nil {
		rc.logger.Warn("skipping stale overlaybd cred.json cleanup: pod execer is unavailable")
		return nil
	}

	pods, err := rc.kube.CoreV1().Pods(systemNS).List(ctx, metav1.ListOptions{
		LabelSelector: "app=fast-sandbox,component=firecracker-runtime",
	})
	if err != nil {
		rc.logger.Warn("unable to list firecracker-runtime pods for stale overlaybd cred.json cleanup", "namespace", systemNS, "error", err)
		return nil
	}

	poolProbeCmd := []string{"sh", "-ec", fmt.Sprintf("curl -fsS --max-time 2 --unix-socket %s http://localhost/v1/pool", defaultUblkdSocketPath)}
	rmCmd := []string{"sh", "-ec", fmt.Sprintf("if [ -f %s ]; then rm -f %s && echo REMOVED; else echo ABSENT; fi", defaultOverlayBDCredPath, defaultOverlayBDCredPath)}

	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodRunning {
			continue
		}
		container := selectOverlayBDCleanupContainer(&pod)
		if container == "" {
			rc.logger.Warn("skipping stale overlaybd cred.json cleanup on pod: neither overlaybd-ublkd nor janitor container is Ready",
				"pod", pod.Name, "node", pod.Spec.NodeName)
			continue
		}

		if container == "overlaybd-ublkd" {
			stdout, _, probeErr := rc.execer.Exec(ctx, systemNS, pod.Name, container, poolProbeCmd)
			if probeErr == nil {
				var st ublkdPoolStatus
				if json.Unmarshal([]byte(strings.TrimSpace(stdout)), &st) == nil && st.Active > 0 {
					rc.logger.Warn("skipping stale overlaybd cred.json cleanup on node: active overlaybd sandboxes detected",
						"node", pod.Spec.NodeName, "pod", pod.Name, "active", st.Active)
					continue
				}
			}
		}

		stdout, stderr, execErr := rc.execer.Exec(ctx, systemNS, pod.Name, container, rmCmd)
		if execErr != nil {
			rc.logger.Warn("failed cleaning stale overlaybd cred.json on node",
				"node", pod.Spec.NodeName, "pod", pod.Name, "container", container, "stderr", strings.TrimSpace(stderr), "error", execErr)
			continue
		}
		if strings.TrimSpace(stdout) == "REMOVED" {
			rc.logger.Info("removed stale host overlaybd cred.json",
				"node", pod.Spec.NodeName, "pod", pod.Name, "container", container, "path", defaultOverlayBDCredPath)
		}
	}
	return nil
}

func selectOverlayBDCleanupContainer(pod *corev1.Pod) string {
	for _, candidate := range []string{"overlaybd-ublkd", "janitor"} {
		if isContainerReady(pod, candidate) {
			return candidate
		}
	}
	return ""
}

func cloneStringMap(in map[string]string) map[string]string {
	if len(in) == 0 {
		return nil
	}
	out := make(map[string]string, len(in))
	for k, v := range in {
		out[k] = v
	}
	return out
}

func uniqueStrings(items ...string) []string {
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, s := range items {
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	return out
}
