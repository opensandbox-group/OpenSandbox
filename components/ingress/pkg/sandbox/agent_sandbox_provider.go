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

package sandbox

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/dynamic/dynamicinformer"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

const (
	agentSandboxGroup    = "agents.x-k8s.io"
	agentSandboxVersion  = "v1beta1"
	agentSandboxResource = "sandboxes"

	agentSandboxConditionReady = "Ready"
	agentSandboxNamePrefix     = "sandbox"
)

var (
	dns1035InvalidChars     = regexp.MustCompile(`[^a-z0-9-]+`)
	dns1035DuplicateHyphens = regexp.MustCompile(`-+`)
)

type AgentSandboxProvider struct {
	informerFactory dynamicinformer.DynamicSharedInformerFactory
	informer        cache.SharedIndexInformer
	gvr             schema.GroupVersionResource
}

func NewAgentSandboxProvider(config *rest.Config, resyncPeriod time.Duration) (*AgentSandboxProvider, error) {
	if config == nil {
		return nil, errors.New("kubernetes rest config is required")
	}
	dyn, err := dynamic.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("create dynamic client: %w", err)
	}

	return newAgentSandboxProviderWithClient(dyn, resyncPeriod)
}

// slimAgentSandbox replaces *unstructured.Unstructured in the dynamic informer cache
// to avoid retaining nested map[string]any, spec.podTemplate, and managedFields.
// Embedding metav1.ObjectMeta satisfies client-go's DeletionHandlingMetaNamespaceKeyFunc.
type slimAgentSandbox struct {
	metav1.ObjectMeta
	hasStatus   bool
	ready       bool
	readyReason string
	readyMsg    string
	serviceFQDN string
}

func toSlimAgentSandbox(u *unstructured.Unstructured) *slimAgentSandbox {
	slim := &slimAgentSandbox{
		ObjectMeta: metav1.ObjectMeta{
			Name:            u.GetName(),
			Namespace:       u.GetNamespace(),
			UID:             u.GetUID(),
			ResourceVersion: u.GetResourceVersion(),
			Annotations: pickNonEmptyAnnotations(
				u.GetAnnotations(),
				AnnotationSecureAccess,
				AnnotationAccessToken,
			),
		},
	}

	if status, ok := u.Object["status"].(map[string]any); ok {
		slim.hasStatus = true
		slim.ready, slim.readyReason, slim.readyMsg = checkSandboxReadyCondition(status)
		slim.serviceFQDN, _ = status["serviceFQDN"].(string)
	}
	return slim
}

func trimAgentSandboxForIngress(obj any) (any, error) {
	switch s := obj.(type) {
	case cache.DeletedFinalStateUnknown, *slimAgentSandbox:
		return s, nil
	case *unstructured.Unstructured:
		return toSlimAgentSandbox(s), nil
	default:
		return obj, nil
	}
}

func agentSandboxNameIndexFunc(obj any) ([]string, error) {
	switch s := obj.(type) {
	case *slimAgentSandbox:
		return []string{s.GetName()}, nil
	case *unstructured.Unstructured:
		return []string{s.GetName()}, nil
	default:
		return []string{}, nil
	}
}

func newAgentSandboxProviderWithClient(dyn dynamic.Interface, resyncPeriod time.Duration) (*AgentSandboxProvider, error) {
	gvr := schema.GroupVersionResource{
		Group:    agentSandboxGroup,
		Version:  agentSandboxVersion,
		Resource: agentSandboxResource,
	}

	factory := dynamicinformer.NewFilteredDynamicSharedInformerFactory(
		dyn,
		resyncPeriod,
		metav1.NamespaceAll,
		nil, // no extra list options
	)

	informer := factory.ForResource(gvr).Informer()
	if err := informer.SetTransform(trimAgentSandboxForIngress); err != nil {
		return nil, fmt.Errorf("set AgentSandbox transform: %w", err)
	}
	if err := informer.AddIndexers(cache.Indexers{
		sandboxNameIndex: agentSandboxNameIndexFunc,
	}); err != nil {
		return nil, fmt.Errorf("add AgentSandbox indexer: %w", err)
	}

	return &AgentSandboxProvider{
		informerFactory: factory,
		informer:        informer,
		gvr:             gvr,
	}, nil
}

