package background

import (
	"context"
	"errors"
	"fmt"
	"testing"

	kyvernov2 "github.com/kyverno/kyverno/api/kyverno/v2"
	"github.com/kyverno/kyverno/pkg/config"
	"github.com/kyverno/kyverno/pkg/toggle"
	"github.com/stretchr/testify/require"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stesting "k8s.io/client-go/testing"
)

// A backlog of pending namespaced CEL URs must drain while namespaced policies are disabled,
// otherwise it keeps counting toward updateRequestThreshold and blocks cluster-scoped URs.
func TestSyncUpdateRequest_RetiresDisabledNamespacedBacklog(t *testing.T) {
	require.NoError(t, toggle.EnableNamespacedPolicies.Parse("false"))
	t.Cleanup(func() { _ = toggle.EnableNamespacedPolicies.Parse("") })

	const threshold = 5
	var urs []*kyvernov2.UpdateRequest
	var namespaced []string
	for i := 0; i < threshold; i++ {
		typ := kyvernov2.CELMutate
		if i%2 == 1 {
			typ = kyvernov2.CELGenerate
		}
		ur := newTestUpdateRequest(fmt.Sprintf("ns-ur-%d", i), kyvernov2.Pending, typ)
		ur.Spec.Policy = "tenant-a/policy"
		urs = append(urs, ur)
		namespaced = append(namespaced, ur.GetName())
	}
	cluster := newTestUpdateRequest("cluster-ur", kyvernov2.Completed, kyvernov2.CELMutate)
	cluster.Spec.Policy = "cluster-policy"
	urs = append(urs, cluster)

	c, client := celControllerWithUR(t, urs...)
	count := func() int {
		list, err := client.KyvernoV2().UpdateRequests(config.KyvernoNamespace()).List(context.Background(), metav1.ListOptions{})
		require.NoError(t, err)
		return len(list.Items)
	}
	require.GreaterOrEqual(t, count(), threshold, "the backlog is at the threshold before draining")

	for _, name := range namespaced {
		require.NoError(t, c.syncUpdateRequest(config.KyvernoNamespace()+"/"+name))
	}
	require.Equal(t, 1, count(), "only the cluster-scoped request remains")
	require.Less(t, count(), threshold, "cluster-scoped requests are no longer blocked")
}

// Retiring a disabled namespaced request can fail at the status write or at the delete. Each failure must be
// returned, so the request is retried, and must leave a state that the retry finishes.
func TestSyncUpdateRequest_RetirementFailureAndRecovery(t *testing.T) {
	require.NoError(t, toggle.EnableNamespacedPolicies.Parse("false"))
	t.Cleanup(func() { _ = toggle.EnableNamespacedPolicies.Parse("") })

	tests := []struct {
		name      string
		verb      string
		subres    string
		wantState kyvernov2.UpdateRequestState
	}{
		{name: "completion status write fails", verb: "update", subres: "status", wantState: kyvernov2.Pending},
		{name: "delete after completion fails", verb: "delete", wantState: kyvernov2.Completed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ur := newTestUpdateRequest("ns-ur", kyvernov2.Pending, kyvernov2.CELGenerate)
			ur.Spec.Policy = "tenant-a/policy"
			c, client := celControllerWithUR(t, ur)
			failing := true
			client.PrependReactor(tt.verb, "updaterequests", func(action k8stesting.Action) (bool, runtime.Object, error) {
				if failing && action.GetSubresource() == tt.subres {
					return true, nil, errors.New("injected failure")
				}
				return false, nil, nil
			})
			urs := client.KyvernoV2().UpdateRequests(config.KyvernoNamespace())
			key := config.KyvernoNamespace() + "/" + ur.GetName()

			require.Error(t, c.syncUpdateRequest(key), "the failure is returned so the request is retried")
			got, err := urs.Get(context.Background(), ur.GetName(), metav1.GetOptions{})
			require.NoError(t, err, "the request still exists after the failure")
			require.Equal(t, tt.wantState, got.Status.State)

			failing = false
			require.NoError(t, c.syncUpdateRequest(key))
			_, err = urs.Get(context.Background(), ur.GetName(), metav1.GetOptions{})
			require.True(t, apierrors.IsNotFound(err), "the retry deletes the request: %v", err)
		})
	}
}
