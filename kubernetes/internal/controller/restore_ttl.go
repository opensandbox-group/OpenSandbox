package controller

import (
	"context"
	"fmt"
	"time"

	sandboxv1alpha1 "github.com/alibaba/OpenSandbox/sandbox-k8s/apis/sandbox/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// expireRestoreConsumer rechecks an observed deadline against the authoritative
// object. UID and resource-version preconditions fence replacement and renewal
// races; a successful deletion must return before any restore work is dispatched.
func (r *BatchSandboxReconciler) expireRestoreConsumer(ctx context.Context, observed *sandboxv1alpha1.BatchSandbox) (ctrl.Result, bool, error) {
	reader := r.APIReader
	if reader == nil {
		reader = r.Client
	}
	current := &sandboxv1alpha1.BatchSandbox{}
	if err := reader.Get(ctx, client.ObjectKeyFromObject(observed), current); err != nil {
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, true, nil
		}
		return ctrl.Result{}, true, err
	}
	if current.UID != observed.UID {
		return ctrl.Result{}, true, nil
	}
	if !current.DeletionTimestamp.IsZero() {
		// Let the normal finalizer path handle teardown on the next observation.
		return ctrl.Result{RequeueAfter: time.Second}, true, nil
	}
	if current.Spec.ExpireTime == nil || current.Spec.ExpireTime.After(time.Now()) {
		*observed = *current.DeepCopy()
		return ctrl.Result{}, false, nil
	}
	if current.UID == "" || current.ResourceVersion == "" {
		return ctrl.Result{}, true, fmt.Errorf("restore expiration requires an authoritative UID and resource version")
	}
	uid, rv := current.UID, current.ResourceVersion
	if err := r.Delete(ctx, current, client.Preconditions{UID: &uid, ResourceVersion: &rv}); err != nil && !apierrors.IsNotFound(err) {
		return ctrl.Result{}, true, err
	}
	return ctrl.Result{}, true, nil
}
