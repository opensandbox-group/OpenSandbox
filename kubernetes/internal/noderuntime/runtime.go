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

// Package noderuntime publishes and verifies measured node compatibility.
// It never imports artifacts, mutates Nodes, or starts a workload.
package noderuntime

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	nodev1 "k8s.io/api/node/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const (
	TTL                         = 5 * time.Minute
	DefaultNamespace            = "opensandbox-system"
	RecordAnnotation            = "sandbox.opensandbox.io/node-runtime-record"
	FingerprintDigestAnnotation = "sandbox.opensandbox.io/node-runtime-fingerprint"
	managedLabel                = "sandbox.opensandbox.io/node-runtime-info"
)

var ErrIncompatible = errors.New("node runtime evidence is missing, stale or incompatible")

type record struct {
	Version     int                                 `json:"version"`
	NodeName    string                              `json:"nodeName"`
	NodeUID     types.UID                           `json:"nodeUID"`
	Fingerprint *sandboxv1alpha1.RuntimeFingerprint `json:"fingerprint"`
}

func leaseName(nodeUID types.UID, class string) string {
	raw, _ := json.Marshal([]string{string(nodeUID), class})
	return fmt.Sprintf("osb-runtime-%x", sha256.Sum256(raw))[:60]
}

func fingerprintDigest(fp *sandboxv1alpha1.RuntimeFingerprint) (string, error) {
	if fp == nil {
		return "", ErrIncompatible
	}
	if err := ValidateFingerprint(fp, fp.RuntimeClassName); err != nil {
		return "", err
	}
	raw, err := json.Marshal(fp)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("sha256:%x", sha256.Sum256(raw)), nil
}

// decodeLease validates provenance without treating freshness as ownership.
// Stale valid leases may be renewed; malformed/foreign leases cannot be fixed
// by overwriting their labels, payload, holder or owner references.
func decodeLease(lease *coordinationv1.Lease, node *corev1.Node, class string) (record, error) {
	var r record
	if lease == nil || node == nil || node.UID == "" || lease.Name != leaseName(node.UID, class) || !lease.DeletionTimestamp.IsZero() || lease.Labels[managedLabel] != "v1" || lease.Spec.HolderIdentity == nil || *lease.Spec.HolderIdentity == "" || lease.Spec.LeaseDurationSeconds == nil || *lease.Spec.LeaseDurationSeconds != int32(TTL/time.Second) || lease.Spec.RenewTime == nil || lease.Spec.RenewTime.IsZero() || len(lease.OwnerReferences) != 1 {
		return r, ErrIncompatible
	}
	owner := lease.OwnerReferences[0]
	if owner.APIVersion != "v1" || owner.Kind != "Pod" || owner.Name == "" || string(owner.UID) != *lease.Spec.HolderIdentity {
		return r, ErrIncompatible
	}
	raw := lease.Annotations[RecordAnnotation]
	if len(raw) == 0 || len(raw) > 32*1024 {
		return r, ErrIncompatible
	}
	d := json.NewDecoder(bytes.NewBufferString(raw))
	d.DisallowUnknownFields()
	if d.Decode(&r) != nil || d.Decode(new(any)) != io.EOF || r.Version != 1 || r.NodeName != node.Name || r.NodeUID != node.UID || r.Fingerprint == nil || r.Fingerprint.RuntimeClassName != class {
		return r, ErrIncompatible
	}
	digest, err := fingerprintDigest(r.Fingerprint)
	if err != nil || digest != lease.Annotations[FingerprintDigestAnnotation] {
		return r, ErrIncompatible
	}
	return r, nil
}

// Reader must receive an uncached API reader. Missing evidence is an
// authoritative incompatible result; transport/RBAC errors remain errors.
type Reader struct {
	APIReader client.Reader
	Namespace string
}

func (r Reader) Verify(ctx context.Context, nodeName string, expected *sandboxv1alpha1.RuntimeFingerprint, now time.Time) error {
	if r.APIReader == nil || r.Namespace == "" {
		return errors.New("node runtime reader configuration is incomplete")
	}
	if expected == nil || ValidateFingerprint(expected, expected.RuntimeClassName) != nil || now.IsZero() {
		return ErrIncompatible
	}
	node := &corev1.Node{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: nodeName}, node); err != nil {
		return evidenceReadError(err)
	}
	ready := false
	for _, condition := range node.Status.Conditions {
		if condition.Type == corev1.NodeReady {
			ready = condition.Status == corev1.ConditionTrue
		}
	}
	if node.UID == "" || !node.DeletionTimestamp.IsZero() || node.Spec.Unschedulable || !ready || node.Labels["opensandbox.io/runtime"] != "kata-firecracker" || node.Labels["kubernetes.io/hostname"] != nodeName {
		return ErrIncompatible
	}
	class := &nodev1.RuntimeClass{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: expected.RuntimeClassName}, class); err != nil {
		return evidenceReadError(err)
	}
	if !class.DeletionTimestamp.IsZero() || class.Handler != expected.RuntimeHandler {
		return ErrIncompatible
	}
	lease := &coordinationv1.Lease{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: leaseName(node.UID, expected.RuntimeClassName)}, lease); err != nil {
		return evidenceReadError(err)
	}
	info, err := decodeLease(lease, node, expected.RuntimeClassName)
	if err != nil {
		return err
	}
	observed := lease.Spec.RenewTime.Time
	if now.Before(observed) || !now.Before(observed.Add(TTL)) || !reflect.DeepEqual(info.Fingerprint, expected) {
		return ErrIncompatible
	}
	pod := &corev1.Pod{}
	owner := lease.OwnerReferences[0]
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: owner.Name}, pod); err != nil {
		return evidenceReadError(err)
	}
	if pod.UID != owner.UID || pod.Spec.NodeName != nodeName || !pod.DeletionTimestamp.IsZero() || pod.Status.Phase != corev1.PodRunning {
		return ErrIncompatible
	}
	return ctx.Err()
}

func evidenceReadError(err error) error {
	if apierrors.IsNotFound(err) {
		return errors.Join(ErrIncompatible, err)
	}
	return err
}

func makeLease(namespace string, node *corev1.Node, pod *corev1.Pod, fp *sandboxv1alpha1.RuntimeFingerprint, observed time.Time) (*coordinationv1.Lease, error) {
	digest, err := fingerprintDigest(fp)
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(record{Version: 1, NodeName: node.Name, NodeUID: node.UID, Fingerprint: fp})
	if err != nil {
		return nil, err
	}
	duration := int32(TTL / time.Second)
	holder := string(pod.UID)
	renew := metav1.NewMicroTime(observed.UTC())
	return &coordinationv1.Lease{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: leaseName(node.UID, fp.RuntimeClassName), Labels: map[string]string{managedLabel: "v1"}, Annotations: map[string]string{RecordAnnotation: string(raw), FingerprintDigestAnnotation: digest}, OwnerReferences: []metav1.OwnerReference{{APIVersion: "v1", Kind: "Pod", Name: pod.Name, UID: pod.UID}}}, Spec: coordinationv1.LeaseSpec{HolderIdentity: &holder, LeaseDurationSeconds: &duration, RenewTime: &renew}}, nil
}