func agentSandboxResourceName(sandboxId string) string {
	return toDNS1035Label(sandboxId, agentSandboxNamePrefix)
}

func toDNS1035Label(value, prefix string) string {
	normalized := strings.ToLower(strings.TrimSpace(value))
	normalized = dns1035InvalidChars.ReplaceAllString(normalized, "-")
	normalized = dns1035DuplicateHyphens.ReplaceAllString(normalized, "-")
	normalized = strings.Trim(normalized, "-")

	hashSuffix := func() string {
		hash := sha256.Sum256([]byte(value))
		return hex.EncodeToString(hash[:])[:8]
	}

	if normalized == "" {
		normalized = prefix + "-" + hashSuffix()
	} else if !startsWithLetter(normalized) {
		normalized = prefix + "-" + normalized
	}

	if len(normalized) > validation.DNS1035LabelMaxLength {
		suffix := hashSuffix()
		maxBase := validation.DNS1035LabelMaxLength - len(suffix) - 1
		base := normalized
		if len(base) > maxBase {
			base = base[:maxBase]
		}
		base = strings.Trim(base, "-")
		if !startsWithLetter(base) {
			base = prefix
		}
		normalized = base + "-" + suffix
	}

	return strings.Trim(normalized, "-")
}

func startsWithLetter(value string) bool {
	if value == "" {
		return false
	}
	first := value[0]
	return first >= 'a' && first <= 'z'
}

func legacyAgentSandboxName(sandboxId string) string {
	legacyPrefix := agentSandboxNamePrefix + "-"
	if strings.HasPrefix(sandboxId, legacyPrefix) {
		return sandboxId
	}
	return legacyPrefix + sandboxId
}

func resourceNameCandidates(sandboxId string) []string {
	candidates := []string{}
	primary := agentSandboxResourceName(sandboxId)
	candidates = append(candidates, primary)
	if sandboxId != primary {
		candidates = append(candidates, sandboxId)
	}
	legacy := legacyAgentSandboxName(sandboxId)
	if legacy != primary && legacy != sandboxId {
		candidates = append(candidates, legacy)
	}
	return candidates
}

