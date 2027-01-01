package common

import (
	"context"

	"github.com/kyverno/kyverno/api/kyverno"
	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/client/clientset/versioned"
	kyvernov2listers "github.com/kyverno/kyverno/pkg/client/listers/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/logging"
	errors "github.com/pkg/errors"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
)

// DefaultURRetryLimit is the retry limit UpdateStatus applies to failed UpdateRequests.
const DefaultURRetryLimit = 3

// UpdateStatus updates the status subresource of an UpdateRequest using DefaultURRetryLimit.
// It returns a nil UpdateRequest and a nil error if the request exceeded the limit and was deleted.
func UpdateStatus(ctx context.Context, client versioned.Interface, urLister kyvernov2listers.UpdateRequestNamespaceLister, name string, state kyvernov2.UpdateRequestState, message string, genResources []kyverno.ResourceSpec) (*kyvernov2.UpdateRequest, error) {
	_, ur, err := UpdateStatusWithRetryLimit(ctx, client, urLister, name, state, message, genResources, DefaultURRetryLimit)
	return ur, err
}

// UpdateStatusWithRetryLimit updates the status subresource of an UpdateRequest. When state is
// Failed, it increments the retry counter, or deletes the request once the counter exceeds
// retryLimit. If the request was deleted, it returns true with a nil UpdateRequest and skips
// the status update.
func UpdateStatusWithRetryLimit(ctx context.Context, client versioned.Interface, urLister kyvernov2listers.UpdateRequestNamespaceLister, name string, state kyvernov2.UpdateRequestState, message string, genResources []kyverno.ResourceSpec, retryLimit int) (bool, *kyvernov2.UpdateRequest, error) {
	var latest *kyvernov2.UpdateRequest
	ur, err := client.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return false, ur, errors.Wrapf(err, "failed to fetch update request")
	}
	latest = ur.DeepCopy()
	latest.Status.State = state
	latest.Status.Message = message
	if genResources != nil {
		latest.Status.GeneratedResources = genResources
	}

	if state == kyvernov2.Failed {
		var deleted bool
		latest, deleted, err = retryOrDeleteOnFailure(ctx, client, latest, retryLimit)
		if err != nil {
			return false, nil, err
		}
		if deleted {
			return true, latest, nil
		}
	}
	new, err := client.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).UpdateStatus(ctx, latest, metav1.UpdateOptions{})
	if err != nil {
		return false, ur, errors.Wrapf(err, "failed to update ur status to %s", string(state))
	}

	logging.V(3).Info("updated update request status", "name", name, "status", string(state), "state", new.Status.State)
	return false, ur, nil
}

func ResourceSpecFromUnstructured(obj unstructured.Unstructured) kyverno.ResourceSpec {
	return kyverno.ResourceSpec{
		APIVersion: obj.GetAPIVersion(),
		Kind:       obj.GetKind(),
		Namespace:  obj.GetNamespace(),
		Name:       obj.GetName(),
		UID:        obj.GetUID(),
	}
}

// retryOrDeleteOnFailure checks whether the UpdateRequest has exceeded the retry limit.
// If the limit is exceeded, it deletes the UpdateRequest from the cluster and reports
// deleted=true. If deletion encounters a NotFound error, it is treated as successfully
// cleaned up. If under the limit, it increments Status.RetryCount and reports deleted=false.
func retryOrDeleteOnFailure(ctx context.Context, kyvernoClient versioned.Interface, ur *kyvernov2.UpdateRequest, limit int) (latest *kyvernov2.UpdateRequest, deleted bool, err error) {
	if ur.Status.RetryCount > limit {
		err = kyvernoClient.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).Delete(ctx, ur.GetName(), metav1.DeleteOptions{})
		if err != nil && !apierrors.IsNotFound(err) {
			return nil, false, errors.Wrapf(err, "exceeds retry limit, failed to delete the UR: %s, retry: %v, resourceVersion: %s", ur.Name, ur.Status.RetryCount, ur.GetResourceVersion())
		}
		logging.V(2).Info("exceeds retry limit, deleted update request", "name", ur.Name, "retryCount", ur.Status.RetryCount)
		return nil, true, nil
	}
	ur.Status.RetryCount++

	return ur, false, nil
}
