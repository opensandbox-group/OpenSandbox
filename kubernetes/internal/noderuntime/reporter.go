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

package noderuntime

import (
	"context"
	"errors"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// Reporter never makes a declared fingerprint fresh. Measure must collect the
// current loaded handler, actual node CPU and runtime file digests. The command
// wires the same strict measurement boundary used by node-local prewarming.
type Reporter struct {
	Client                               client.Client
	APIReader                            client.Reader
	Namespace, PodName, PodUID, NodeName string
	RuntimeClasses                       []string
	Measure                              func(context.Context, string) (*sandboxv1alpha1.RuntimeFingerprint, error)
	Now                                  func() time.Time
}

func (r *Reporter) clock() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Reporter) Publish(ctx context.Context, class string) error {
	if r == nil || r.Client == nil || r.APIReader == nil || r.Namespace == "" || r.PodName == "" || r.PodUID == "" || r.NodeName == "" || class == "" || r.Measure == nil {
		return errors.New("node runtime reporter configuration is incomplete")
	}
	observed := r.clock().UTC()
	fp, err := r.Measure(ctx, class)
	if err == nil {
		err = ValidateFingerprint(fp, class)
	}
	if err == nil && (r.clock().Before(observed) || !r.clock().Before(observed.Add(TTL))) {
		err = errors.New("node runtime measurement exceeded freshness budget")
	}
	if err != nil {
		return errors.Join(err, r.invalidate(ctx, class))
	}
	node, pod, err := r.owner(ctx)
	if err != nil {
		return err
	}
	lease, err := makeLease(r.Namespace, node, pod, fp, observed)
	if err != nil {
		return err
	}
	previous := &coordinationv1.Lease{}
	err = r.APIReader.Get(ctx, client.ObjectKeyFromObject(lease), previous)
	if apierrors.IsNotFound(err) {
		return r.Client.Create(ctx, lease)
	}
	if err != nil {
		return err
	}
	if _, err := decodeLease(previous, node, class); err != nil {
		return err
	}
	if previous.Spec.RenewTime.Time.After(observed) {
		return errors.New("node runtime record is newer than this measurement")
	}
	if *previous.Spec.HolderIdentity != r.PodUID {
		old := &corev1.Pod{}
		owner := previous.OwnerReferences[0]
		err = r.APIReader.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: owner.Name}, old)
		if err != nil && !apierrors.IsNotFound(err) {
			return err
		}
		if err == nil && old.UID == owner.UID && old.DeletionTimestamp.IsZero() {
			return errors.New("node runtime record has another live reporter")
		}
	}
	// A fresh ownership read after measurement/previous-holder lookup fences
	// owner replacement before the resource-version CAS. No retry can reuse a
	// stale measurement or turn an uncertain update into a fresh heartbeat.
	latestNode, latestPod, err := r.owner(ctx)
	if err != nil {
		return err
	}
	if latestNode.UID != node.UID || latestPod.UID != pod.UID {
		return errors.New("node runtime reporter ownership changed")
	}
	lease.ResourceVersion, lease.UID = previous.ResourceVersion, previous.UID
	return r.Client.Update(ctx, lease)
}

func (r *Reporter) owner(ctx context.Context) (*corev1.Node, *corev1.Pod, error) {
	node := &corev1.Node{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: r.NodeName}, node); err != nil {
		return nil, nil, err
	}
	pod := &corev1.Pod{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: r.PodName}, pod); err != nil {
		return nil, nil, err
	}
	if node.UID == "" || !node.DeletionTimestamp.IsZero() || string(pod.UID) != r.PodUID || pod.Spec.NodeName != node.Name || !pod.DeletionTimestamp.IsZero() || pod.Status.Phase != corev1.PodRunning {
		return nil, nil, errors.New("node runtime reporter Pod/node is no longer live")
	}
	return node, pod, nil
}

func (r *Reporter) invalidate(ctx context.Context, class string) error {
	node := &corev1.Node{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Name: r.NodeName}, node); err != nil {
		return client.IgnoreNotFound(err)
	}
	lease := &coordinationv1.Lease{}
	if err := r.APIReader.Get(ctx, client.ObjectKey{Namespace: r.Namespace, Name: leaseName(node.UID, class)}, lease); err != nil {
		return client.IgnoreNotFound(err)
	}
	if _, err := decodeLease(lease, node, class); err != nil {
		return err
	}
	if *lease.Spec.HolderIdentity != r.PodUID || lease.OwnerReferences[0].Name != r.PodName {
		return errors.New("cannot invalidate another reporter's runtime record")
	}
	return client.IgnoreNotFound(r.Client.Delete(ctx, lease, client.Preconditions{UID: &lease.UID, ResourceVersion: &lease.ResourceVersion}))
}

func (r *Reporter) NeedLeaderElection() bool { return false }

func (r *Reporter) Start(ctx context.Context) error {
	if len(r.RuntimeClasses) == 0 {
		return errors.New("node runtime reporter requires explicit RuntimeClasses")
	}
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		for _, class := range r.RuntimeClasses {
			callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
			err := r.Publish(callCtx, class)
			cancel()
			if err != nil && ctx.Err() == nil {
				log.FromContext(ctx).Error(err, "node runtime heartbeat failed", "runtimeClass", class, "node", r.NodeName)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
		}
	}
}
