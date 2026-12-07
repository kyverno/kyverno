package extract

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apiserver/pkg/admission"
)

func parentAttributes(namespace string) admission.Attributes {
	return admission.NewAttributesRecord(
		nil,
		nil,
		schema.GroupVersionKind{Group: "jobset.x-k8s.io", Version: "v1alpha2", Kind: "JobSet"},
		namespace,
		"my-jobset",
		schema.GroupVersionResource{Group: "jobset.x-k8s.io", Version: "v1alpha2", Resource: "jobsets"},
		"",
		admission.Create,
		nil,
		false,
		nil,
	)
}

func TestSynthesizePodAttributesNamespace(t *testing.T) {
	tests := []struct {
		name            string
		parentNamespace string
		metadata        map[string]any
		want            string
	}{
		{
			name:            "template without metadata uses the parent namespace",
			parentNamespace: "default",
			want:            "default",
		},
		{
			name:            "template without a namespace uses the parent namespace",
			parentNamespace: "default",
			metadata:        map[string]any{"labels": map[string]any{"app": "worker"}},
			want:            "default",
		},
		{
			name:            "template namespace never overrides a namespaced parent",
			parentNamespace: "default",
			metadata:        map[string]any{"namespace": "kube-system"},
			want:            "default",
		},
		{
			name:            "cluster-scoped parent falls back to the template namespace",
			parentNamespace: "",
			metadata:        map[string]any{"namespace": "workloads"},
			want:            "workloads",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			template := map[string]any{
				"spec": map[string]any{"containers": []any{container("worker", "nginx")}},
			}
			if tt.metadata != nil {
				// a copy, so an in-place change to the template shows up as a
				// difference from tt.metadata below
				template["metadata"] = runtime.DeepCopyJSON(tt.metadata)
			}
			tpl := &Extracted{Template: template, Path: "spec.template", JSONPointer: "/spec/template"}
			attr := SynthesizePodAttributes(tpl, tpl, parentAttributes(tt.parentNamespace))

			assert.Equal(t, tt.want, attr.GetNamespace())
			assert.Equal(t, tt.want, attr.GetObject().(*unstructured.Unstructured).GetNamespace())
			assert.Equal(t, tt.want, attr.GetOldObject().(*unstructured.Unstructured).GetNamespace())
			if tt.metadata != nil {
				// the parent's template itself must be left untouched
				assert.Equal(t, tt.metadata, template["metadata"])
			}
		})
	}
}

func TestWorkloadView(t *testing.T) {
	podSpec := map[string]any{"containers": []any{container("worker", "nginx")}}
	tpl := &Extracted{
		Template: map[string]any{
			"metadata": map[string]any{"name": "legacy-app", "labels": map[string]any{"exempt": "true"}},
			"spec":     podSpec,
		},
		Path: "spec.template",
	}
	workloadMetadata := map[string]any{"name": "my-jobset", "namespace": "default"}
	workload := &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "jobset.x-k8s.io/v1alpha2",
		"kind":       "JobSet",
		"metadata":   workloadMetadata,
		"spec":       map[string]any{"replicatedJobs": []any{}},
		"status":     map[string]any{"active": int64(1)},
	}}

	view := WorkloadView(tpl, workload)
	// the workload's identity, with the pod spec in place of its own spec
	assert.Equal(t, map[string]any{
		"apiVersion": "jobset.x-k8s.io/v1alpha2",
		"kind":       "JobSet",
		"metadata":   workloadMetadata,
		"spec":       podSpec,
		"status":     map[string]any{"active": int64(1)},
	}, view)
	// the workload is left untouched
	assert.Equal(t, map[string]any{"replicatedJobs": []any{}}, workload.Object["spec"])

	assert.Nil(t, WorkloadView(nil, workload), "no template")
	assert.Nil(t, WorkloadView(tpl, nil), "no workload")
	assert.Nil(t, WorkloadView(tpl, &unstructured.Unstructured{Object: map[string]any{}}), "empty workload, as on a DELETE's object")

	// a template without a spec leaves none, rather than the workload's own
	noSpec := WorkloadView(&Extracted{Template: map[string]any{}}, workload)
	assert.NotContains(t, noSpec, "spec")
	assert.Equal(t, workloadMetadata, noSpec["metadata"])
}

func TestExceptionTarget(t *testing.T) {
	newTpl := &Extracted{Template: map[string]any{"spec": map[string]any{"containers": []any{container("new", "nginx")}}}}
	oldTpl := &Extracted{Template: map[string]any{"spec": map[string]any{"containers": []any{container("old", "nginx")}}}}
	newObj := &unstructured.Unstructured{Object: map[string]any{"kind": "JobSet", "metadata": map[string]any{"name": "new"}}}
	oldObj := &unstructured.Unstructured{Object: map[string]any{"kind": "JobSet", "metadata": map[string]any{"name": "old"}}}

	t.Run("update", func(t *testing.T) {
		request := map[string]any{"operation": "UPDATE", "object": newObj.Object, "oldObject": oldObj.Object}
		target := ExceptionTarget(newTpl, oldTpl, newObj, oldObj, func() (map[string]any, error) { return request, nil })
		assert.Equal(t, WorkloadView(newTpl, newObj), target.Object)
		assert.Equal(t, WorkloadView(oldTpl, oldObj), target.OldObject)
		got, err := target.Request()
		assert.NoError(t, err)
		// request.object and request.oldObject read the same views as object and oldObject
		assert.Equal(t, map[string]any{
			"operation": "UPDATE",
			"object":    WorkloadView(newTpl, newObj),
			"oldObject": WorkloadView(oldTpl, oldObj),
		}, got)
		// the shared request is left untouched
		assert.Equal(t, newObj.Object, request["object"])
		assert.Equal(t, oldObj.Object, request["oldObject"])
	})

	t.Run("delete request", func(t *testing.T) {
		request := map[string]any{"operation": "DELETE", "oldObject": oldObj.Object}
		target := ExceptionTarget(nil, oldTpl, &unstructured.Unstructured{Object: map[string]any{}}, oldObj, func() (map[string]any, error) { return request, nil })
		got, err := target.Request()
		assert.NoError(t, err)
		// a present null key, as BuildRawRequestMap leaves it, so has(request.object) still holds
		assert.Contains(t, got, "object")
		assert.Nil(t, got["object"])
		assert.Equal(t, WorkloadView(oldTpl, oldObj), got["oldObject"])
	})

	t.Run("request error", func(t *testing.T) {
		wantErr := errors.New("boom")
		target := ExceptionTarget(newTpl, oldTpl, newObj, oldObj, func() (map[string]any, error) { return nil, wantErr })
		got, err := target.Request()
		assert.ErrorIs(t, err, wantErr)
		assert.Nil(t, got)
	})

	t.Run("nil request", func(t *testing.T) {
		target := ExceptionTarget(newTpl, oldTpl, newObj, oldObj, func() (map[string]any, error) { return nil, nil })
		got, err := target.Request()
		assert.NoError(t, err)
		assert.Nil(t, got)
	})

	t.Run("delete", func(t *testing.T) {
		// the workload only exists as oldObject, so only the old side has a template
		target := ExceptionTarget(nil, oldTpl, &unstructured.Unstructured{Object: map[string]any{}}, oldObj, nil)
		assert.Nil(t, target.Object)
		assert.Equal(t, WorkloadView(oldTpl, oldObj), target.OldObject)
		assert.Equal(t, map[string]any{"name": "old"}, target.OldObject["metadata"])
		assert.Nil(t, target.Request)
	})
}
