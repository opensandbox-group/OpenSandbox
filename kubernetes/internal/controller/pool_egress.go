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

package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
)

const claimPolicyAnnotation = "sandbox.opensandbox.io/claim-network-policy"
const claimTokenAnnotation = "opensandbox.io/egress-auth-token"

func (r *BatchSandboxReconciler) bindPoolEgress(ctx context.Context, claim *sandboxv1alpha1.BatchSandbox, pods []*corev1.Pod) error {
	raw, present := claim.Annotations[claimPolicyAnnotation]
	if !present {
		for _, pod := range pods {
			for _, container := range pod.Spec.Containers {
				for _, env := range container.Env {
					if env.Name == "OPENSANDBOX_EGRESS_POOL" && env.Value == "true" {
						return errors.New("pool requires a per-claim network policy")
					}
				}
			}
		}
		return nil
	}
	token := claim.Annotations[claimTokenAnnotation]
	if claim.UID == "" || len(token) < 32 || !json.Valid([]byte(raw)) {
		return errors.New("invalid pool egress binding")
	}
	// Pause copies the pool template into the claim and clears PoolRef.
	// The restored sidecar still needs binding, but its pod is no longer recycled.
	if claim.Spec.PoolRef != "" {
		pool := new(sandboxv1alpha1.Pool)
		if err := r.Get(ctx, types.NamespacedName{Namespace: claim.Namespace, Name: claim.Spec.PoolRef}, pool); err != nil {
			return errors.New("pool egress requires an explicit existing pool")
		}
		if pool.Spec.RecycleStrategy == nil || pool.Spec.RecycleStrategy.Type != sandboxv1alpha1.RecycleTypeDelete {
			return errors.New("pool egress requires delete-on-release")
		}
	}
	for _, pod := range pods {
		if pod.Spec.RestartPolicy != corev1.RestartPolicyNever {
			return errors.New("pool egress requires non-restarting pods")
		}
		if net.ParseIP(pod.Status.PodIP) == nil {
			return errors.New("pool egress pod IP unavailable")
		}
		var bootstrap string
		for _, container := range pod.Spec.Containers {
			poolMode := false
			for _, env := range container.Env {
				if env.Name == "OPENSANDBOX_EGRESS_POOL" && env.Value == "true" {
					poolMode = true
				}
			}
			if !poolMode {
				continue
			}
			for _, env := range container.Env {
				if env.Name != "OPENSANDBOX_EGRESS_TOKEN" {
					continue
				}
				if env.ValueFrom == nil {
					bootstrap = env.Value
					continue
				}
				if ref := env.ValueFrom.SecretKeyRef; ref != nil {
					secret := new(corev1.Secret)
					if r.APIReader == nil {
						return errors.New("pool egress secret requires an uncached API reader")
					}
					if err := r.APIReader.Get(ctx, types.NamespacedName{Namespace: pod.Namespace, Name: ref.Name}, secret); err != nil {
						return errors.New("pool egress bootstrap secret unavailable")
					}
					bootstrap = string(secret.Data[ref.Key])
				}
			}
		}
		if len(bootstrap) < 32 {
			return errors.New("pool requires authenticated egress claim support")
		}
		body, _ := json.Marshal(struct {
			ClaimID       string          `json:"claimID"`
			Token         string          `json:"token"`
			NetworkPolicy json.RawMessage `json:"networkPolicy"`
		}{string(claim.UID), token, json.RawMessage(raw)})
		endpoint := "http://" + net.JoinHostPort(pod.Status.PodIP, "18080") + "/claim"
		// The new token reconciles a lost success response. Only a definitive 401
		// permits the initial bind with the controller's pool bootstrap credential.
		status, err := putPoolClaim(ctx, endpoint, token, body)
		if err != nil {
			return err
		}
		if status == http.StatusUnauthorized {
			status, err = putPoolClaim(ctx, endpoint, bootstrap, body)
		}
		if err != nil {
			return err
		}
		if status != http.StatusNoContent {
			return fmt.Errorf("pool egress binding refused: HTTP %d", status)
		}
	}
	return nil
}

func putPoolClaim(ctx context.Context, endpoint, token string, body []byte) (int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, endpoint, bytes.NewReader(body))
	if err != nil {
		return 0, errors.New("invalid pool egress endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("OpenSandbox-Egress-Auth", token)
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 35 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return errors.New("redirect refused") }}
	resp, err := client.Do(req)
	if err != nil {
		return 0, errors.New("pool egress binding transport failed")
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	return resp.StatusCode, nil
}
