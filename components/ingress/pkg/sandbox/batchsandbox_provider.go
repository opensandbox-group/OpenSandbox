// Copyright 2025 The OpenSandbox Authors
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
	"errors"
	"fmt"
	"strings"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	clientset "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/client/clientset/versioned"
	informers "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/client/informers/externalversions"
	listers "github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/client/listers/sandbox/v1alpha1"
	"github.com/alibaba/OpenSandbox/sandbox-k8s/pkg/utils"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
)

type BatchSandboxProvider struct {
	informerFactory informers.SharedInformerFactory
	lister          listers.BatchSandboxLister
	informer        cache.SharedIndexInformer
	informerSynced  cache.InformerSynced
}

func NewBatchSandboxProvider(
	config *rest.Config,
	resyncPeriod time.Duration,
) (*BatchSandboxProvider, error) {
	if config == nil {
		return nil, errors.New("kubernetes rest config is required")
	}
	client, err := clientset.NewForConfig(config)
	if err != nil {
		return nil, fmt.Errorf("create sandbox clientset: %w", err)
	}
	return newBatchSandboxProviderWithClient(client, resyncPeriod)
}

func pickNonEmptyAnnotations(src map[string]string, keys ...string) map[string]string {
	if len(src) == 0 {
		return nil
	}
	var dst map[string]string
	for _, k := range keys {
		if v := src[k]; v != "" {
			if dst == nil {
				dst = make(map[string]string, len(keys))
			}
			dst[k] = v
		}
	}
	return dst
}

// trimBatchSandboxForIngress strips Spec, ManagedFields, unrelated metadata, and unused
// status fields before caching in the SharedIndexInformer store.
func trimBatchSandboxForIngress(obj any) (any, error) {
	switch bs := obj.(type) {
	case cache.DeletedFinalStateUnknown:
		return bs, nil
	case *sandboxv1alpha1.BatchSandbox:
		return &sandboxv1alpha1.BatchSandbox{
			ObjectMeta: metav1.ObjectMeta{
				Name:            bs.Name,
				Namespace:       bs.Namespace,
				UID:             bs.UID,
				ResourceVersion: bs.ResourceVersion,
				Annotations: pickNonEmptyAnnotations(
					bs.Annotations,
					utils.AnnotationEndpoints,
					AnnotationSecureAccess,
					AnnotationAccessToken,
				),
			},
			Status: sandboxv1alpha1.BatchSandboxStatus{
				Replicas: bs.Status.Replicas,
				Ready:    bs.Status.Ready,
			},
		}, nil
	default:
		return obj, nil
	}
}

func newBatchSandboxProviderWithClient(
	client clientset.Interface,
	resyncPeriod time.Duration,
) (*BatchSandboxProvider, error) {
	informerFactory := informers.NewSharedInformerFactoryWithOptions(
		client,
		resyncPeriod,
		informers.WithNamespace(metav1.NamespaceAll),
	)

	batchSandboxInformer := informerFactory.Sandbox().V1alpha1().BatchSandboxes()
	if err := batchSandboxInformer.Informer().SetTransform(trimBatchSandboxForIngress); err != nil {
		return nil, fmt.Errorf("set BatchSandbox transform: %w", err)
	}
	if err := batchSandboxInformer.Informer().AddIndexers(cache.Indexers{
		sandboxNameIndex: func(obj any) ([]string, error) {
			bs, ok := obj.(*sandboxv1alpha1.BatchSandbox)
			if !ok {
				return []string{}, nil
			}
			return []string{bs.Name}, nil
		},
	}); err != nil {
		return nil, fmt.Errorf("add BatchSandbox indexer: %w", err)
	}

	return &BatchSandboxProvider{
		informerFactory: informerFactory,
		lister:          batchSandboxInformer.Lister(),
		informer:        batchSandboxInformer.Informer(),
		informerSynced:  batchSandboxInformer.Informer().HasSynced,
	}, nil
}