func (a *AgentSandboxProvider) lookupAgentSandbox(sandboxId string) (*slimAgentSandbox, error) {
	candidates := resourceNameCandidates(sandboxId)
	for _, name := range candidates {
		indexed, err := a.informer.GetIndexer().ByIndex(sandboxNameIndex, name)
		if err != nil {
			return nil, fmt.Errorf("failed to query AgentSandbox index for %q: %w", name, err)
		}
		matches := make([]string, 0, len(indexed))
		var matchObj *slimAgentSandbox
		for _, item := range indexed {
			var s *slimAgentSandbox
			switch v := item.(type) {
			case *slimAgentSandbox:
				s = v
			case *unstructured.Unstructured:
				s = toSlimAgentSandbox(v)
			default:
				continue
			}
			matches = append(matches, fmt.Sprintf("%s/%s", s.GetNamespace(), s.GetName()))
			if matchObj == nil {
				matchObj = s
			}
		}
		if len(matches) > 1 {
			return nil, fmt.Errorf("ambiguous sandbox id %q found in multiple namespaces: %v", sandboxId, matches)
		}
		if len(matches) == 1 {
			return matchObj, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrSandboxNotFound, sandboxId)
}

func (a *AgentSandboxProvider) getEndpoint(sandboxId string) (*EndpointInfo, error) {
	s, err := a.lookupAgentSandbox(sandboxId)
	if err != nil {
		return nil, err
	}
	ann := s.GetAnnotations()
	secureRequired, secureKeyID, parseErr := ParseSecureAccessAnnotation(ann)
	if parseErr != nil {
		return nil, fmt.Errorf("%w: %s/%s: %w", ErrResolutionUnavailable, s.GetNamespace(), s.GetName(), parseErr)
	}
	endpoint, err := a.resolveEndpointFromSandbox(sandboxId, s)
	if err != nil {
		return nil, err
	}
	if secureRequired {
		ns := strings.TrimSpace(s.GetNamespace())
		name := strings.TrimSpace(s.GetName())
		uid := strings.TrimSpace(string(s.GetUID()))
		if ns == "" || name == "" || uid == "" {
			return nil, fmt.Errorf(
				"%w: %s/%s: incomplete sandbox identity for %s",
				ErrResolutionUnavailable,
				s.GetNamespace(),
				s.GetName(),
				AnnotationSecureAccess,
			)
		}
		return &EndpointInfo{
			Endpoint:             endpoint,
			SecureAccessRequired: true,
			SecureAccessKeyID:    secureKeyID,
			SandboxNamespace:     ns,
			SandboxName:          name,
			SandboxUID:           uid,
		}, nil
	}
	accessToken := ""
	if ann != nil {
		accessToken = strings.TrimSpace(ann[AnnotationAccessToken])
	}
	return &EndpointInfo{
		Endpoint:          endpoint,
		SecureAccessToken: accessToken,
	}, nil
}

func (a *AgentSandboxProvider) ResolveEndpoint(_ context.Context, target EndpointTarget) (*EndpointInfo, error) {
	return a.getEndpoint(target.SandboxID)
}

func (a *AgentSandboxProvider) resolveEndpointFromSandbox(sandboxId string, s *slimAgentSandbox) (string, error) {
	if !s.hasStatus {
		return "", fmt.Errorf("%w: sandbox %s missing status", ErrSandboxNotReady, sandboxId)
	}

	// Check ready condition first; must be Ready=True to proceed.
	if !s.ready {
		return "", fmt.Errorf("%w: sandbox %s not ready (%s: %s)", ErrSandboxNotReady, sandboxId, s.readyReason, s.readyMsg)
	}

	if s.serviceFQDN == "" {
		return "", fmt.Errorf("%w: sandbox %s has no serviceFQDN", ErrSandboxNotReady, sandboxId)
	}

	return s.serviceFQDN, nil
}

func (a *AgentSandboxProvider) Start(ctx context.Context) error {
	a.informerFactory.Start(ctx.Done())

	if !cache.WaitForCacheSync(ctx.Done(), a.informer.HasSynced) {
		return errors.New("failed to sync AgentSandbox informer cache")
	}

	return nil
}

// checkSandboxReadyCondition inspects status.conditions for Ready=True.
// Returns (isReady, reason, message).
//
// https://github.com/kubernetes-sigs/agent-sandbox/blob/main/controllers/sandbox_controller.go#L195
func checkSandboxReadyCondition(status map[string]any) (bool, string, string) {
	conds, ok := status["conditions"].([]any)
	if !ok {
		return false, "NoConditions", "no sandbox conditions reported"
	}
	for _, c := range conds {
		m, ok := c.(map[string]any)
		if !ok {
			continue
		}
		if t, _ := m["type"].(string); t != agentSandboxConditionReady {
			continue
		}
		if s, _ := m["status"].(string); s == string(metav1.ConditionTrue) {
			return true, agentSandboxConditionReady, ""
		}
		reason, _ := m["reason"].(string)
		message, _ := m["message"].(string)
		if reason == "" {
			reason = "DependenciesNotReady"
		}
		if message == "" {
			message = "Ready condition is not True"
		}
		return false, reason, message
	}

	return false, "ReadyConditionMissing", "ready condition missing"
}

var _ Provider = (*AgentSandboxProvider)(nil)
