package engine

import (
	"context"
	"time"

	"github.com/kyverno/kyverno/pkg/logging"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
)

// WarmUp synchronously reconciles the given policy keys so that their compiled form is available
// before admission traffic is served. mgr.GetCache().WaitForCacheSync() only guarantees that the
// raw objects are in the cache, not that the controller workqueue has processed them.
//
// WarmUp logs and counts errors returned by Reconcile without blocking startup.
// A reconciler may handle a compilation failure without returning an error, so
// not all compilation failures are counted or automatically retried.
// Only context cancellation or deadline expiry stops warm-up.
func WarmUp(ctx context.Context, kind string, r reconcile.Reconciler, keys []client.ObjectKey) error {
	logger := logging.WithName("cel-warmup").WithValues("kind", kind)
	start := time.Now()
	failed := 0
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		_, err := r.Reconcile(ctx, reconcile.Request{NamespacedName: key})
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if err != nil {
			failed++
			logger.Error(err, "failed to reconcile policy during warm-up", "policy", key.String())
		}
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	logger.Info("warm-up completed", "policies", len(keys), "reconcileErrors", failed, "duration", time.Since(start).String())
	return nil
}