func (p *BatchSandboxProvider) Start(ctx context.Context) error {
	p.informerFactory.Start(ctx.Done())

	if !cache.WaitForCacheSync(ctx.Done(), p.informerSynced) {
		return errors.New("failed to sync BatchSandbox informer cache")
	}

	return nil
}

func (p *BatchSandboxProvider) findBatchSandbox(sandboxId string) (*sandboxv1alpha1.BatchSandbox, error) {
	matches := make([]string, 0, 1)
	indexed := []any{}
	needScanFallback := p.informer == nil
	if p.informer != nil {
		var err error
		indexed, err = p.informer.GetIndexer().ByIndex(sandboxNameIndex, sandboxId)
		if err != nil {
			needScanFallback = true
		}
	}

	if needScanFallback {
		all, err := p.lister.List(labels.Everything())
		if err != nil {
			return nil, fmt.Errorf("failed to list BatchSandboxes: %w", err)
		}
		indexed = make([]any, 0, len(all))
		for _, bs := range all {
			if bs.Name == sandboxId {
				indexed = append(indexed, bs)
			}
		}
	}
	var selected *sandboxv1alpha1.BatchSandbox
	for _, item := range indexed {
		bs, ok := item.(*sandboxv1alpha1.BatchSandbox)
		if !ok {
			continue
		}
		matches = append(matches, fmt.Sprintf("%s/%s", bs.Namespace, bs.Name))
		if selected == nil {
			selected = bs
		}
	}
	if len(matches) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrSandboxNotFound, sandboxId)
	}
	if len(matches) > 1 {
		return nil, fmt.Errorf("ambiguous sandbox id %q found in multiple namespaces: %v", sandboxId, matches)
	}
	return selected, nil
}

func (p *BatchSandboxProvider) getEndpoint(sandboxId string) (*EndpointInfo, error) {
	batchSandbox, err := p.findBatchSandbox(sandboxId)
	if err != nil {
		return nil, err
	}
	secureRequired, secureKeyID, parseErr := ParseSecureAccessAnnotation(batchSandbox.Annotations)
	if parseErr != nil {
		return nil, fmt.Errorf("%w: %s/%s: %w", ErrResolutionUnavailable, batchSandbox.Namespace, sandboxId, parseErr)
	}

	if batchSandbox.Status.Ready < 1 {
		return nil, fmt.Errorf("%w: %s/%s (ready: %d/%d)",
			ErrSandboxNotReady, batchSandbox.Namespace, sandboxId, batchSandbox.Status.Ready, batchSandbox.Status.Replicas)
	}

	endpoints, err := utils.GetEndpoints(batchSandbox)
	if err != nil {
		return nil, fmt.Errorf("%w: %s/%s: %w", ErrSandboxNotReady, batchSandbox.Namespace, sandboxId, err)
	}

	if secureRequired {
		ns := strings.TrimSpace(batchSandbox.Namespace)
		name := strings.TrimSpace(batchSandbox.Name)
		uid := strings.TrimSpace(string(batchSandbox.UID))
		if ns == "" || name == "" || uid == "" {
			return nil, fmt.Errorf(
				"%w: %s/%s: incomplete sandbox identity for %s",
				ErrResolutionUnavailable,
				batchSandbox.Namespace,
				sandboxId,
				AnnotationSecureAccess,
			)
		}
		return &EndpointInfo{
			Endpoint:             endpoints[0],
			SecureAccessRequired: true,
			SecureAccessKeyID:    secureKeyID,
			SandboxNamespace:     ns,
			SandboxName:          name,
			SandboxUID:           uid,
		}, nil
	}

	accessToken := ""
	if batchSandbox.Annotations != nil {
		accessToken = strings.TrimSpace(batchSandbox.Annotations[AnnotationAccessToken])
	}

	return &EndpointInfo{
		Endpoint:          endpoints[0],
		SecureAccessToken: accessToken,
	}, nil
}

func (p *BatchSandboxProvider) ResolveEndpoint(_ context.Context, target EndpointTarget) (*EndpointInfo, error) {
	return p.getEndpoint(target.SandboxID)
}

var _ Provider = (*BatchSandboxProvider)(nil)
